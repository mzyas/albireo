import { randomBytes } from "node:crypto";
import { EventEmitter } from "node:events";
import { z } from "zod";
import type { ArtifactStore } from "./artifacts.js";
import { type CapabilityPack, ToolRegistry } from "./capability.js";
import {
  type AutoCompactOptions,
  buildExtractiveSummary,
  type CompactOptions,
  type CompactResult,
  type ContextTransform,
  type ConvertToLlm,
  defaultConvertToLlm,
  estimateTokens,
  findCompactionCut,
  formatCompactionSummary,
  reconstructBranchHistory,
  shouldAutoCompact,
} from "./context.js";
import type { SessionHooks } from "./hooks.js";
import { type InstructionFile, type InstructionInfo, withInstructions } from "./instructions.js";
import { errorMessage } from "./internal.js";
import {
  type ApprovalPolicy,
  type ApprovalResponse,
  createRiskPolicy,
  type PolicyDecision,
  type ToolCapability,
} from "./policy.js";
import type { ProviderRegistry } from "./providers/index.js";
import { eventsFromHistory } from "./replay.js";
import { redactSecrets, type SecretResolver, trackScopedSecrets } from "./secrets.js";
import { createSkillsPack, type SkillEntry, type SkillInfo } from "./skills.js";
import {
  type BackgroundTaskSpec,
  createNonInteractiveChildPolicy,
  DEFAULT_MAX_CONCURRENT_TASKS,
  DEFAULT_MAX_SUBAGENT_DEPTH,
  DEFAULT_SUBAGENT_MAX_STEPS,
  DEFAULT_TASK_TIMEOUT_MS,
  SUBAGENT_TOOL_NAMES,
  type SubagentOptions,
  TaskManager,
} from "./tasks.js";
import {
  type AnyTool,
  normalizeToolOutput,
  type Risk,
  type TaskHost,
  toolCapabilities,
  toolConcurrency,
} from "./tool.js";
import type {
  BackgroundTaskState,
  CheckpointInfo,
  ContentPart,
  HistoryEvent,
  HistoryNode,
  LiveToolState,
  Message,
  Provider,
  QueuedInput,
  SessionTreeState,
  StopReason,
  ToolOutput,
  ToolResultPart,
  TurnResult,
  Usage,
} from "./types.js";

/** Events are what every front end (GUI panel, CLI) consumes. */
export type KernelEvent =
  | { type: "user"; text: string }
  | { type: "text_delta"; text: string }
  | { type: "reasoning_delta"; text: string }
  | { type: "assistant_end"; text: string; stopReason: StopReason; usage: Usage; provider: string; model: string }
  | { type: "tool_call"; id: string; name: string; input: unknown; risk: Risk | "unknown" }
  | { type: "tool_update"; id: string; name: string; text?: string; status?: string; progress?: number }
  | {
      type: "approval_request";
      id: string;
      name: string;
      input: unknown;
      risk: Risk;
      capabilities?: readonly ToolCapability[];
      reason?: string;
      scopeKey?: string;
    }
  | { type: "approval_resolved"; id: string; allow: boolean }
  | { type: "tool_result"; id: string; name: string; content: string; isError: boolean }
  | { type: "queue_changed"; steer: QueuedInput[]; followUp: QueuedInput[] }
  | { type: "task_start"; task: BackgroundTaskState }
  | { type: "task_update"; id: string; progress?: string; text?: string }
  | { type: "task_end"; task: BackgroundTaskState }
  | { type: "history_reset"; reason: "compacted" | "cleared" | "branched"; snapshot: Snapshot }
  | { type: "provider_changed"; provider: string; model: string }
  /** `canRetry` is set when the session goes idle: see `Session.canRetry`. */
  | { type: "status"; state: "idle" | "running"; canRetry?: boolean }
  | { type: "notice"; text: string }
  | { type: "error"; message: string };

export type LoggedEvent = KernelEvent & { seq: number };

/** Streaming deltas, live queue/tool/task updates, and reset snapshots are transient; everything else is logged. */
const TRANSIENT = new Set<KernelEvent["type"]>([
  "text_delta",
  "reasoning_delta",
  "tool_update",
  "task_update",
  "queue_changed",
  "history_reset",
]);

export interface SessionOptions {
  providers: ProviderRegistry;
  provider: string;
  model?: string;
  tools?: AnyTool[];
  packs?: CapabilityPack[];
  cwd?: string;
  system?: string;
  /** Workspace instruction files (see `loadInstructions`), appended to the system prompt. */
  instructions?: InstructionFile[];
  /** Risk levels executed without asking. Default: ["read"]. Mutually exclusive with `policy`. */
  autoApprove?: Risk[];
  /** Kernel-enforced tool approval policy. Mutually exclusive with `autoApprove`. */
  policy?: ApprovalPolicy;
  /** Lifecycle hooks around model requests and tool calls. */
  hooks?: SessionHooks | readonly SessionHooks[];
  /** Optional context transforms run before `convertToLlm` on every model step. */
  transformContext?: ContextTransform | readonly ContextTransform[];
  /** Bridges internal `Message[]` into LLM-ready messages (defaults to `defaultConvertToLlm`). */
  convertToLlm?: ConvertToLlm;
  /** Automatic compaction trigger checked before each model step. */
  autoCompact?: AutoCompactOptions;
  /** Artifact store for offloading oversized tool outputs without truncating history irreversibly. */
  artifacts?: ArtifactStore;
  /** Character threshold above which tool output is offloaded to `artifacts`. */
  artifactThreshold?: number;
  /** Shared host resources passed to tools via `ToolContext.resources`. */
  resources?: Readonly<Record<string, unknown>>;
  /** Discovered domain skills (L0 catalog + on-demand `read_skill` tool). */
  skills?: SkillEntry[];
  /** Scoped service secret resolver; exposed only to tools declaring `secretScope`. */
  secrets?: SecretResolver;
  /** Maximum concurrent background tasks/subagents allowed in this session. */
  maxConcurrentTasks?: number;
  /** Maximum subagent recursion depth (default 1: child subagents cannot spawn further subagents). */
  maxSubagentDepth?: number;
  /** Current subagent depth (0 for root sessions). */
  subagentDepth?: number;
  maxSteps?: number;
  /**
   * Messages of an earlier conversation to continue (from a store). They become `history`, and
   * `snapshot()` shows them as events rebuilt by `eventsFromHistory`. Not reported to `onMessage`.
   */
  history?: Message[];
  /** Full persisted history tree (when restoring v2 branching/compacted sessions). */
  tree?: SessionTreeState;
}

export interface Snapshot {
  log: LoggedEvent[];
  live: { text: string; reasoning: string } | null;
  liveTools?: LiveToolState[];
  queues?: { steer: QueuedInput[]; followUp: QueuedInput[] };
  tasks?: BackgroundTaskState[];
  status: "idle" | "running";
  provider: string;
  model: string;
  providers: string[];
  pending: Extract<KernelEvent, { type: "approval_request" }>[];
  /** The workspace root the tools work in, or empty when running domain-agnostically. */
  cwd: string;
  /** Instruction files in the system prompt (names and sizes only). */
  instructions: InstructionInfo[];
  /** Loaded domain skills (L0 catalog names and descriptions only). */
  skills?: SkillInfo[];
  canRetry: boolean;
}

const MAX_LOG = 5000;
const MAX_TOOL_OUTPUT = 30_000;

interface CallOutcome {
  part: ContentPart;
  stopTurn: boolean;
  notice?: string;
}

type LoopEntry = { kind: "send"; text: string } | { kind: "retry" } | { kind: "drain" };
type ToolCallPart = Extract<ContentPart, { type: "tool_call" }>;

function isArray<T>(value: T | readonly T[]): value is readonly T[] {
  return Array.isArray(value);
}

function newHistoryId(): string {
  return `e_${Date.now().toString(36)}_${randomBytes(4).toString("hex")}`;
}

function clipOutput(output: ToolOutput): ToolOutput {
  if (output.text.length <= MAX_TOOL_OUTPUT) return output;
  return {
    ...output,
    text: `${output.text.slice(0, MAX_TOOL_OUTPUT)}\n…[truncated]`,
  };
}

function clipLiveTail(text: string): string {
  return text.length <= MAX_TOOL_OUTPUT ? text : text.slice(-MAX_TOOL_OUTPUT);
}

function redactToolOutput(out: ToolOutput, secrets: ReadonlySet<string>): ToolOutput {
  const redactedText = redactSecrets(out.text, secrets);
  const redactedParts = out.parts?.map((part) =>
    part.type === "text" ? { ...part, text: redactSecrets(part.text, secrets) } : part,
  );
  if (redactedText === out.text && (!redactedParts || redactedParts.every((p, i) => p === out.parts?.[i]))) {
    return out;
  }
  return {
    ...out,
    text: redactedText,
    ...(redactedParts ? { parts: redactedParts } : {}),
  };
}

function messagePreview(m: Message): string {
  const text = m.content
    .flatMap((p) => {
      if (p.type === "text" && p.text.trim()) return [p.text.trim()];
      if (p.type === "image") return [`[image: ${p.mimeType}]`];
      if (p.type === "tool_call") return [`[${p.name}]`];
      if (p.type === "tool_result") return [p.isError ? "[tool error]" : "[tool result]"];
      return [];
    })
    .join(" ")
    .replace(/\s+/g, " ")
    .trim();
  return text.length > 80 ? `${text.slice(0, 79)}…` : text;
}

export class Session {
  readonly history: Message[] = [];
  private nodes = new Map<string, HistoryNode>();
  private headId: string | null = null;
  private log: LoggedEvent[] = [];
  private bus = new EventEmitter();
  private messageListeners = new Set<(message: Message) => void>();
  private historyListeners = new Set<(event: HistoryEvent) => void>();
  private seq = 0;
  private running = false;
  private abortCtl?: AbortController;
  private live: { text: string; reasoning: string } | null = null;
  private liveTools = new Map<string, LiveToolState>();
  private steerQueue: QueuedInput[] = [];
  private followUpQueue: QueuedInput[] = [];
  private queueSeq = 0;
  private idleWaiters = new Set<() => void>();
  private pending = new Map<string, (response: ApprovalResponse) => void>();
  private pendingEvents = new Map<string, Extract<KernelEvent, { type: "approval_request" }>>();
  private toolRegistry: ToolRegistry;
  private policy: ApprovalPolicy;
  private rememberedApprovals = new Set<string>();
  private hooks: readonly SessionHooks[];
  private contextTransforms: readonly ContextTransform[];
  private convertToLlm: ConvertToLlm;
  private autoCompact?: AutoCompactOptions;
  private artifacts?: ArtifactStore;
  private artifactThreshold: number;
  private lastContextTokens = 0;
  private baseResources: Readonly<Record<string, unknown>>;
  private secrets?: SecretResolver;
  private taskManager: TaskManager;
  private readonly subagentDepth: number;
  private readonly maxSubagentDepth: number;
  private disposed = false;
  private maxSteps: number;
  private baseSystem: string;
  private rawInstructions: readonly InstructionFile[];
  readonly instructions: InstructionInfo[];
  private readonly rawSkills: SkillEntry[];
  readonly skills: SkillInfo[];
  private registry: ProviderRegistry;
  private provider: Provider;
  private _model: string;
  /** True when the model was chosen explicitly, so a provider refresh keeps it. */
  private modelPinned: boolean;
  readonly cwd: string;

  constructor(opts: SessionOptions) {
    if (opts.policy !== undefined && opts.autoApprove !== undefined) {
      throw new Error("Pass either policy or autoApprove, not both.");
    }
    this.registry = opts.providers;
    this.provider = this.registry.get(opts.provider);
    this._model = opts.model ?? this.provider.defaultModel;
    this.modelPinned = opts.model !== undefined;
    this.toolRegistry = new ToolRegistry(opts.tools ?? [], opts.packs ?? []);
    this.rawSkills = (opts.skills ?? []).map((s) => ({ ...s }));
    this.skills = this.rawSkills.map(({ name, description, source, bytes }) => ({
      name,
      description,
      source,
      bytes,
    }));
    if (
      opts.skills &&
      opts.skills.length > 0 &&
      !this.toolRegistry.has("read_skill") &&
      !this.toolRegistry.packIds().includes("skills")
    ) {
      this.toolRegistry.mount(createSkillsPack(opts.skills));
    }
    this.policy = opts.policy ?? createRiskPolicy(opts.autoApprove ?? ["read"]);
    this.hooks = opts.hooks ? (isArray(opts.hooks) ? [...opts.hooks] : [opts.hooks]) : [];
    this.contextTransforms = opts.transformContext
      ? isArray(opts.transformContext)
        ? [...opts.transformContext]
        : [opts.transformContext]
      : [];
    this.convertToLlm = opts.convertToLlm ?? defaultConvertToLlm;
    this.autoCompact = opts.autoCompact;
    this.artifacts = opts.artifacts;
    this.artifactThreshold = opts.artifactThreshold ?? MAX_TOOL_OUTPUT;
    this.baseResources = opts.resources ? { ...opts.resources } : {};
    this.secrets = opts.secrets;
    this.subagentDepth = opts.subagentDepth ?? 0;
    this.maxSubagentDepth = opts.maxSubagentDepth ?? DEFAULT_MAX_SUBAGENT_DEPTH;
    this.taskManager = new TaskManager({
      maxConcurrent: opts.maxConcurrentTasks ?? DEFAULT_MAX_CONCURRENT_TASKS,
      callbacks: {
        onStart: (task) => this.emit({ type: "task_start", task }),
        onUpdate: (id, update) => this.emit({ type: "task_update", id, ...update }),
        onEnd: (task) => this.emit({ type: "task_end", task }),
        onDeliver: (mode, message) => {
          if (this.disposed) return;
          if (mode === "steer") this.steer(message);
          else this.followUp(message);
        },
        offloadOutput: async (label, text) => {
          if (!this.artifacts) return text;
          const meta = await this.artifacts.put({
            data: text,
            mimeType: "text/plain",
            summary: `Task output: ${label}`,
          });
          return (
            `${text.slice(0, 4_000)}\n` +
            `…[task output offloaded to artifact ${meta.id} (${meta.bytes} bytes); ` +
            `use read_artifact(id="${meta.id}", offset=0) to inspect]`
          );
        },
      },
    });
    this.maxSteps = opts.maxSteps ?? 30;
    this.cwd = opts.cwd ?? "";
    const instructions = opts.instructions ?? [];
    this.rawInstructions = instructions.map((f) => ({ ...f }));
    this.instructions = instructions.map(({ content: _content, ...info }) => info);
    this.baseSystem =
      opts.system ??
      (this.cwd
        ? `You are Albiagent, a careful coding agent working in ${this.cwd} (platform: ${process.platform}). ` +
          `Use the provided tools to inspect and change files. Be concise.`
        : `You are Albiagent, a careful general-purpose agent (platform: ${process.platform}). ` +
          `Use the provided tools when helpful. Be concise.`);

    if (opts.tree) {
      for (const node of opts.tree.nodes) {
        this.nodes.set(node.id, { ...node, message: { ...node.message } });
      }
      this.headId = opts.tree.headId;
      const { messages } = reconstructBranchHistory(this.nodes, this.headId);
      this.history.push(...messages);
    } else if (opts.history?.length) {
      let prevId: string | null = null;
      const baseAt = Date.now();
      for (const raw of opts.history) {
        const cloned: Message = { ...raw };
        const id = cloned.id ?? newHistoryId();
        const node: HistoryNode = {
          id,
          parentId: prevId,
          at: cloned.meta?.at ?? baseAt,
          message: cloned,
          ...(cloned.kind === "compaction" ? { resetBranch: true } : {}),
        };
        this.nodes.set(id, node);
        this.history.push(cloned);
        prevId = id;
      }
      this.headId = prevId;
    }

    if (this.history.length > 0) {
      for (const e of eventsFromHistory(this.history, (name) => this.toolRegistry.get(name)?.risk ?? "unknown")) {
        this.append(e);
      }
    }
  }

  get providerId(): string {
    return this.provider.id;
  }
  get model(): string {
    return this._model;
  }
  get status(): "idle" | "running" {
    return this.running ? "running" : "idle";
  }
  get tools(): AnyTool[] {
    return this.toolRegistry.list();
  }
  get packs(): string[] {
    return this.toolRegistry.packIds();
  }
  /** How many tool calls wait for the user's answer right now. */
  get pendingApprovals(): number {
    return this.pendingEvents.size;
  }
  /**
   * True when the history ends with a user message that the model has not answered: the last turn
   * failed, was aborted or refused. `retry()` then runs it again without adding a message.
   */
  get canRetry(): boolean {
    const last = this.history[this.history.length - 1];
    return !this.running && last?.role === "user" && last.kind !== "compaction" && last.kind !== "notice";
  }

  on(listener: (e: LoggedEvent) => void): () => void {
    this.bus.on("event", listener);
    return () => this.bus.off("event", listener);
  }

  /**
   * Called with every message once it has been added to `history`: the user's message, each assistant
   * message, and each batch of tool results. `history` only ever grows on a branch; listeners that
   * throw are ignored so persistence never breaks the conversation.
   */
  onMessage(listener: (message: Message) => void): () => void {
    this.messageListeners.add(listener);
    return () => this.messageListeners.delete(listener);
  }

  /** Called for append-only tree mutations: messages, compactions, clears, and branch switches. */
  onHistoryEvent(listener: (event: HistoryEvent) => void): () => void {
    this.historyListeners.add(listener);
    return () => this.historyListeners.delete(listener);
  }

  queues(): { steer: QueuedInput[]; followUp: QueuedInput[] } {
    return {
      steer: this.steerQueue.map((q) => ({ ...q })),
      followUp: this.followUpQueue.map((q) => ({ ...q })),
    };
  }

  checkpoints(): CheckpointInfo[] {
    const { nodes: activeNodes } = reconstructBranchHistory(this.nodes, this.headId);
    const activeIds = new Set(activeNodes.map((n) => n.id));
    return [...this.nodes.values()].map((n) => ({
      id: n.id,
      parentId: n.parentId,
      at: n.at,
      role: n.message.role,
      kind: n.message.kind ?? "message",
      preview: messagePreview(n.message),
      active: activeIds.has(n.id),
    }));
  }

  treeState(): SessionTreeState {
    return {
      headId: this.headId,
      nodes: [...this.nodes.values()].map((n) => ({ ...n })),
    };
  }

  snapshot(): Snapshot {
    return {
      log: [...this.log],
      live: this.live ? { ...this.live } : null,
      liveTools: [...this.liveTools.values()].map((t) => ({ ...t })),
      queues: this.queues(),
      tasks: this.tasks(),
      status: this.status,
      provider: this.providerId,
      model: this.model,
      providers: this.registry.ids(),
      pending: [...this.pendingEvents.values()],
      cwd: this.cwd,
      instructions: this.instructions.map((i) => ({ ...i })),
      skills: this.skills.map((s) => ({ ...s })),
      canRetry: this.canRetry,
    };
  }

  /** Replace standalone tools between turns; mounted packs are untouched unless names conflict. */
  setTools(tools: readonly AnyTool[]): void {
    if (this.running) throw new Error("Cannot change tools while a turn is running");
    this.toolRegistry.replaceStandalone(tools);
  }

  /** Mount a capability pack between turns. */
  mountPack(pack: CapabilityPack): void {
    if (this.running) throw new Error("Cannot mount a capability pack while a turn is running");
    this.toolRegistry.mount(pack);
  }

  /** Unmount a capability pack between turns and run its cleanup hook if present. */
  async unmountPack(packId: string): Promise<boolean> {
    if (this.running) throw new Error("Cannot unmount a capability pack while a turn is running");
    return this.toolRegistry.unmount(packId);
  }

  /** Forget session-scoped approvals granted via `approve(id, { allow: true, remember: "session" })`. */
  clearRememberedApprovals(): void {
    this.rememberedApprovals.clear();
  }

  /** List all background tasks/subagents tracked in this session. */
  tasks(): BackgroundTaskState[] {
    return this.taskManager.list();
  }

  /** Fetch one background task/subagent snapshot by ID. */
  getTask(id: string): BackgroundTaskState | undefined {
    return this.taskManager.get(id);
  }

  /** Launch a host-defined asynchronous background task bound to this session. */
  startBackgroundTask(spec: BackgroundTaskSpec): BackgroundTaskState {
    return this.taskManager.start(spec);
  }

  /** Launch an asynchronous subagent with an isolated context and non-interactive child policy. */
  spawnSubagent(opts: SubagentOptions): BackgroundTaskState {
    this.assertNotDisposed();
    if (this.subagentDepth >= this.maxSubagentDepth) {
      throw new Error(`Maximum subagent recursion depth (${this.maxSubagentDepth}) reached.`);
    }
    const providerId = opts.provider ?? this.providerId;
    const resolvedProvider = this.registry.get(providerId);
    const model = opts.model ?? (providerId === this.providerId ? this._model : resolvedProvider.defaultModel);
    const inheritSkills = opts.tools === undefined && this.rawSkills.length > 0;
    const childTools = opts.tools
      ? [...opts.tools]
      : this.toolRegistry.list().filter((t) => {
          if (t.risk !== "read" || SUBAGENT_TOOL_NAMES.has(t.name)) return false;
          if (!opts.inheritSecrets && toolCapabilities(t).includes("mcp.call")) return false;
          if (inheritSkills && t.name === "read_skill") return false;
          return true;
        });
    const childPolicy = createNonInteractiveChildPolicy(this.policy);
    const childSystem =
      opts.system ??
      (this.cwd
        ? `You are an isolated Albiagent subagent handling "${opts.label}" in ${this.cwd} (platform: ${process.platform}). Be thorough, accurate, and return a clear final answer.`
        : `You are an isolated Albiagent subagent handling "${opts.label}" (platform: ${process.platform}). Be thorough, accurate, and return a clear final answer.`);
    const childMaxSteps = Math.min(opts.maxSteps ?? DEFAULT_SUBAGENT_MAX_STEPS, this.maxSteps);

    return this.taskManager.start({
      kind: "subagent",
      label: opts.label,
      deliver: opts.deliver ?? "follow_up",
      timeoutMs: opts.timeoutMs ?? DEFAULT_TASK_TIMEOUT_MS,
      provider: providerId,
      model,
      run: async ({ signal, reportProgress }) => {
        if (signal.aborted) throw new Error("Cancelled.");
        const child = new Session({
          providers: this.registry,
          provider: providerId,
          model,
          tools: childTools,
          cwd: this.cwd || undefined,
          system: childSystem,
          instructions: [...this.rawInstructions],
          ...(inheritSkills ? { skills: this.rawSkills.map((s) => ({ ...s })) } : {}),
          policy: childPolicy,
          artifacts: this.artifacts,
          ...(opts.inheritSecrets && this.secrets ? { secrets: this.secrets } : {}),
          maxSteps: childMaxSteps,
          subagentDepth: this.subagentDepth + 1,
          maxSubagentDepth: this.maxSubagentDepth,
        });

        let lastError: string | undefined;
        let streamedText = "";
        const off = child.on((ev) => {
          if (ev.type === "tool_call") {
            reportProgress(`Running ${ev.name}…`);
          } else if (ev.type === "text_delta") {
            streamedText += ev.text;
            const snippet = streamedText.length <= 240 ? streamedText : `…${streamedText.slice(-240)}`;
            reportProgress(snippet, ev.text);
          } else if (ev.type === "error") {
            lastError = ev.message;
          }
        });
        const onAbort = () => child.abort();
        signal.addEventListener("abort", onAbort, { once: true });

        try {
          await child.send(opts.prompt);
        } finally {
          signal.removeEventListener("abort", onAbort);
          off();
          await child.dispose();
        }

        if (signal.aborted) throw new Error("Aborted.");
        const lastAssistant = [...child.history].reverse().find((m) => m.role === "assistant");
        if (!lastAssistant && lastError) throw new Error(lastError);
        const answer = lastAssistant
          ? lastAssistant.content
              .flatMap((p) => (p.type === "text" && p.text ? [p.text] : []))
              .join("")
              .trim()
          : "";
        if (!answer && lastError) throw new Error(lastError);
        return answer || "(Subagent completed with no text output.)";
      },
    });
  }

  /** Cancel one running background task/subagent by ID. */
  cancelTask(id: string): boolean {
    return this.taskManager.cancel(id);
  }

  /** Cancel all running background tasks/subagents in this session. */
  cancelAllTasks(): number {
    return this.taskManager.cancelAll();
  }

  /** Resolve when a specific task settles. */
  waitForTask(id: string): Promise<BackgroundTaskState | undefined> {
    return this.taskManager.waitFor(id);
  }

  /** Resolve when all currently tracked background tasks/subagents settle. */
  waitForTasks(): Promise<void> {
    return this.taskManager.waitForAll();
  }

  /** Abort active turn/subagents and unmount all mounted capability packs. */
  async dispose(): Promise<void> {
    this.disposed = true;
    this.abort();
    if (this.running) {
      await new Promise<void>((resolve) => {
        const timer = setTimeout(resolve, 2_000);
        timer.unref?.();
        void this.waitForIdle().then(() => {
          clearTimeout(timer);
          resolve();
        });
      });
    }
    await this.taskManager.dispose();
    for (const packId of this.toolRegistry.packIds()) {
      try {
        await this.toolRegistry.unmount(packId);
      } catch {
        // Ensure every mounted pack gets a chance to clean up.
      }
    }
  }

  private assertNotDisposed(): void {
    if (this.disposed) throw new Error("Session has been disposed.");
  }

  /** Switch vendor/model between turns; the neutral history carries over. */
  switchProvider(id: string, model?: string): void {
    this.assertNotDisposed();
    if (this.running) throw new Error("Cannot switch provider while a turn is running");
    this.provider = this.registry.get(id);
    this._model = model ?? this.provider.defaultModel;
    this.modelPinned = model !== undefined;
    this.emit({ type: "provider_changed", provider: this.providerId, model: this._model });
  }

  /**
   * Re-read the current provider from the registry, e.g. after its credentials were re-registered.
   * Between turns only. An explicitly chosen model is kept; otherwise the new default applies.
   * Emits `provider_changed` only when the model actually changes.
   */
  refreshProvider(): void {
    this.assertNotDisposed();
    if (this.running) throw new Error("Cannot refresh provider while a turn is running");
    const before = this._model;
    this.provider = this.registry.get(this.provider.id);
    if (!this.modelPinned) this._model = this.provider.defaultModel;
    if (this._model !== before) this.emit({ type: "provider_changed", provider: this.providerId, model: this._model });
  }

  approve(id: string, response: ApprovalResponse): void {
    this.pending.get(id)?.(response);
  }

  abort(): void {
    if (this.steerQueue.length > 0 || this.followUpQueue.length > 0) {
      this.steerQueue.length = 0;
      this.followUpQueue.length = 0;
      this.emitQueues();
    }
    this.abortCtl?.abort();
  }

  /** Compact older history turns into a summary checkpoint while keeping the recent tail verbatim. */
  async compact(opts: CompactOptions = {}): Promise<CompactResult> {
    this.assertNotDisposed();
    if (this.running) throw new Error("Cannot compact while a turn is running");
    this.running = true;
    this.abortCtl = new AbortController();
    const signal = this.abortCtl.signal;
    this.emit({ type: "status", state: "running" });
    try {
      return await this.compactInternal(opts, signal);
    } finally {
      this.running = false;
      this.abortCtl = undefined;
      this.emit({ type: "status", state: "idle", canRetry: this.canRetry });
      this.wakeIdleWaiters();
    }
  }

  /** Reset the active branch to empty while preserving earlier tree nodes for branching back. */
  clear(): void {
    this.assertNotDisposed();
    if (this.running) throw new Error("Cannot clear while a turn is running");
    const prevHead = this.headId;
    const at = Date.now();
    const id = newHistoryId();
    this.headId = null;
    this.history.length = 0;
    this.lastContextTokens = 0;
    this.notifyHistory({ type: "clear", id, parentId: prevHead, at });
    this.rebuildLogAndReset(
      "cleared",
      "Conversation cleared. External side effects from earlier turns are not undone.",
    );
  }

  /** Switch the active branch to an earlier checkpoint node (or `null` for an empty root). */
  branch(targetId: string | null): void {
    this.assertNotDisposed();
    if (this.running) throw new Error("Cannot branch while a turn is running");
    if (targetId !== null && !this.nodes.has(targetId)) {
      throw new Error(`Unknown checkpoint: ${targetId}`);
    }
    const at = Date.now();
    this.headId = targetId;
    const { messages } = reconstructBranchHistory(this.nodes, targetId);
    this.history.splice(0, this.history.length, ...messages);
    this.lastContextTokens = 0;
    this.notifyHistory({ type: "branch", targetId, at });
    this.rebuildLogAndReset(
      "branched",
      targetId === null
        ? "Branched to empty root. External side effects from earlier turns are not undone."
        : "Branched to earlier checkpoint. External side effects from earlier turns are not undone.",
    );
  }

  /** Queue a steering message: interrupts at the next safe tool boundary, or starts immediately if idle. */
  steer(text: string): QueuedInput {
    this.assertNotDisposed();
    const item: QueuedInput = { id: `q_${++this.queueSeq}`, kind: "steer", text, at: Date.now() };
    this.steerQueue.push(item);
    this.emitQueues();
    if (!this.running) void this.runLoop({ kind: "drain" });
    return { ...item };
  }

  /** Queue a follow-up message: waits until the active turn and tool chains settle, then runs next. */
  followUp(text: string): QueuedInput {
    this.assertNotDisposed();
    const item: QueuedInput = { id: `q_${++this.queueSeq}`, kind: "follow_up", text, at: Date.now() };
    this.followUpQueue.push(item);
    this.emitQueues();
    if (!this.running) void this.runLoop({ kind: "drain" });
    return { ...item };
  }

  /** Remove a still-queued steering or follow-up message before it is consumed. */
  cancelQueued(id: string): boolean {
    const steerIndex = this.steerQueue.findIndex((q) => q.id === id);
    if (steerIndex >= 0) {
      this.steerQueue.splice(steerIndex, 1);
      this.emitQueues();
      return true;
    }
    const followIndex = this.followUpQueue.findIndex((q) => q.id === id);
    if (followIndex >= 0) {
      this.followUpQueue.splice(followIndex, 1);
      this.emitQueues();
      return true;
    }
    return false;
  }

  /** Resolves immediately when idle, or once the active turn and any queued turns finish. */
  waitForIdle(): Promise<void> {
    if (!this.running) return Promise.resolve();
    return new Promise<void>((resolve) => {
      this.idleWaiters.add(resolve);
    });
  }

  async send(text: string): Promise<void> {
    this.assertNotDisposed();
    await this.runLoop({ kind: "send", text });
  }

  /** Runs the last turn again, from the history as it is: nothing is added to it. See `canRetry`. */
  async retry(): Promise<void> {
    this.assertNotDisposed();
    if (!this.running && !this.canRetry) {
      this.emit({ type: "error", message: "There is nothing to retry" });
      return;
    }
    await this.runLoop({ kind: "retry" });
  }

  /** Outer loop: runs the initial turn and then drains any queued steering/follow-up turns until idle. */
  private async runLoop(entry: LoopEntry): Promise<void> {
    if (this.running) {
      this.emit({ type: "error", message: "A turn is already running" });
      return;
    }
    this.running = true;
    this.abortCtl = new AbortController();
    const signal = this.abortCtl.signal;
    this.emit({ type: "status", state: "running" });

    try {
      let first = true;
      while (!signal.aborted) {
        if (first) {
          first = false;
          if (entry.kind === "send") {
            this.commitUserText(entry.text);
          } else if (entry.kind === "drain") {
            if (!this.dequeueNextUserTurn()) break;
          }
        } else if (!this.dequeueNextUserTurn()) {
          break;
        }

        await this.runSteps(signal);
      }
    } catch (err) {
      if (signal.aborted) this.emit({ type: "notice", text: "Aborted." });
      else this.emit({ type: "error", message: errorMessage(err) });
    } finally {
      this.live = null;
      this.liveTools.clear();
      for (const resolve of [...this.pending.values()]) resolve(false);
      this.running = false;
      this.abortCtl = undefined;
      this.emit({ type: "status", state: "idle", canRetry: this.canRetry });
      this.wakeIdleWaiters();
    }
  }

  /** Inner loop: calls the model and runs tool call batches until no tool calls remain or steering intervenes. */
  private async runSteps(signal: AbortSignal): Promise<void> {
    let autoCompactPaused = false;
    for (let step = 0; step < this.maxSteps; step++) {
      if (this.autoCompact && !autoCompactPaused) {
        const check = shouldAutoCompact(this.history, this.lastContextTokens, this.autoCompact);
        if (check.trigger) {
          const beforeTokens = estimateTokens(this.history);
          const compacted = await this.compactInternal(this.autoCompact, signal);
          if (!compacted.compacted || estimateTokens(this.history) >= beforeTokens) {
            autoCompactPaused = true;
          }
        }
      }

      const provider = this.provider;
      const model = this._model;
      let system = this.buildSystemPrompt();
      let messages: Message[] = [...this.history];
      let tools = this.toolRegistry.specs();

      for (const transform of this.contextTransforms) {
        messages = await transform(messages, {
          provider: provider.id,
          model,
          step,
          cwd: this.cwd || undefined,
          lastContextTokens: this.lastContextTokens,
          signal,
        });
      }
      messages = await this.convertToLlm(messages);

      for (const hook of this.hooks) {
        if (!hook.beforeModelCall) continue;
        const next = await hook.beforeModelCall({
          provider: provider.id,
          model,
          step,
          system,
          messages,
          tools,
          cwd: this.cwd || undefined,
          signal,
        });
        if (!next) continue;
        if (next.system !== undefined) system = next.system;
        if (next.messages !== undefined) messages = [...next.messages];
        if (next.tools !== undefined) tools = [...next.tools];
      }

      if (signal.aborted) {
        this.emit({ type: "notice", text: "Aborted." });
        break;
      }

      this.live = { text: "", reasoning: "" };
      let res: TurnResult;
      try {
        res = await provider.runTurn({ model, system, messages, tools, signal }, (ev) => {
          if (this.live) this.live[ev.type === "text_delta" ? "text" : "reasoning"] += ev.text;
          this.emit(ev);
        });
      } finally {
        this.live = null;
      }

      const text = res.message.content.flatMap((p) => (p.type === "text" ? [p.text] : [])).join("");
      this.lastContextTokens = res.usage.inputTokens + (res.usage.cacheReadTokens ?? 0);
      this.emit({
        type: "assistant_end",
        text,
        stopReason: res.stopReason,
        usage: res.usage,
        provider: provider.id,
        model,
      });

      if (res.stopReason === "refusal") {
        // Drop the turn: it may hold a half-formed tool call that can never be answered.
        this.emit({ type: "notice", text: "The model refused this request." });
        break;
      }
      const message: Message = {
        ...res.message,
        meta: { provider: provider.id, model, stopReason: res.stopReason, usage: res.usage, at: Date.now() },
      };
      this.commit(message);

      const calls = message.content.filter((p): p is ToolCallPart => p.type === "tool_call");
      if (calls.length === 0) {
        if (res.stopReason === "max_tokens") this.emit({ type: "notice", text: "Output hit the token limit." });
        if (!signal.aborted && this.steerQueue.length > 0 && step < this.maxSteps - 1) {
          this.drainSteerQueue();
          continue;
        }
        break;
      }

      const batches = this.groupToolBatches(calls);
      const results: ContentPart[] = [];
      let stopTurn = false;
      const notices: string[] = [];

      for (const batch of batches) {
        if (res.stopReason === "max_tokens") {
          // A tool input cut off at the limit may still parse; never run it.
          for (const call of batch) {
            results.push(
              this.fail(call.id, call.name, "Output was truncated at the token limit; retry with a smaller call."),
            );
          }
          continue;
        }
        if (signal.aborted) {
          for (const call of batch) results.push(this.fail(call.id, call.name, "Aborted by user."));
          continue;
        }
        if (stopTurn) {
          for (const call of batch) {
            results.push(this.fail(call.id, call.name, "Skipped because the turn was stopped."));
          }
          continue;
        }
        if (this.steerQueue.length > 0) {
          for (const call of batch) {
            results.push(this.fail(call.id, call.name, "Skipped due to user steering message."));
          }
          continue;
        }

        const outcomes =
          batch.length === 1
            ? [await this.runCall(batch[0] as ToolCallPart, signal)]
            : await Promise.all(batch.map((call) => this.runCall(call, signal)));
        for (const outcome of outcomes) {
          results.push(outcome.part);
          if (outcome.stopTurn) stopTurn = true;
          if (outcome.notice) notices.push(outcome.notice);
        }
      }

      this.commit({ role: "user", content: results });
      if (signal.aborted) {
        this.emit({ type: "notice", text: "Aborted." });
        break;
      }
      for (const notice of notices) this.emit({ type: "notice", text: notice });
      if (stopTurn) break;
      if (this.steerQueue.length > 0 && step < this.maxSteps - 1) {
        this.drainSteerQueue();
        continue;
      }
      if (step === this.maxSteps - 1) this.emit({ type: "notice", text: `Stopped after ${this.maxSteps} steps.` });
    }
  }

  // ---- internals -----------------------------------------------------------

  private async compactInternal(opts: CompactOptions, signal: AbortSignal): Promise<CompactResult> {
    const cut = findCompactionCut(this.history, opts.keepRecent ?? 4);
    if (cut <= 0) {
      this.emit({ type: "notice", text: "Nothing to compact yet." });
      return { compacted: false, summary: "", droppedCount: 0, keptCount: this.history.length };
    }

    const dropped = this.history.slice(0, cut);
    const kept = this.history.slice(cut);
    const summary = await this.summarizeMessages(dropped, opts, signal);
    const formatted = formatCompactionSummary(summary);
    const at = Date.now();
    const nodeId = newHistoryId();
    const compactionMessage: Message = {
      id: nodeId,
      role: "user",
      kind: "compaction",
      content: [{ type: "text", text: formatted }],
    };
    const compactionNode: HistoryNode = {
      id: nodeId,
      parentId: this.headId,
      at,
      message: compactionMessage,
      resetBranch: true,
    };
    this.nodes.set(compactionNode.id, compactionNode);

    let prevId = compactionNode.id;
    const keptNodes: HistoryNode[] = [];
    const nextHistory: Message[] = [compactionMessage];
    for (const msg of kept) {
      const nextId = newHistoryId();
      const cloned: Message = { ...msg, id: nextId };
      const node: HistoryNode = { id: nextId, parentId: prevId, at, message: cloned };
      this.nodes.set(nextId, node);
      keptNodes.push(node);
      nextHistory.push(cloned);
      prevId = nextId;
    }

    this.headId = prevId;
    this.history.splice(0, this.history.length, ...nextHistory);
    this.lastContextTokens = 0;

    this.notifyHistory({ type: "compaction", node: compactionNode, summary, kept: keptNodes });
    this.rebuildLogAndReset("compacted", `Compacted ${dropped.length} earlier message(s); kept ${kept.length}.`);

    return {
      compacted: true,
      summary,
      droppedCount: dropped.length,
      keptCount: kept.length,
      nodeId: compactionNode.id,
    };
  }

  private async summarizeMessages(
    dropped: readonly Message[],
    opts: CompactOptions,
    signal: AbortSignal,
  ): Promise<string> {
    if (opts.summarizer) {
      const text = (await opts.summarizer({ messages: dropped, instructions: opts.instructions, signal })).trim();
      return text || buildExtractiveSummary(dropped);
    }

    const llmMessages = defaultConvertToLlm(dropped);
    const promptLines = [
      "Summarize the conversation above concisely so work can continue without losing context.",
      "Preserve user goals, decisions made, files or artifacts touched, tool outcomes, errors, and next steps.",
    ];
    if (opts.instructions?.trim()) promptLines.push(`Additional focus: ${opts.instructions.trim()}`);
    try {
      const res = await this.provider.runTurn(
        {
          model: this._model,
          system: "You are a precise conversation summarizer. Return plain markdown summary text only.",
          messages: [...llmMessages, { role: "user", content: [{ type: "text", text: promptLines.join("\n") }] }],
          tools: [],
          signal,
        },
        () => {},
      );
      const text = res.message.content
        .flatMap((p) => (p.type === "text" ? [p.text] : []))
        .join("")
        .trim();
      return text || buildExtractiveSummary(dropped);
    } catch (err) {
      if (signal.aborted) throw err;
      return buildExtractiveSummary(dropped);
    }
  }

  private rebuildLogAndReset(reason: "compacted" | "cleared" | "branched", noticeText?: string): void {
    this.log = [];
    this.pending.clear();
    this.pendingEvents.clear();
    for (const e of eventsFromHistory(this.history, (name) => this.toolRegistry.get(name)?.risk ?? "unknown")) {
      this.append(e);
    }
    if (noticeText) this.append({ type: "notice", text: noticeText });
    this.emit({ type: "history_reset", reason, snapshot: this.snapshot() });
  }

  private wakeIdleWaiters(): void {
    for (const waiter of [...this.idleWaiters]) {
      this.idleWaiters.delete(waiter);
      waiter();
    }
  }

  private groupToolBatches(calls: readonly ToolCallPart[]): ToolCallPart[][] {
    const batches: ToolCallPart[][] = [];
    let parallelBatch: ToolCallPart[] = [];
    const flushParallel = () => {
      if (parallelBatch.length > 0) {
        batches.push(parallelBatch);
        parallelBatch = [];
      }
    };
    for (const call of calls) {
      const tool = this.toolRegistry.get(call.name);
      if (tool && toolConcurrency(tool) === "parallel") {
        parallelBatch.push(call);
      } else {
        flushParallel();
        batches.push([call]);
      }
    }
    flushParallel();
    return batches;
  }

  private commitUserText(text: string): void {
    this.commit({ role: "user", content: [{ type: "text", text }] });
    this.emit({ type: "user", text });
  }

  private emitQueues(): void {
    this.emit({ type: "queue_changed", ...this.queues() });
  }

  private drainSteerQueue(): void {
    const drained = this.steerQueue.splice(0);
    if (drained.length === 0) return;
    this.emitQueues();
    for (const item of drained) this.commitUserText(item.text);
  }

  private dequeueNextUserTurn(): boolean {
    const next = this.steerQueue.shift() ?? this.followUpQueue.shift();
    if (!next) return false;
    this.emitQueues();
    this.commitUserText(next.text);
    return true;
  }

  private buildSystemPrompt(): string {
    const parts = [this.baseSystem, ...this.toolRegistry.prompts()];
    return withInstructions(parts.join("\n\n"), this.rawInstructions);
  }

  private fail(id: string, name: string, message: string): ContentPart {
    this.emit({ type: "tool_result", id, name, content: message, isError: true });
    return { type: "tool_result", callId: id, content: message, isError: true };
  }

  private async offloadArtifact(toolName: string, normalized: ToolOutput): Promise<ToolOutput> {
    if (!this.artifacts) return clipOutput(normalized);
    try {
      const full = normalized.text;
      const summary = `${toolName} output (${full.length} chars)`;
      const meta = await this.artifacts.put({
        data: full,
        mimeType: "text/plain",
        summary,
      });
      const previewLen = Math.min(2_000, Math.max(80, Math.floor(this.artifactThreshold / 2)));
      const preview = full.slice(0, previewLen);
      const text =
        `${preview}\n…[output offloaded to artifact ${meta.id} (${meta.bytes} bytes, ${full.length} chars); ` +
        `use read_artifact(id="${meta.id}", offset=${previewLen}) to inspect the rest]`;
      const parts: ToolResultPart[] = [
        ...(normalized.parts ?? []),
        { type: "artifact_ref", id: meta.id, mimeType: meta.mimeType, summary: meta.summary, bytes: meta.bytes },
      ];
      return clipOutput({ ...normalized, text, parts });
    } catch {
      return clipOutput(normalized);
    }
  }

  private async runCall(call: ToolCallPart, signal: AbortSignal): Promise<CallOutcome> {
    const tool = this.toolRegistry.get(call.name);
    this.emit({ type: "tool_call", id: call.id, name: call.name, input: call.input, risk: tool?.risk ?? "unknown" });
    if (!tool) return { part: this.fail(call.id, call.name, `Unknown tool: ${call.name}`), stopTurn: false };

    // Models can emit malformed input; validate before hooks, policy, or execution.
    const parsed = tool.input.safeParse(call.input);
    if (!parsed.success) {
      return {
        part: this.fail(call.id, call.name, `Invalid input: ${z.prettifyError(parsed.error)}`),
        stopTurn: false,
      };
    }

    const capabilities = toolCapabilities(tool);
    const before = await this.runBeforeToolHooks(call, tool, parsed.data, capabilities, signal);
    if (!before.ok) return { part: this.fail(call.id, call.name, before.reason), stopTurn: false };

    const auth = await this.authorizeToolCall(call, tool, before.input, capabilities, signal);
    if (!auth.allow) return { part: this.fail(call.id, call.name, auth.reason), stopTurn: false };

    const executed = await this.executeToolCall(call, tool, before.input, signal);
    const finalized = await this.runAfterToolHooks(
      call,
      tool,
      before.input,
      capabilities,
      executed.output,
      executed.isError,
      signal,
    );

    this.emit({
      type: "tool_result",
      id: call.id,
      name: call.name,
      content: finalized.output.text,
      isError: finalized.isError,
    });
    const part: ContentPart = {
      type: "tool_result",
      callId: call.id,
      content: finalized.output.text,
      ...(finalized.isError ? { isError: true } : {}),
      ...(finalized.output.parts && finalized.output.parts.length > 0 ? { parts: finalized.output.parts } : {}),
    };
    return { part, stopTurn: finalized.stopTurn, notice: finalized.notice };
  }

  private async runBeforeToolHooks(
    call: ToolCallPart,
    tool: AnyTool,
    initialInput: unknown,
    capabilities: readonly ToolCapability[],
    signal: AbortSignal,
  ): Promise<{ ok: true; input: unknown } | { ok: false; reason: string }> {
    let effectiveInput: unknown = initialInput;
    for (const hook of this.hooks) {
      if (!hook.beforeToolCall) continue;
      let res: Awaited<ReturnType<NonNullable<SessionHooks["beforeToolCall"]>>>;
      try {
        res = await hook.beforeToolCall({
          callId: call.id,
          name: call.name,
          input: effectiveInput,
          risk: tool.risk,
          capabilities,
          cwd: this.cwd || undefined,
          signal,
        });
      } catch (err) {
        return { ok: false, reason: `Blocked by beforeToolCall hook: ${errorMessage(err)}` };
      }
      if (!res) continue;
      if (res.block) {
        return { ok: false, reason: res.reason || "Blocked by beforeToolCall hook." };
      }
      if (res.input !== undefined) {
        const parsed = tool.input.safeParse(res.input);
        if (!parsed.success) {
          return { ok: false, reason: `Invalid hook input: ${z.prettifyError(parsed.error)}` };
        }
        effectiveInput = parsed.data;
      }
    }
    return { ok: true, input: effectiveInput };
  }

  private async authorizeToolCall(
    call: ToolCallPart,
    tool: AnyTool,
    effectiveInput: unknown,
    capabilities: readonly ToolCapability[],
    signal: AbortSignal,
  ): Promise<{ allow: true } | { allow: false; reason: string }> {
    // Kernel policy gate cannot be bypassed by hooks and fails closed on errors.
    let decision: PolicyDecision;
    try {
      decision = await this.policy.evaluate({
        tool: call.name,
        input: effectiveInput,
        risk: tool.risk,
        capabilities,
        cwd: this.cwd || undefined,
      });
    } catch (err) {
      return { allow: false, reason: `Approval policy error: ${errorMessage(err)}` };
    }

    if (decision.action === "deny") {
      return { allow: false, reason: decision.reason || "Denied by approval policy." };
    }

    if (decision.action === "ask") {
      const scopeKey = decision.scopeKey ?? `tool:${call.name}`;
      if (!this.rememberedApprovals.has(scopeKey)) {
        const response = await this.waitForApproval(
          call.id,
          call.name,
          effectiveInput,
          tool.risk,
          capabilities,
          decision,
          signal,
        );
        const allow = typeof response === "boolean" ? response : response.allow;
        if (!allow) {
          const reason =
            typeof response === "object" && response.reason ? response.reason : "The user denied this tool call.";
          return { allow: false, reason };
        }
        if (typeof response === "object" && response.remember === "session") {
          this.rememberedApprovals.add(scopeKey);
        }
      }
    }
    return { allow: true };
  }

  private async executeToolCall(
    call: ToolCallPart,
    tool: AnyTool,
    effectiveInput: unknown,
    signal: AbortSignal,
  ): Promise<{ output: ToolOutput; isError: boolean }> {
    const liveState: LiveToolState = { id: call.id, name: call.name, text: "" };
    this.liveTools.set(call.id, liveState);
    let toolDone = false;
    const accessedSecrets = new Set<string>();
    const baseRes = this.artifacts ? { artifacts: this.artifacts, ...this.baseResources } : this.baseResources;
    try {
      const scopedSecrets =
        this.secrets && tool.secretScope
          ? trackScopedSecrets(this.secrets.forScope(tool.secretScope), accessedSecrets)
          : undefined;
      const raw = await tool.run(effectiveInput, {
        cwd: this.cwd || undefined,
        signal,
        resources: this.toolRegistry.resources(baseRes),
        tasks: this.taskHost(),
        ...(scopedSecrets ? { secrets: scopedSecrets } : {}),
        onUpdate: (update) => {
          if (toolDone || signal.aborted) return;
          const safeText = update.text !== undefined ? redactSecrets(update.text, accessedSecrets) : undefined;
          const safeStatus = update.status !== undefined ? redactSecrets(update.status, accessedSecrets) : undefined;
          if (safeText !== undefined) liveState.text = clipLiveTail(liveState.text + safeText);
          if (safeStatus !== undefined) liveState.status = safeStatus;
          if (update.progress !== undefined) liveState.progress = update.progress;
          this.emit({
            type: "tool_update",
            id: call.id,
            name: call.name,
            ...(safeText !== undefined ? { text: safeText } : {}),
            ...(safeStatus !== undefined ? { status: safeStatus } : {}),
            ...(update.progress !== undefined ? { progress: update.progress } : {}),
          });
        },
      });
      const normalized = redactToolOutput(normalizeToolOutput(raw), accessedSecrets);
      const output =
        this.artifacts && normalized.text.length > this.artifactThreshold
          ? await this.offloadArtifact(call.name, normalized)
          : clipOutput(normalized);
      return { output, isError: false };
    } catch (err) {
      return { output: clipOutput({ text: redactSecrets(errorMessage(err), accessedSecrets) }), isError: true };
    } finally {
      accessedSecrets.clear();
      toolDone = true;
      this.liveTools.delete(call.id);
    }
  }

  private async runAfterToolHooks(
    call: ToolCallPart,
    tool: AnyTool,
    effectiveInput: unknown,
    capabilities: readonly ToolCapability[],
    initialOutput: ToolOutput,
    initialIsError: boolean,
    signal: AbortSignal,
  ): Promise<{ output: ToolOutput; isError: boolean; stopTurn: boolean; notice?: string }> {
    let output = initialOutput;
    let isError = initialIsError;
    let stopTurn = false;
    let notice: string | undefined;
    for (const hook of this.hooks) {
      if (!hook.afterToolCall) continue;
      try {
        const res = await hook.afterToolCall({
          callId: call.id,
          name: call.name,
          input: effectiveInput,
          risk: tool.risk,
          capabilities,
          output,
          isError,
          cwd: this.cwd || undefined,
          signal,
        });
        if (!res) continue;
        if (res.output !== undefined) output = clipOutput(res.output);
        if (res.isError !== undefined) isError = res.isError;
        if (res.stopTurn) stopTurn = true;
        if (res.notice !== undefined) notice = res.notice;
      } catch (err) {
        output = { text: `afterToolCall hook failed: ${errorMessage(err)}` };
        isError = true;
        break;
      }
    }
    return { output, isError, stopTurn, notice };
  }

  private waitForApproval(
    id: string,
    name: string,
    input: unknown,
    risk: Risk,
    capabilities: readonly ToolCapability[],
    decision: Extract<PolicyDecision, { action: "ask" }>,
    signal: AbortSignal,
  ): Promise<ApprovalResponse> {
    return new Promise<ApprovalResponse>((resolve) => {
      const done = (response: ApprovalResponse) => {
        signal.removeEventListener("abort", onAbort);
        this.pending.delete(id);
        this.pendingEvents.delete(id);
        const allow = typeof response === "boolean" ? response : response.allow;
        this.emit({ type: "approval_resolved", id, allow });
        resolve(response);
      };
      const onAbort = () => done(false);
      signal.addEventListener("abort", onAbort, { once: true });
      this.pending.set(id, done);
      const ev: Extract<KernelEvent, { type: "approval_request" }> = {
        type: "approval_request",
        id,
        name,
        input,
        risk,
        capabilities: [...capabilities],
        ...(decision.reason !== undefined ? { reason: decision.reason } : {}),
        ...(decision.scopeKey !== undefined ? { scopeKey: decision.scopeKey } : {}),
      };
      this.pendingEvents.set(id, ev);
      this.emit(ev);
    });
  }

  private taskHost(): TaskHost {
    return {
      prepareProviders: () => this.registry.prepare(),
      spawnSubagent: (req) => this.spawnSubagent(req),
      tasks: () => this.tasks(),
      getTask: (id) => this.getTask(id),
      cancelTask: (id) => this.cancelTask(id),
    };
  }

  /** The only place messages enter `history` during a turn, so `onMessage` & `onHistoryEvent` hear them. */
  private commit(message: Message): void {
    const id = message.id ?? newHistoryId();
    const committed: Message = message.id ? message : { ...message, id };
    const at = committed.meta?.at ?? Date.now();
    const node: HistoryNode = {
      id,
      parentId: this.headId,
      at,
      message: committed,
      ...(committed.kind === "compaction" ? { resetBranch: true } : {}),
    };
    this.nodes.set(id, node);
    this.headId = id;
    this.history.push(committed);
    for (const listener of this.messageListeners) {
      try {
        listener(committed);
      } catch {
        // A broken listener (a store that can't write) must not stop the conversation.
      }
    }
    this.notifyHistory({ type: "message", node });
  }

  private notifyHistory(event: HistoryEvent): void {
    for (const listener of this.historyListeners) {
      try {
        listener(event);
      } catch {
        // A broken listener must not stop the conversation.
      }
    }
  }

  /** Numbers the event and keeps it in the log (unless it is a transient delta); does not notify anyone. */
  private append(e: KernelEvent): LoggedEvent {
    const logged = { ...e, seq: ++this.seq } as LoggedEvent;
    if (!TRANSIENT.has(e.type)) {
      this.log.push(logged);
      if (this.log.length > MAX_LOG) this.log.shift();
    }
    return logged;
  }

  private emit(e: KernelEvent): void {
    this.bus.emit("event", this.append(e));
  }
}
