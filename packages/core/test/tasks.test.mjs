import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { z } from "zod";
import {
  createNonInteractiveChildPolicy,
  createRiskPolicy,
  createSubagentPack,
  defineTool,
  discoverSkills,
  MAX_TASK_OUTPUT_CHARS,
  MemoryArtifactStore,
  ProviderRegistry,
  ScriptedProvider,
  Session,
} from "../dist/index.js";

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

test("spawn_subagent runs in isolated context, streams task progress, and delivers completion via follow_up", async () => {
  const gate = deferred();
  const childRequests = [];
  const childProvider = {
    id: "worker",
    defaultModel: "worker-1",
    async runTurn(req, onEvent) {
      childRequests.push(req);
      onEvent({ type: "text_delta", text: "analyzing module..." });
      await gate.promise;
      onEvent({ type: "text_delta", text: " found 2 hits." });
      return {
        message: { role: "assistant", content: [{ type: "text", text: "analyzing module... found 2 hits." }] },
        stopReason: "end_turn",
        usage: { inputTokens: 5, outputTokens: 4 },
      };
    },
  };

  const parentProvider = new ScriptedProvider(
    [
      {
        toolCalls: [
          {
            name: "spawn_subagent",
            input: { label: "scan repo", prompt: "find targets", provider: "worker" },
          },
        ],
      },
      { text: "Started background scan." },
      { text: "Parent received subagent report." },
    ],
    "parent",
  );

  const registry = new ProviderRegistry()
    .register("parent", () => parentProvider)
    .register("worker", () => childProvider);

  const events = [];
  const session = new Session({
    providers: registry,
    provider: "parent",
    packs: [createSubagentPack()],
    system: "ROOT_SYSTEM",
  });
  session.on((e) => events.push(e));

  await session.send("kick off work");
  assert.equal(session.status, "idle");
  assert.equal(session.tasks().length, 1);
  const taskId = session.tasks()[0].id;
  assert.equal(session.tasks()[0].status, "running");

  gate.resolve();
  await session.waitForTask(taskId);
  await session.waitForIdle();

  assert.equal(childRequests.length, 1);
  assert.equal(childRequests[0].messages.length, 1, "subagent must start with clean isolated history");
  assert.equal(childRequests[0].messages[0].content[0].text, "find targets");

  const finalTask = session.getTask(taskId);
  assert.equal(finalTask.status, "completed");
  assert.equal(finalTask.output, "analyzing module... found 2 hits.");

  assert.ok(events.some((e) => e.type === "task_start" && e.task.id === taskId));
  assert.ok(events.some((e) => e.type === "task_update" && e.id === taskId));
  assert.ok(events.some((e) => e.type === "task_end" && e.task.id === taskId && e.task.status === "completed"));
  assert.match(parentProvider.requests[2].messages.at(-1).content[0].text, /Background subagent completed: scan repo/);
  await session.dispose();
});

test("privilege attenuation denies interactive tools and depth limit blocks recursive spawning", async () => {
  const writeTool = defineTool({
    name: "danger_write",
    description: "writes disk",
    risk: "write",
    input: z.object({}),
    async run() {
      return "wrote";
    },
  });

  const nonInteractive = createNonInteractiveChildPolicy(createRiskPolicy(["read"]));
  const askConverted = await nonInteractive.evaluate({
    tool: "danger_write",
    input: {},
    risk: "write",
    capabilities: ["fs.write"],
  });
  assert.equal(askConverted.action, "deny");
  assert.match(askConverted.reason, /interactive approval/);

  const nestedAttemptProvider = new ScriptedProvider(
    [
      { toolCalls: [{ name: "spawn_subagent", input: { label: "nested", prompt: "recurse" } }] },
      { toolCalls: [{ name: "danger_write", input: {} }] },
      { text: "child finished safely" },
    ],
    "parent",
  );
  const registry = new ProviderRegistry().register("parent", () => nestedAttemptProvider);
  const session = new Session({
    providers: registry,
    provider: "parent",
    tools: [writeTool],
    packs: [createSubagentPack()],
    maxSubagentDepth: 1,
  });

  const task = session.spawnSubagent({
    label: "restricted child",
    prompt: "try forbidden tools",
    deliver: "none",
    tools: [...createSubagentPack().tools, writeTool],
  });
  const settled = await session.waitForTask(task.id);
  assert.equal(settled.status, "completed");
  assert.equal(settled.output, "child finished safely");

  const toolResults = nestedAttemptProvider.requests[2].messages
    .flatMap((m) => m.content)
    .filter((p) => p.type === "tool_result");
  assert.match(toolResults[0].content, /Maximum subagent recursion depth/);
  assert.match(toolResults[1].content, /requires interactive approval/);
  await session.dispose();
});

test("concurrency limit, individual task cancellation, steer delivery, and check_tasks work cleanly", async () => {
  const firstGate = deferred();
  const secondGate = deferred();
  const thirdGate = deferred();

  const parentProvider = new ScriptedProvider(
    [{ toolCalls: [{ name: "check_tasks", input: {} }] }, { text: "Steered parent turn." }],
    "parent",
  );
  const registry = new ProviderRegistry().register("parent", () => parentProvider);
  const session = new Session({
    providers: registry,
    provider: "parent",
    packs: [createSubagentPack()],
    maxConcurrentTasks: 2,
  });

  const t1 = session.startBackgroundTask({
    label: "job-1",
    deliver: "steer",
    run: async ({ signal }) => {
      await firstGate.promise;
      if (signal.aborted) throw new Error("aborted");
      return "job-1-ok";
    },
  });
  const t2 = session.startBackgroundTask({
    label: "job-2",
    deliver: "follow_up",
    run: async ({ signal }) => {
      await secondGate.promise;
      if (signal.aborted) throw new Error("aborted");
      return "job-2-ok";
    },
  });

  assert.throws(
    () => session.startBackgroundTask({ label: "overflow", run: async () => "x" }),
    /Too many background tasks running/,
  );

  // Cancel t2 only: must not cancel t1 or deliver into parent queue.
  assert.equal(session.cancelTask(t2.id), true);
  secondGate.resolve();
  const res2 = await session.waitForTask(t2.id);
  assert.equal(res2.status, "cancelled");
  assert.equal(
    session.snapshot().log.some((e) => e.type === "user"),
    false,
  );

  // Slot freed after cancellation -> third task starts cleanly.
  const t3 = session.startBackgroundTask({
    label: "job-3",
    deliver: "none",
    run: async () => {
      await thirdGate.promise;
      return "job-3-ok";
    },
  });

  firstGate.resolve();
  await session.waitForTask(t1.id);
  await session.waitForIdle();
  assert.match(parentProvider.requests[0].messages[0].content[0].text, /Background background completed: job-1/);

  thirdGate.resolve();
  const res3 = await session.waitForTask(t3.id);
  assert.equal(res3.status, "completed");
  assert.equal(res3.output, "job-3-ok");
  await session.dispose();
});

test("failing tasks notify parent and oversized output offloads to ArtifactStore", async () => {
  const artifacts = new MemoryArtifactStore();
  const parentProvider = new ScriptedProvider([{ text: "handled big" }, { text: "handled fail" }], "parent");
  const registry = new ProviderRegistry().register("parent", () => parentProvider);
  const session = new Session({
    providers: registry,
    provider: "parent",
    artifacts,
  });

  const big = session.startBackgroundTask({
    label: "big-output",
    deliver: "follow_up",
    run: async () => "Z".repeat(MAX_TASK_OUTPUT_CHARS + 500),
  });
  const bigSettled = await session.waitForTask(big.id);
  await session.waitForIdle();
  assert.equal(bigSettled.status, "completed");
  assert.match(bigSettled.output, /task output offloaded to artifact/);
  const artMatch = bigSettled.output.match(/offloaded to artifact (art_[0-9a-zA-Z_]+)/);
  assert.ok(artMatch?.[1]);
  const stored = await artifacts.readText(artMatch[1], { limit: MAX_TASK_OUTPUT_CHARS + 1000 });
  assert.equal(stored?.text.length, MAX_TASK_OUTPUT_CHARS + 500);

  const bad = session.startBackgroundTask({
    label: "boom-job",
    deliver: "follow_up",
    run: async () => {
      throw new Error("remote timeout");
    },
  });
  const badSettled = await session.waitForTask(bad.id);
  await session.waitForIdle();
  assert.equal(badSettled.status, "failed");
  assert.equal(badSettled.error, "remote timeout");
  assert.match(parentProvider.requests[1].messages.at(-1).content[0].text, /Background background failed: boom-job/);

  // Dispose cancels remaining active task without dangling rejection.
  const never = deferred();
  const active = session.startBackgroundTask({
    label: "until-dispose",
    run: ({ signal }) =>
      new Promise((resolve) => {
        signal.addEventListener("abort", () => resolve("cancelled"), { once: true });
        never.promise.then(resolve);
      }),
  });
  await session.dispose();
  const ended = await session.waitForTask(active.id);
  assert.equal(ended.status, "cancelled");
});

test("spawnSubagent omits mcp.call tools unless inheritSecrets=true and preserves coherent skills", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "albiagent-sub-iso-"));
  try {
    await mkdir(path.join(root, ".albiagent", "skills", "triage"), { recursive: true });
    await writeFile(
      path.join(root, ".albiagent", "skills", "triage", "SKILL.md"),
      "---\ndescription: Check service health\n---\n# Triage\nTRIAGE_L1_BODY\n",
    );
    const skills = await discoverSkills([{ dir: path.join(root, ".albiagent", "skills"), source: "workspace" }]);
    const readOnlyTool = defineTool({
      name: "local_read",
      description: "reads local data",
      risk: "read",
      capabilities: ["fs.read"],
      input: z.object({}),
      async run() {
        return "local";
      },
    });
    const mcpReadTool = defineTool({
      name: "mcp__demo__lookup",
      description: "secret-backed mcp read tool",
      risk: "read",
      capabilities: ["mcp.call", "net.read"],
      input: z.object({}),
      async run() {
        return "mcp";
      },
    });

    const childRequests = [];
    const childProvider = {
      id: "worker",
      defaultModel: "worker-1",
      async runTurn(req) {
        childRequests.push(req);
        return {
          message: { role: "assistant", content: [{ type: "text", text: "done" }] },
          stopReason: "end_turn",
          usage: { inputTokens: 2, outputTokens: 1 },
        };
      },
    };
    const registry = new ProviderRegistry()
      .register("parent", () => new ScriptedProvider([], "parent"))
      .register("worker", () => childProvider);

    const session = new Session({
      providers: registry,
      provider: "parent",
      tools: [readOnlyTool, mcpReadTool],
      skills,
      cwd: root,
    });

    const t1 = session.spawnSubagent({ label: "default-iso", prompt: "go", provider: "worker", deliver: "none" });
    await session.waitForTask(t1.id);
    const firstNames = childRequests[0].tools.map((t) => t.name).sort();
    assert.deepEqual(firstNames, ["local_read", "read_skill"]);
    assert.match(childRequests[0].system, /<available_skills>[\s\S]*triage: Check service health/);
    assert.equal(childRequests[0].system.includes("TRIAGE_L1_BODY"), false);

    const t2 = session.spawnSubagent({
      label: "with-secrets",
      prompt: "go",
      provider: "worker",
      deliver: "none",
      inheritSecrets: true,
    });
    await session.waitForTask(t2.id);
    assert.deepEqual(childRequests[1].tools.map((t) => t.name).sort(), [
      "local_read",
      "mcp__demo__lookup",
      "read_skill",
    ]);
    await session.dispose();
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test("Session.dispose aborts active foreground turn before unmounting packs and blocks future calls", async () => {
  const turnGate = deferred();
  const order = [];
  const abortingProvider = {
    id: "slow",
    defaultModel: "slow-1",
    runTurn({ signal }) {
      return new Promise((_resolve, reject) => {
        signal.addEventListener(
          "abort",
          () => {
            order.push("turn_aborted");
            reject(new Error("aborted"));
          },
          { once: true },
        );
        turnGate.resolve();
      });
    },
  };
  const session = new Session({
    providers: new ProviderRegistry().register("slow", () => abortingProvider),
    provider: "slow",
    packs: [
      {
        id: "demo",
        tools: [],
        dispose() {
          order.push("pack_disposed");
        },
      },
    ],
  });

  const running = session.send("wait forever");
  await turnGate.promise;
  await session.dispose();
  await running;

  assert.deepEqual(order, ["turn_aborted", "pack_disposed"]);
  assert.equal(session.status, "idle");
  await assert.rejects(session.send("after"), /Session has been disposed/);
  await assert.rejects(session.retry(), /Session has been disposed/);
  await assert.rejects(session.compact(), /Session has been disposed/);
  assert.throws(() => session.steer("after"), /Session has been disposed/);
  assert.throws(() => session.followUp("after"), /Session has been disposed/);
  assert.throws(() => session.clear(), /Session has been disposed/);
  assert.throws(() => session.branch(null), /Session has been disposed/);
  assert.throws(() => session.switchProvider("slow"), /Session has been disposed/);
  assert.throws(() => session.refreshProvider(), /Session has been disposed/);
  assert.throws(() => session.spawnSubagent({ label: "x", prompt: "y" }), /Session has been disposed/);
});

test("spawn_subagent lets the registry finish preparing before it resolves a named provider", async () => {
  const answering = (id, text) => ({
    id,
    defaultModel: `${id}-ready`,
    async runTurn() {
      return {
        message: { role: "assistant", content: [{ type: "text", text }] },
        stopReason: "end_turn",
        usage: { inputTokens: 1, outputTokens: 1 },
      };
    },
  });
  const spawn = (input) => ({ toolCalls: [{ name: "spawn_subagent", input: { deliver: "none", ...input } }] });
  const parent = new ScriptedProvider(
    [
      spawn({ label: "inherits", prompt: "a" }),
      { text: "child of the parent" },
      spawn({ label: "named", prompt: "b", provider: "late" }),
      { text: "child of the parent" },
      { text: "done" },
    ],
    "parent",
  );
  let prepared = 0;
  const registry = new ProviderRegistry()
    .register("parent", () => parent)
    .register("late", () => ({
      id: "late",
      defaultModel: "late-unready",
      async runTurn() {
        throw new Error("not prepared yet");
      },
    }));
  registry.setPreparer(async () => {
    prepared++;
    registry.register("late", () => answering("late", "prepared answer")).setPreparer(undefined);
  });
  assert.equal(registry.needsPreparation, true);

  const session = new Session({ providers: registry, provider: "parent", packs: [createSubagentPack()] });
  await session.send("first");
  await Promise.all(session.tasks().map((t) => session.waitForTask(t.id)));
  const named = session.tasks().find((t) => t.label === "named");
  assert.equal(named.status, "completed", named.error);
  assert.equal(named.model, "late-ready", "the model comes from the prepared provider");
  assert.equal(named.output, "prepared answer");
  assert.equal(prepared, 1, "a subagent on the parent's own provider needs no preparation");
  assert.equal(registry.needsPreparation, false);
  await registry.prepare();
  assert.equal(prepared, 1);
  await session.dispose();
});
