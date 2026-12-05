import assert from "node:assert/strict";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { builtinTools, defineTool, jsonSchemaToZod, ProviderRegistry, ScriptedProvider } from "@albiagent/core";
import { SessionManager } from "@albiagent/server";
import { MemoryKeyProtector, ProviderConfigStore, SecretManager, VaultStore } from "@albiagent/vault";
import { MemoryTerminalIO, PASTE_OFF, PASTE_ON, runTui, SHOW_CURSOR } from "../dist/index.js";

async function setupHarness(steps, extraProviders = {}) {
  const root = await mkdtemp(path.join(tmpdir(), "albiagent-tui-app-"));
  const dir = path.join(root, "config");
  const cwd = path.join(root, "work");
  await mkdir(dir, { recursive: true });
  await mkdir(cwd, { recursive: true });
  await writeFile(path.join(cwd, "README.md"), "# demo\n");
  await writeFile(path.join(cwd, "AGENTS.md"), "Follow conventions.\n");

  const vault = await VaultStore.open({ dir, protector: new MemoryKeyProtector() });
  const config = await ProviderConfigStore.open({ dir });
  const registry = new ProviderRegistry();
  const mainProvider = new ScriptedProvider(steps, "scripted");
  registry.register("scripted", () => mainProvider);
  for (const [id, prov] of Object.entries(extraProviders)) {
    registry.register(id, () => prov);
  }

  const manager = new SessionManager({
    registry,
    tools: builtinTools,
    provider: "scripted",
    cwd,
    subagents: false,
  });
  const managed = await manager.create({ cwd, provider: "scripted" });
  const secrets = new SecretManager({ vault, registry, config });
  manager.each((s) => secrets.track(s));

  const terminal = new MemoryTerminalIO({ columns: 90, rows: 28, isTTY: true, colorEnabled: false });
  return {
    root,
    cwd,
    manager,
    secrets,
    managed,
    mainProvider,
    terminal,
    async dispose() {
      await manager.dispose();
      secrets.dispose();
      vault.lock();
      await rm(root, { recursive: true, force: true });
    },
  };
}

async function waitFor(predicate, label, timeoutMs = 4000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 10));
  }
  throw new Error(`Timed out waiting for: ${label}`);
}

test("runTui handles streaming turns, approval focus guard, commands, and clean terminal restoration", async () => {
  const otherProvider = new ScriptedProvider([{ text: "from other" }], "other");
  const h = await setupHarness(
    [
      { text: "Hello from **TUI**" },
      { toolCalls: [{ name: "write_file", input: { path: "denied.txt", contents: "no" } }] },
      { toolCalls: [{ name: "write_file", input: { path: "note.txt", contents: "hi" } }] },
      { text: "File written." },
    ],
    { other: otherProvider },
  );

  try {
    let controller;
    const tuiDone = runTui({
      manager: h.manager,
      secrets: h.secrets,
      initialSessionId: h.managed.id,
      initialNotices: ["boot notice"],
      terminal: h.terminal,
      onReady: (c) => {
        controller = c;
      },
    });

    await waitFor(() => controller !== undefined, "controller ready");
    assert.equal(h.terminal.rawMode, true);
    assert.ok(h.terminal.output().includes(PASTE_ON));
    assert.ok(h.terminal.output().includes("boot notice"));

    // 1. Basic message send & scrollback commit
    h.terminal.emitData("hello world\r");
    await waitFor(() => h.terminal.output().includes("Hello from TUI"), "first reply committed");

    // 2. Deny first write_file with 'n' when composer is empty, then test Shift+Enter & focus guard on second
    h.terminal.emitData("create file\r");
    await waitFor(() => h.terminal.output().includes("denied.txt"), "first approval banner visible");
    h.terminal.emitData("n");
    await waitFor(() => h.terminal.output().includes("note.txt"), "second approval banner visible");

    // Shift+Enter when composer is empty must insert newline and NOT approve
    h.terminal.emitData("\x1b[13;2u");
    await waitFor(() => h.terminal.output().includes("[Ctrl+Y] Allow once"), "Shift+Enter kept approval pending");
    assert.equal(h.managed.session.pendingApprovals, 1);
    h.terminal.emitData("\x7f"); // backspace the inserted newline
    await waitFor(() => h.terminal.output().includes("[y / Enter] Allow once"), "empty composer restored");

    // Type 'xbc' so composer is non-empty, then 'y' stays in composer instead of approving
    h.terminal.emitData("xbc");
    await waitFor(() => h.terminal.output().includes("[Ctrl+Y] Allow once"), "focus guard switches hint");
    h.terminal.emitData("y");
    assert.equal(h.managed.session.pendingApprovals, 1, "y typed into non-empty composer must not approve");

    // Approve via Ctrl+Y regardless of composer contents, then clear composer
    h.terminal.emitData("\x19"); // Ctrl+Y
    await waitFor(() => h.terminal.output().includes("File written."), "tool completed and reply finished");
    assert.equal(await readFile(path.join(h.cwd, "note.txt"), "utf8"), "hi");
    h.terminal.emitData("\x15"); // Ctrl+U clear "xbcy"

    // 3. @file completion via Tab
    h.terminal.emitData("check @READ");
    await waitFor(() => h.terminal.output().includes("README.md"), "@file completion popup");
    h.terminal.emitData("\t");
    await waitFor(() => h.terminal.output().includes("@README.md "), "@file completion applied");
    h.terminal.emitData("\x15");

    // 4. Local slash commands (/context, /model, /clear, /new, /exit)
    h.terminal.emitData("/context\r");
    await waitFor(() => h.terminal.output().includes("AGENTS.md"), "/context output");

    h.terminal.emitData("/model other\r");
    await waitFor(() => h.terminal.output().includes("Switched to other"), "/model switched");
    assert.equal(h.managed.session.providerId, "other");

    h.terminal.emitData("/clear\r");
    await waitFor(() => h.terminal.output().includes("conversation updated"), "/clear reset");

    h.terminal.emitData("/new\r");
    await waitFor(() => h.manager.sessions().length === 2, "/new created second session");

    // 5. Exit via /exit restores raw mode & terminal flags
    h.terminal.emitData("/exit\r");
    await tuiDone;

    assert.equal(h.terminal.rawMode, false);
    assert.ok(h.terminal.output().includes(PASTE_OFF));
    assert.ok(h.terminal.output().includes(SHOW_CURSOR));
  } finally {
    await h.dispose();
  }
});

test("a request too long for the approval box is printed in full while it waits for an answer", async () => {
  const lines = (n, line) => Array.from({ length: n }, (_, i) => line(i)).join("\n");
  const manyLines = `echo FIRST-MARKER\n${lines(30, (i) => `echo step ${i}`)}\necho LAST-MARKER`;
  const oneLongLine = `echo WIDE-START ${"x".repeat(2400)} ; echo WIDE-END`;
  const edit = {
    path: "README.md",
    old_string: lines(12, (i) => `OLD-${i};`),
    new_string: lines(12, (i) => `NEW-${i};`),
  };
  const mcpLike = { query: `${"q".repeat(3000)} ARGS-END` };
  const h = await setupHarness([
    { toolCalls: [{ name: "run_command", input: { command: manyLines } }] },
    { toolCalls: [{ name: "run_command", input: { command: oneLongLine } }] },
    { toolCalls: [{ name: "edit_file", input: edit }] },
    { toolCalls: [{ name: "remote_search", input: mcpLike }] },
    { toolCalls: [{ name: "run_command", input: { command: "echo SHORT" } }] },
    { text: "All answered." },
  ]);
  h.managed.session.setTools([
    ...builtinTools,
    defineTool({
      name: "remote_search",
      description: "stands in for a tool the approval box has no special layout for",
      risk: "exec",
      input: jsonSchemaToZod({ type: "object", properties: { query: { type: "string" } } }),
      run: async () => "ok",
    }),
  ]);
  h.terminal.rows = 24;

  try {
    let controller;
    const done = runTui({
      manager: h.manager,
      secrets: h.secrets,
      initialSessionId: h.managed.id,
      terminal: h.terminal,
      onReady: (c) => {
        controller = c;
      },
    });
    await waitFor(() => controller !== undefined, "controller ready");
    // Long lines wrap, so look for markers in the output with the line breaks removed.
    const printed = () => h.terminal.output().replaceAll("\n", "");
    // A resize redraws the whole bottom region at once: exactly what is on screen below the scrollback.
    const bottomRegion = () => {
      h.terminal.clearWrites();
      h.terminal.resize(h.terminal.columns, h.terminal.rows === 24 ? 23 : 24);
      return h.terminal.writes[0];
    };

    h.terminal.emitData("go\r");
    for (const markers of [
      ["echo FIRST-MARKER", "echo step 29", "echo LAST-MARKER"],
      ["WIDE-START", "WIDE-END"],
      ["- OLD-0;", "- OLD-11;", "+ NEW-0;", "+ NEW-11;"],
      ["ARGS-END"],
    ]) {
      const last = markers.at(-1);
      await waitFor(() => markers.every((m) => printed().includes(m)), `the whole request up to ${last}`);
      assert.equal(h.managed.session.pendingApprovals, 1);
      const screen = bottomRegion();
      assert.ok(screen.includes("Approval required"), `header stays on screen (${last})`);
      assert.ok(screen.includes("Full request printed above"), `truncation is announced (${last})`);
      assert.ok(screen.includes("Allow once"), `answer keys stay on screen (${last})`);
      assert.ok(screen.split("\n").length < h.terminal.rows, "bottom region stays inside the viewport");
      assert.ok(!screen.includes("awaiting approval"), "the full request is printed once, not on every frame");
      h.terminal.clearWrites();
      h.terminal.emitData("n");
    }

    await waitFor(() => printed().includes("echo SHORT") && printed().includes("Allow once"), "short request");
    assert.ok(!printed().includes("awaiting approval"), "a request that fits is not printed twice");
    h.terminal.emitData("n");
    await waitFor(() => printed().includes("All answered."), "turn finished");

    h.terminal.emitData("/exit\r");
    await done;
  } finally {
    await h.dispose();
  }
});

test("runTui handles steer, followUp, completion Esc, /new guard, Esc abort, /retry, and double Ctrl+C exit", async () => {
  let releaseFirst;
  let releaseFourth;
  let stepCount = 0;
  const slowProvider = {
    id: "scripted",
    defaultModel: "m1",
    async runTurn(req, onEvent) {
      const signal = req.signal;
      stepCount++;
      if (stepCount === 1) {
        onEvent({ type: "text_delta", text: "working..." });
        await new Promise((resolve) => {
          releaseFirst = resolve;
          signal?.addEventListener("abort", resolve, { once: true });
        });
        return {
          message: { role: "assistant", content: [{ type: "text", text: "working... done" }] },
          stopReason: "end_turn",
          usage: { inputTokens: 1, outputTokens: 1 },
        };
      }
      if (stepCount === 2) {
        onEvent({ type: "text_delta", text: "steered reply" });
        return {
          message: { role: "assistant", content: [{ type: "text", text: "steered reply" }] },
          stopReason: "end_turn",
          usage: { inputTokens: 1, outputTokens: 1 },
        };
      }
      if (stepCount === 3) {
        onEvent({ type: "text_delta", text: "followup reply" });
        return {
          message: { role: "assistant", content: [{ type: "text", text: "followup reply" }] },
          stopReason: "end_turn",
          usage: { inputTokens: 1, outputTokens: 1 },
        };
      }
      if (stepCount === 4) {
        onEvent({ type: "text_delta", text: "abortable..." });
        await new Promise((resolve) => {
          releaseFourth = resolve;
          signal?.addEventListener("abort", resolve, { once: true });
        });
        if (signal?.aborted) throw new Error("aborted");
        return {
          message: { role: "assistant", content: [{ type: "text", text: "abortable..." }] },
          stopReason: "end_turn",
          usage: { inputTokens: 1, outputTokens: 1 },
        };
      }
      if (stepCount === 5) {
        throw new Error("boom");
      }
      onEvent({ type: "text_delta", text: "retried ok" });
      return {
        message: { role: "assistant", content: [{ type: "text", text: "retried ok" }] },
        stopReason: "end_turn",
        usage: { inputTokens: 1, outputTokens: 1 },
      };
    },
  };

  const h = await setupHarness([]);
  const registry = new ProviderRegistry().register("scripted", () => slowProvider);
  const manager = new SessionManager({
    registry,
    tools: builtinTools,
    provider: "scripted",
    cwd: h.cwd,
    subagents: false,
  });
  const managed = await manager.create({ cwd: h.cwd, provider: "scripted" });
  const term = new MemoryTerminalIO({ columns: 90, rows: 24, isTTY: true, colorEnabled: false });

  try {
    let controller;
    const tuiDone = runTui({
      manager,
      secrets: h.secrets,
      initialSessionId: managed.id,
      terminal: term,
      onReady: (c) => {
        controller = c;
      },
    });
    await waitFor(() => controller !== undefined, "ready");

    // Start slow turn, test Esc dismisses @file completion without aborting, and /new is blocked while running
    term.emitData("start\r");
    await waitFor(() => managed.session.status === "running" && releaseFirst !== undefined, "turn running");

    term.emitData("@READ");
    await waitFor(() => term.output().includes("README.md"), "@file completion shown while running");
    term.emitData("\x1b");
    await waitFor(() => !term.writes.at(-1)?.includes("README.md"), "completion dismissed");
    assert.equal(managed.session.status, "running", "Esc closing completion must not abort running turn");
    term.emitData("\x15");

    term.emitData("/new\r");
    await waitFor(() => term.output().includes("Wait for the running turn to finish"), "/new blocked while running");
    assert.equal(manager.sessions().length, 1);

    // Queue multi-line steer (Shift+Enter + Enter) and follow-up (Alt+Enter), then release
    term.emitData("steer1\x1b[13;2usteer2\r");
    term.emitData("follow me\x1b\r");
    await waitFor(
      () => term.output().includes("steer: steer1 steer2") && term.output().includes("follow-up: follow me"),
      "queues displayed",
    );

    releaseFirst();
    await waitFor(
      () => term.output().includes("followup reply") && managed.session.status === "idle",
      "queues drained",
    );

    // Esc aborts a running turn when no completion menu is open
    term.emitData("to abort\r");
    await waitFor(() => managed.session.status === "running" && releaseFourth !== undefined, "step 4 running");
    term.emitData("\x1b");
    await waitFor(() => managed.session.status === "idle" && managed.session.canRetry, "Esc aborted turn");

    // /retry hits error in step 5, then succeeds on step 6
    term.emitData("/retry\r");
    await waitFor(() => term.output().includes("boom") && managed.session.canRetry, "failed turn ready to retry");

    term.emitData("/retry\r");
    await waitFor(() => term.output().includes("retried ok"), "retry succeeded");

    // Double Ctrl+C exits cleanly
    term.emitData("\x03");
    await waitFor(() => term.output().includes("Press Ctrl+C again to exit."), "first Ctrl+C armed exit");
    term.emitData("\x03");
    await tuiDone;

    assert.equal(term.rawMode, false);
    assert.ok(term.output().includes(PASTE_OFF));
  } finally {
    await manager.dispose();
    await h.dispose();
  }
});

// What the terminal shows after everything written to it, scrollback included: replays the cursor
// movement and erase sequences the renderer uses and ignores the rest (colour, modes).
function screenOf(output) {
  const lines = [""];
  let row = 0;
  let col = 0;
  // biome-ignore lint/suspicious/noControlCharactersInRegex: this reads terminal escape sequences
  for (const [token, params, command] of output.matchAll(/\x1b\[[?>=<]?([0-9;]*)([a-zA-Z~])|\r|\n|[^\x1b\r\n]+/g)) {
    const count = Number(params) || 1;
    if (command === "A") row = Math.max(0, row - count);
    else if (command === "B") row += count;
    else if (command === "C") col += count;
    else if (command === "K") lines[row] = lines[row].slice(0, col);
    else if (command === "J") {
      lines.length = row + 1;
      lines[row] = lines[row].slice(0, col);
    } else if (command) continue;
    else if (token === "\r") col = 0;
    else if (token === "\n") {
      row++;
      col = 0;
    } else {
      lines[row] = lines[row].slice(0, col).padEnd(col) + token + lines[row].slice(col + token.length);
      col += token.length;
    }
    while (lines.length <= row) lines.push("");
  }
  return lines.join("\n");
}

test("messages of the TUI's own leave a streaming answer whole and print it once", async () => {
  const gates = [];
  const gate = () => new Promise((resolve) => gates.push(resolve));
  const pausing = {
    id: "scripted",
    defaultModel: "m1",
    async runTurn(_req, onEvent) {
      onEvent({ type: "text_delta", text: "The answer " });
      await gate();
      onEvent({ type: "text_delta", text: "is forty-two." });
      await gate();
      return {
        message: { role: "assistant", content: [{ type: "text", text: "The answer is forty-two." }] },
        stopReason: "end_turn",
        usage: { inputTokens: 1, outputTokens: 1 },
      };
    },
  };
  const h = await setupHarness([], { scripted: pausing });

  try {
    let controller;
    const done = runTui({
      manager: h.manager,
      secrets: h.secrets,
      initialSessionId: h.managed.id,
      terminal: h.terminal,
      onReady: (c) => {
        controller = c;
      },
    });
    await waitFor(() => controller !== undefined, "controller ready");
    const screen = () => screenOf(h.terminal.output());

    h.terminal.emitData("go\r");
    await waitFor(() => screen().includes("The answer"), "first part of the answer");
    h.terminal.emitData("/help\r");
    await waitFor(() => screen().includes("Slash commands"), "/help output");
    gates.shift()();
    await waitFor(() => screen().includes("is forty-two."), "second part of the answer");

    // A host notice (a failed save, say) and a rejected command, with nothing more to stream after them.
    controller.pushNotice("disk is full");
    h.terminal.emitData("/model nowhere m1\r");
    await waitFor(() => screen().includes("Unknown provider"), "/model error");
    gates.shift()();
    await waitFor(() => h.managed.session.status === "idle", "turn finished");

    const shown = screen();
    assert.equal(shown.split("is forty-two.").length - 1, 1, `the answer is printed once:\n${shown}`);
    assert.ok(shown.includes("The answer is forty-two."), `and in one piece:\n${shown}`);
    for (const message of ["Slash commands", "disk is full", "Unknown provider"]) {
      assert.ok(shown.indexOf(message) < shown.indexOf("The answer"), `"${message}" goes above the answer:\n${shown}`);
    }

    h.terminal.emitData("/exit\r");
    await done;
  } finally {
    await h.dispose();
  }
});
