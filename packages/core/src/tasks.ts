import { randomBytes } from "node:crypto";
import { z } from "zod";
import type { CapabilityPack } from "./capability.js";
import type { ApprovalPolicy, PolicyDecision } from "./policy.js";
import { type AnyTool, defineTool, type SubagentRequest } from "./tool.js";
import type { BackgroundTaskKind, BackgroundTaskState, TaskDeliveryMode } from "./types.js";

export const DEFAULT_MAX_CONCURRENT_TASKS = 4;
export const DEFAULT_MAX_SUBAGENT_DEPTH = 1;
export const DEFAULT_SUBAGENT_MAX_STEPS = 12;
export const DEFAULT_TASK_TIMEOUT_MS = 180_000;
export const MAX_TRACKED_TASKS = 50;
export const MAX_TASK_PROGRESS_CHARS = 500;
export const MAX_TASK_OUTPUT_CHARS = 8_000;

export const SUBAGENT_TOOL_NAMES = new Set(["spawn_subagent", "check_tasks", "cancel_task"]);

export interface BackgroundTaskRunContext {
  id: string;
  signal: AbortSignal;
  reportProgress: (progress: string, text?: string) => void;
}

export interface BackgroundTaskSpec {
  label: string;
  kind?: BackgroundTaskKind;
  deliver?: TaskDeliveryMode;
  timeoutMs?: number;
  provider?: string;
  model?: string;
  run: (ctx: BackgroundTaskRunContext) => Promise<string>;
}

export interface SubagentOptions extends SubagentRequest {
  /** Optional explicit tool allowlist for the child session (defaults to parent's read-only non-spawning tools). */
  tools?: readonly AnyTool[];
  /** Whether the child session may access `SecretResolver` for tools with `secretScope`. Default: false. */
  inheritSecrets?: boolean;
}

export interface TaskManagerCallbacks {
  onStart: (task: BackgroundTaskState) => void;
  onUpdate: (id: string, update: { progress?: string; text?: string }) => void;
  onEnd: (task: BackgroundTaskState) => void;
  onDeliver: (mode: Exclude<TaskDeliveryMode, "none">, message: string) => void;
  offloadOutput?: (label: string, text: string) => Promise<string>;
}

export interface TaskManagerOptions {
  maxConcurrent?: number;
  callbacks: TaskManagerCallbacks;
}

interface TaskEntry {
  state: BackgroundTaskState;
  controller: AbortController;
  done: Promise<BackgroundTaskState>;
  cancelled: boolean;
  timedOut: boolean;
  timer?: ReturnType<typeof setTimeout>;
}

/** Formats a settled task's outcome for asynchronous injection into the parent session's input queue. */
export function formatTaskDeliveryMessage(task: BackgroundTaskState): string {
  if (task.status === "completed") {
    return `[Background ${task.kind} completed: ${task.label} (${task.id})]\n${task.output ?? "(no output)"}`;
  }
  return `[Background ${task.kind} ${task.status}: ${task.label} (${task.id})]\nError: ${task.error ?? "Unknown error"}`;
}

/**
 * Wraps a parent session's `ApprovalPolicy` for headless background execution: `"allow"` stays
 * allowed, `"deny"` stays denied, and any `"ask"` fails closed immediately to `"deny"` so a
 * subagent can neither escalate privileges nor deadlock waiting for interactive approval.
 */
export function createNonInteractiveChildPolicy(parentPolicy: ApprovalPolicy): ApprovalPolicy {
  return {
    async evaluate(req): Promise<PolicyDecision> {
      try {
        const decision = await parentPolicy.evaluate(req);
        if (decision.action === "allow" || decision.action === "deny") return decision;
        return {
          action: "deny",
          reason:
            decision.reason ??
            `Tool "${req.tool}" requires interactive approval and cannot run in a background subagent.`,
        };
      } catch (err) {
        return {
          action: "deny",
          reason: `Approval policy error: ${err instanceof Error ? err.message : String(err)}`,
        };
      }
    },
  };
}

/**
 * Tracks asynchronous background tasks and subagents for a single `Session`: enforces concurrency
 * bounds, supports individual cancellation and timeouts, bounds retained history, and routes
 * lifecycle updates cleanly to the parent session callbacks.
 */
export class TaskManager {
  private readonly maxConcurrent: number;
  private readonly callbacks: TaskManagerCallbacks;
  private readonly entries = new Map<string, TaskEntry>();
  private seq = 0;
  private disposed = false;

  constructor(opts: TaskManagerOptions) {
    this.maxConcurrent = Math.max(1, Math.floor(opts.maxConcurrent ?? DEFAULT_MAX_CONCURRENT_TASKS));
    this.callbacks = opts.callbacks;
  }

  start(spec: BackgroundTaskSpec): BackgroundTaskState {
    if (this.disposed) throw new Error("Session has been disposed.");
    const label = spec.label.trim();
    if (!label) throw new Error("Task label must not be empty.");
    if (this.runningCount() >= this.maxConcurrent) {
      throw new Error(`Too many background tasks running (max ${this.maxConcurrent}).`);
    }

    const id = `task_${++this.seq}_${randomBytes(3).toString("hex")}`;
    const kind: BackgroundTaskKind = spec.kind ?? "background";
    const deliver: TaskDeliveryMode = spec.deliver ?? "follow_up";
    const controller = new AbortController();
    const state: BackgroundTaskState = {
      id,
      kind,
      label,
      status: "running",
      startedAt: Date.now(),
      ...(spec.provider ? { provider: spec.provider } : {}),
      ...(spec.model ? { model: spec.model } : {}),
    };

    let resolveDone!: (finalState: BackgroundTaskState) => void;
    const done = new Promise<BackgroundTaskState>((resolve) => {
      resolveDone = resolve;
    });

    const entry: TaskEntry = {
      state,
      controller,
      done,
      cancelled: false,
      timedOut: false,
    };

    if (spec.timeoutMs !== undefined && spec.timeoutMs > 0) {
      entry.timer = setTimeout(() => {
        if (entry.state.status !== "running" || entry.cancelled) return;
        entry.timedOut = true;
        controller.abort();
      }, spec.timeoutMs);
      entry.timer.unref?.();
    }

    this.entries.set(id, entry);
    this.pruneSettled();
    this.callbacks.onStart(cloneTask(state));

    const finish = (deliverResult: boolean) => {
      if (entry.timer) {
        clearTimeout(entry.timer);
        entry.timer = undefined;
      }
      const snapshot = cloneTask(entry.state);
      this.callbacks.onEnd(snapshot);
      if (deliverResult && !this.disposed && deliver !== "none") {
        try {
          this.callbacks.onDeliver(deliver, formatTaskDeliveryMessage(snapshot));
        } catch {
          // Delivery failures must not escape detached task completion handlers.
        }
      }
      resolveDone(snapshot);
    };

    const runContext: BackgroundTaskRunContext = {
      id,
      signal: controller.signal,
      reportProgress: (progress: string, text?: string) => {
        if (entry.state.status !== "running" || entry.cancelled || controller.signal.aborted) return;
        const clipped = clipText(progress, MAX_TASK_PROGRESS_CHARS);
        entry.state.progress = clipped;
        this.callbacks.onUpdate(id, {
          progress: clipped,
          ...(text !== undefined ? { text: clipText(text, MAX_TASK_PROGRESS_CHARS) } : {}),
        });
      },
    };

    void (async () => {
      try {
        const raw = await spec.run(runContext);
        if (entry.cancelled) {
          entry.state.status = "cancelled";
          entry.state.endedAt = Date.now();
          entry.state.error = "Cancelled.";
          finish(false);
          return;
        }
        if (entry.timedOut) {
          throw new Error(`Timed out after ${spec.timeoutMs}ms.`);
        }
        let output = raw;
        if (output.length > MAX_TASK_OUTPUT_CHARS) {
          if (this.callbacks.offloadOutput) {
            output = await this.callbacks.offloadOutput(label, output).catch(() => truncateOutput(output));
          } else {
            output = truncateOutput(output);
          }
        }
        if (entry.cancelled) {
          entry.state.status = "cancelled";
          entry.state.endedAt = Date.now();
          entry.state.error = "Cancelled.";
          finish(false);
          return;
        }
        entry.state.status = "completed";
        entry.state.endedAt = Date.now();
        entry.state.output = output;
        finish(true);
      } catch (err) {
        entry.state.endedAt = Date.now();
        if (entry.cancelled) {
          entry.state.status = "cancelled";
          entry.state.error = "Cancelled.";
          finish(false);
          return;
        }
        entry.state.status = "failed";
        const message = entry.timedOut
          ? `Timed out after ${spec.timeoutMs}ms.`
          : err instanceof Error
            ? err.message
            : String(err);
        entry.state.error = clipText(message || "Task failed.", 1000);
        finish(true);
      }
    })();

    return cloneTask(state);
  }

  list(): BackgroundTaskState[] {
    return [...this.entries.values()].map((e) => cloneTask(e.state));
  }

  get(id: string): BackgroundTaskState | undefined {
    const entry = this.entries.get(id);
    return entry ? cloneTask(entry.state) : undefined;
  }

  runningCount(): number {
    let count = 0;
    for (const entry of this.entries.values()) {
      if (entry.state.status === "running") count++;
    }
    return count;
  }

  cancel(id: string): boolean {
    const entry = this.entries.get(id);
    if (entry?.state.status !== "running" || entry.cancelled) return false;
    entry.cancelled = true;
    if (entry.timer) {
      clearTimeout(entry.timer);
      entry.timer = undefined;
    }
    entry.controller.abort();
    return true;
  }

  cancelAll(): number {
    let count = 0;
    for (const id of this.entries.keys()) {
      if (this.cancel(id)) count++;
    }
    return count;
  }

  async waitFor(id: string): Promise<BackgroundTaskState | undefined> {
    const entry = this.entries.get(id);
    return entry ? entry.done : undefined;
  }

  async waitForAll(): Promise<void> {
    await Promise.allSettled([...this.entries.values()].map((e) => e.done));
  }

  async dispose(): Promise<void> {
    this.disposed = true;
    this.cancelAll();
    await Promise.allSettled([...this.entries.values()].map((e) => e.done));
  }

  private pruneSettled(): void {
    if (this.entries.size <= MAX_TRACKED_TASKS) return;
    for (const [id, entry] of this.entries) {
      if (this.entries.size <= MAX_TRACKED_TASKS) break;
      if (entry.state.status !== "running") this.entries.delete(id);
    }
  }
}

export function createSubagentTools(): AnyTool[] {
  const spawn = defineTool({
    name: "spawn_subagent",
    description:
      "Launch an asynchronous background subagent with an isolated fresh context (read-only non-interactive tools by default) to perform parallel research or analysis. Returns a task ID immediately while running in the background.",
    risk: "read",
    capabilities: ["agent.spawn"],
    concurrency: "parallel",
    input: z.object({
      label: z.string().min(1).max(120).describe("Short human-readable task label."),
      prompt: z.string().min(1).describe("Self-contained instructions for the subagent."),
      provider: z.string().min(1).optional().describe("Optional registered provider ID override."),
      model: z.string().min(1).optional().describe("Optional model ID override."),
      deliver: z
        .enum(["follow_up", "steer", "none"])
        .optional()
        .describe("How to report completion to the parent session (default: follow_up)."),
      maxSteps: z.number().int().min(1).max(30).optional().describe("Optional step cap for the child agent."),
    }),
    async run(input, ctx) {
      if (!ctx.tasks) throw new Error("Subagent scheduler is not available in this session.");
      if (input.provider) await ctx.tasks.prepareProviders?.();
      const task = ctx.tasks.spawnSubagent({
        label: input.label,
        prompt: input.prompt,
        ...(input.provider ? { provider: input.provider } : {}),
        ...(input.model ? { model: input.model } : {}),
        ...(input.deliver ? { deliver: input.deliver } : {}),
        ...(input.maxSteps !== undefined ? { maxSteps: input.maxSteps } : {}),
      });
      return JSON.stringify(
        {
          id: task.id,
          label: task.label,
          status: task.status,
          provider: task.provider,
          model: task.model,
          deliver: input.deliver ?? "follow_up",
        },
        null,
        2,
      );
    },
  });

  const check = defineTool({
    name: "check_tasks",
    description: "Inspect status, progress, and results of background tasks and subagents in this session.",
    risk: "read",
    capabilities: ["agent.spawn"],
    concurrency: "parallel",
    input: z.object({
      id: z.string().min(1).optional().describe("Optional specific task ID; omits to list all tasks."),
    }),
    async run(input, ctx) {
      if (!ctx.tasks) throw new Error("Subagent scheduler is not available in this session.");
      if (input.id) {
        const task = ctx.tasks.getTask(input.id);
        return task ? JSON.stringify(task, null, 2) : `Task "${input.id}" not found.`;
      }
      const list = ctx.tasks.tasks();
      return list.length === 0 ? "No background tasks recorded in this session." : JSON.stringify(list, null, 2);
    },
  });

  const cancel = defineTool({
    name: "cancel_task",
    description: "Cancel a running background task or subagent by its task ID.",
    risk: "read",
    capabilities: ["agent.spawn"],
    concurrency: "sequential",
    input: z.object({
      id: z.string().min(1).describe("Task ID to cancel."),
    }),
    async run(input, ctx) {
      if (!ctx.tasks) throw new Error("Subagent scheduler is not available in this session.");
      const stopped = ctx.tasks.cancelTask(input.id);
      return stopped ? `Cancellation requested for task "${input.id}".` : `Task "${input.id}" is not running.`;
    },
  });

  return [spawn, check, cancel];
}

export function createSubagentPack(): CapabilityPack {
  return {
    id: "subagent",
    description: "Asynchronous background subagent delegation, inspection, and cancellation",
    prompt:
      "You can delegate independent research or analysis to background subagents with `spawn_subagent`. Subagents run asynchronously with isolated history and non-interactive read-only privileges, and deliver results back to your queue upon completion; inspect with `check_tasks` or stop with `cancel_task`.",
    tools: createSubagentTools(),
  };
}

function cloneTask(task: BackgroundTaskState): BackgroundTaskState {
  return { ...task };
}

function clipText(text: string, max: number): string {
  return text.length <= max ? text : `${text.slice(0, max - 1)}…`;
}

function truncateOutput(text: string): string {
  return `${text.slice(0, MAX_TASK_OUTPUT_CHARS)}\n…[truncated]`;
}
