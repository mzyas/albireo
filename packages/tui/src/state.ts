import type {
  BackgroundTaskState,
  InstructionInfo,
  KernelEvent,
  QueuedInput,
  Risk,
  SkillInfo,
  Snapshot,
} from "@albiagent/core";

export type ApprovalRequest = Extract<KernelEvent, { type: "approval_request" }>;

export interface ToolCall {
  id: string;
  name: string;
  input: unknown;
  risk: Risk | "unknown";
  live?: { text: string; status?: string; progress?: number };
  result?: { content: string; isError: boolean };
}

export type ChatItem =
  | { kind: "user"; text: string }
  | { kind: "assistant"; reasoning: string; text: string; live: boolean }
  /** Consecutive read-only calls share one block (`merge`); every other call stands alone. */
  | { kind: "tools"; merge: boolean; calls: ToolCall[] }
  | { kind: "notice"; text: string }
  | { kind: "error"; text: string };

export interface TuiChatState {
  ready: boolean;
  status: "idle" | "running";
  provider: string;
  model: string;
  providers: string[];
  cwd: string;
  instructions: InstructionInfo[];
  skills: SkillInfo[];
  canRetry: boolean;
  items: ChatItem[];
  committedCount: number;
  resetPending: boolean;
  pending: ApprovalRequest[];
  queues: { steer: QueuedInput[]; followUp: QueuedInput[] };
  tasks: BackgroundTaskState[];
  usage: { input: number; output: number; cacheRead: number };
  context: number;
}

const MAX_LIVE_TOOL_CHARS = 30_000;

export function createChatState(): TuiChatState {
  return {
    ready: false,
    status: "idle",
    provider: "",
    model: "",
    providers: [],
    cwd: "",
    instructions: [],
    skills: [],
    canRetry: false,
    items: [],
    committedCount: 0,
    resetPending: false,
    pending: [],
    queues: { steer: [], followUp: [] },
    tasks: [],
    usage: { input: 0, output: 0, cacheRead: 0 },
    context: 0,
  };
}

type AssistantItem = Extract<ChatItem, { kind: "assistant" }>;

function lastItem(s: TuiChatState): ChatItem | undefined {
  return s.items[s.items.length - 1];
}

function liveAssistant(s: TuiChatState): AssistantItem {
  const last = lastItem(s);
  if (last?.kind === "assistant" && last.live) return last;
  s.items.push({ kind: "assistant", reasoning: "", text: "", live: true });
  return lastItem(s) as AssistantItem;
}

function closeLive(s: TuiChatState): void {
  const last = lastItem(s);
  if (last?.kind !== "assistant" || !last.live) return;
  if (!last.text && !last.reasoning) s.items.pop();
  else last.live = false;
}

function findCall(s: TuiChatState, id: string): ToolCall | undefined {
  for (let i = s.items.length - 1; i >= 0; i--) {
    const it = s.items[i];
    if (it?.kind !== "tools") continue;
    const call = it.calls.find((c) => c.id === id);
    if (call) return call;
  }
  return undefined;
}

function addPending(s: TuiChatState, req: ApprovalRequest): void {
  if (!s.pending.some((p) => p.id === req.id)) s.pending.push(req);
}

function upsertTask(s: TuiChatState, task: BackgroundTaskState): void {
  const index = s.tasks.findIndex((t) => t.id === task.id);
  const copy = { ...task };
  if (index >= 0) s.tasks[index] = copy;
  else s.tasks.push(copy);
}

/**
 * Adds one of the TUI's own messages: command output, a rejected command, a notice from the host.
 * Unlike the kernel's `notice` and `error` events, which `applyEvent` takes as the end of the
 * answer, these can arrive while it is still streaming, so they go above it and leave it open.
 */
export function addLocalMessage(s: TuiChatState, kind: "notice" | "error", text: string): void {
  const last = lastItem(s);
  const at = last?.kind === "assistant" && last.live ? s.items.length - 1 : s.items.length;
  s.items.splice(at, 0, { kind, text });
}

export type TuiInputEvent = KernelEvent | ({ type: "snapshot" } & Snapshot);

export function applyEvent(s: TuiChatState, ev: TuiInputEvent): void {
  switch (ev.type) {
    case "text_delta":
      liveAssistant(s).text += ev.text;
      return;
    case "reasoning_delta":
      liveAssistant(s).reasoning += ev.text;
      return;
    case "tool_update": {
      const call = findCall(s, ev.id);
      if (!call || call.result) return;
      call.live ??= { text: "" };
      if (ev.text !== undefined) {
        const next = call.live.text + ev.text;
        call.live.text = next.length <= MAX_LIVE_TOOL_CHARS ? next : next.slice(-MAX_LIVE_TOOL_CHARS);
      }
      if (ev.status !== undefined) call.live.status = ev.status;
      if (ev.progress !== undefined) call.live.progress = ev.progress;
      return;
    }
    case "queue_changed":
      s.queues = {
        steer: ev.steer.map((q) => ({ ...q })),
        followUp: ev.followUp.map((q) => ({ ...q })),
      };
      return;
    case "task_start":
      upsertTask(s, ev.task);
      return;
    case "task_update": {
      const task = s.tasks.find((t) => t.id === ev.id);
      if (task?.status !== "running") return;
      if (ev.progress !== undefined) {
        task.progress = ev.progress;
      } else if (ev.text !== undefined) {
        const next = `${task.progress ?? ""}${ev.text}`;
        task.progress = next.length <= 500 ? next : `…${next.slice(-500)}`;
      }
      return;
    }
    case "task_end":
      upsertTask(s, ev.task);
      return;
    case "history_reset":
      applyEvent(s, { type: "snapshot", ...ev.snapshot });
      s.resetPending = true;
      return;
    case "snapshot": {
      const hadReady = s.ready;
      s.items = [];
      s.committedCount = 0;
      if (hadReady) s.resetPending = true;
      s.pending = [];
      s.queues = { steer: [], followUp: [] };
      s.tasks = [];
      s.usage = { input: 0, output: 0, cacheRead: 0 };
      s.context = 0;
      for (const e of ev.log) applyEvent(s, e);
      if (ev.live) {
        const a = liveAssistant(s);
        a.reasoning = ev.live.reasoning;
        a.text = ev.live.text;
      }
      for (const lt of ev.liveTools ?? []) {
        const call = findCall(s, lt.id);
        if (call && !call.result) {
          call.live = {
            text: lt.text,
            ...(lt.status !== undefined ? { status: lt.status } : {}),
            ...(lt.progress !== undefined ? { progress: lt.progress } : {}),
          };
        }
      }
      if (ev.queues) {
        s.queues = {
          steer: ev.queues.steer.map((q) => ({ ...q })),
          followUp: ev.queues.followUp.map((q) => ({ ...q })),
        };
      }
      if (ev.tasks) {
        s.tasks = ev.tasks.map((t) => ({ ...t }));
      }
      for (const p of ev.pending) addPending(s, p);
      s.status = ev.status;
      s.provider = ev.provider;
      s.model = ev.model;
      s.providers = ev.providers;
      s.cwd = ev.cwd ?? "";
      s.instructions = ev.instructions ?? [];
      s.skills = ev.skills ?? [];
      s.canRetry = ev.canRetry === true;
      s.ready = true;
      return;
    }
    case "assistant_end": {
      const last = lastItem(s);
      if (last?.kind === "assistant" && last.live) closeLive(s);
      else if (ev.text) s.items.push({ kind: "assistant", reasoning: "", text: ev.text, live: false });
      s.usage.input += ev.usage.inputTokens;
      s.usage.output += ev.usage.outputTokens;
      s.usage.cacheRead += ev.usage.cacheReadTokens ?? 0;
      s.context = ev.usage.inputTokens + (ev.usage.cacheReadTokens ?? 0);
      return;
    }
  }

  closeLive(s);
  switch (ev.type) {
    case "user":
      s.items.push({ kind: "user", text: ev.text });
      return;
    case "tool_call": {
      const call: ToolCall = { id: ev.id, name: ev.name, input: ev.input, risk: ev.risk };
      const merge = ev.risk === "read";
      const last = lastItem(s);
      if (merge && last?.kind === "tools" && last.merge) last.calls.push(call);
      else s.items.push({ kind: "tools", merge, calls: [call] });
      return;
    }
    case "tool_result": {
      const call = findCall(s, ev.id);
      if (call) {
        delete call.live;
        call.result = { content: ev.content, isError: ev.isError };
      }
      return;
    }
    case "approval_request":
      addPending(s, ev);
      return;
    case "approval_resolved": {
      const i = s.pending.findIndex((p) => p.id === ev.id);
      if (i >= 0) s.pending.splice(i, 1);
      return;
    }
    case "provider_changed":
      s.provider = ev.provider;
      s.model = ev.model;
      s.items.push({ kind: "notice", text: `Switched to ${ev.provider} · ${ev.model}` });
      return;
    case "status":
      s.status = ev.state;
      s.canRetry = ev.state === "idle" && ev.canRetry === true;
      return;
    case "notice":
      s.items.push({ kind: "notice", text: ev.text });
      return;
    case "error":
      s.items.push({ kind: "error", text: ev.message });
      return;
  }
}

export interface DrainedCommit {
  resetBanner: boolean;
  items: ChatItem[];
}

/**
 * Extracts items that are finalized and safe to emit once into terminal scrollback.
 * Streaming assistant messages, unfinished tool batches, and active mergeable read-tool batches
 * stay in the bottom live region until settled.
 */
export function drainCommittedItems(s: TuiChatState): DrainedCommit {
  const resetBanner = s.resetPending;
  s.resetPending = false;
  const items: ChatItem[] = [];
  while (s.committedCount < s.items.length) {
    const item = s.items[s.committedCount];
    if (!item) break;
    const isLast = s.committedCount === s.items.length - 1;
    if (item.kind === "assistant" && item.live) break;
    if (item.kind === "tools") {
      if (item.calls.some((c) => c.result === undefined)) break;
      if (item.merge && isLast && s.status === "running") break;
    }
    items.push(item);
    s.committedCount++;
  }
  return { resetBanner, items };
}
