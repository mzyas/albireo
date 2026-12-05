import { type ManagedSession, type SessionManager, Workspace } from "@albiagent/server";
import type { SecretManager } from "@albiagent/vault";
import { matchCommands, parseCommand, resolveModelArgs } from "./commands.js";
import { activeTrigger, applyCompletion, Composer, formatMention, type Trigger } from "./composer.js";
import {
  activeModelContextWindow,
  type CompletionDisplayItem,
  formatApprovalBanner,
  formatApprovalRequest,
  formatCommittedItem,
  formatCompletionMenu,
  formatContextSummary,
  formatHelpText,
  formatLiveItems,
  formatQueuesStrip,
  formatStatusBar,
  formatTasksStrip,
  formatVaultAttention,
} from "./format.js";
import { type KeyEvent, KeyParser } from "./keys.js";
import { liveRegionRows, RenderScheduler, ScreenRenderer } from "./renderer.js";
import {
  type ApprovalRequest,
  addLocalMessage,
  applyEvent,
  createChatState,
  drainCommittedItems,
  type TuiChatState,
} from "./state.js";
import { createStyle, NodeTerminalIO, type Style, type TerminalIO, TerminalSession } from "./terminal.js";
import { sanitizeInlineText, visibleWidth } from "./text.js";

export interface TuiController {
  pushNotice(text: string): void;
  close(): void;
}

export interface TuiOptions {
  manager: SessionManager;
  secrets: SecretManager;
  initialSessionId: string;
  initialNotices?: readonly string[];
  terminal?: TerminalIO;
  onReady?: (controller: TuiController) => void;
}

interface ActiveCompletion {
  kind: "mention" | "command";
  trigger: Trigger;
  items: Array<CompletionDisplayItem & { replacement: string }>;
  selectedIndex: number;
  touched: boolean;
}

const PROMPT_FIRST = "› ";
const PROMPT_CONT = "  ";
const PROMPT_WIDTH = visibleWidth(PROMPT_FIRST);
const MAX_COMPOSER_LINES = 6;
const CTRL_C_EXIT_WINDOW_MS = 2000;

export class TuiApp {
  private readonly terminal: TerminalIO;
  private readonly termSession: TerminalSession;
  private readonly style: Style;
  private readonly renderer: ScreenRenderer;
  private readonly scheduler: RenderScheduler;
  private readonly keyParser: KeyParser;
  private readonly composer = new Composer();
  private readonly workspaces = new Map<string, Workspace>();

  private state: TuiChatState = createChatState();
  private active!: ManagedSession;
  private unsubSession?: () => void;
  private unsubs: Array<() => void> = [];
  private pendingScrollback: string[] = [];
  /** Requests already copied to scrollback because their box cannot show all of them. */
  private printedRequests = new WeakSet<ApprovalRequest>();
  private completion: ActiveCompletion | null = null;
  private mentionSeq = 0;
  private exitArmedUntil = 0;
  private hintTimer?: ReturnType<typeof setTimeout>;
  private hintMessage?: string;
  private closed = false;
  private resolveRun?: () => void;

  constructor(private readonly opts: TuiOptions) {
    this.terminal = opts.terminal ?? new NodeTerminalIO();
    this.termSession = new TerminalSession(this.terminal);
    this.style = createStyle(this.terminal.colorEnabled);
    this.renderer = new ScreenRenderer(this.terminal);
    this.scheduler = new RenderScheduler(() => this.flushRender());
    this.keyParser = new KeyParser((ev) => this.handleInput(ev));
  }

  async run(): Promise<void> {
    const initial = this.opts.manager.get(this.opts.initialSessionId) ?? this.opts.manager.primary;
    if (!initial) throw new Error("No initial session is available for TUI.");

    this.termSession.enter();
    try {
      this.unsubs.push(
        this.terminal.onData((chunk) => this.keyParser.feed(chunk)),
        this.terminal.onResize(() => this.scheduler.flushNow()),
        this.opts.secrets.onChange(() => this.scheduler.schedule()),
        this.opts.manager.onRemoved((removed) => this.handleSessionRemoved(removed.id)),
      );

      this.attachSession(initial, false);
      for (const note of this.opts.initialNotices ?? []) {
        addLocalMessage(this.state, "notice", note);
      }
      const vaultAlert = formatVaultAttention(this.opts.secrets.status(), this.state.provider);
      if (vaultAlert) {
        addLocalMessage(this.state, "notice", vaultAlert);
      }

      this.scheduler.flushNow();

      const done = new Promise<void>((resolve) => {
        this.resolveRun = resolve;
      });

      this.opts.onReady?.({
        pushNotice: (text) => this.pushNotice(text),
        close: () => this.close(),
      });

      await done;
    } finally {
      this.cleanup();
    }
  }

  pushNotice(text: string): void {
    if (this.closed) return;
    addLocalMessage(this.state, "notice", text);
    this.scheduler.flushNow();
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    this.resolveRun?.();
  }

  private cleanup(): void {
    if (this.hintTimer) {
      clearTimeout(this.hintTimer);
      this.hintTimer = undefined;
    }
    this.scheduler.dispose();
    this.keyParser.dispose();
    this.unsubSession?.();
    this.unsubSession = undefined;
    for (const off of this.unsubs) off();
    this.unsubs = [];
    this.renderer.finalize();
    this.termSession.exit();
  }

  private attachSession(managed: ManagedSession, savePreviousDraft: boolean): void {
    if (savePreviousDraft && this.active) {
      this.composer.saveDraft(this.active.id);
    }
    this.unsubSession?.();
    this.active = managed;
    this.composer.loadDraft(managed.id);
    this.completion = null;
    this.mentionSeq++;

    this.state = createChatState();
    this.printedRequests = new WeakSet();
    const snap = managed.session.snapshot();
    applyEvent(this.state, { type: "snapshot", ...snap });

    const width = Math.max(10, this.terminal.columns);
    this.pendingScrollback.push(
      this.style.bold(
        sanitizeInlineText(`Albiagent · ${snap.provider} · ${snap.model}  (${snap.cwd || "no workspace"})`),
      ),
    );
    if (width > 20) {
      this.pendingScrollback.push(this.style.dim("─".repeat(Math.min(width, 48))));
    }

    this.unsubSession = managed.session.on((ev) => {
      applyEvent(this.state, ev);
      if (
        ev.type === "text_delta" ||
        ev.type === "reasoning_delta" ||
        ev.type === "tool_update" ||
        ev.type === "task_update" ||
        ev.type === "queue_changed"
      ) {
        this.scheduler.schedule();
      } else {
        this.scheduler.flushNow();
      }
    });
  }

  private handleSessionRemoved(id: string): void {
    if (this.closed || this.active.id !== id) return;
    const next = this.opts.manager.sessions()[0];
    if (!next) {
      this.close();
      return;
    }
    this.attachSession(next, false);
    this.scheduler.flushNow();
  }

  private workspaceFor(cwd: string): Workspace | null {
    if (!cwd) return null;
    let ws = this.workspaces.get(cwd);
    if (!ws) {
      ws = new Workspace(cwd);
      this.workspaces.set(cwd, ws);
    }
    return ws;
  }

  private setHint(message: string): void {
    this.hintMessage = message;
    if (this.hintTimer) clearTimeout(this.hintTimer);
    this.hintTimer = setTimeout(() => {
      this.hintTimer = undefined;
      this.hintMessage = undefined;
      this.scheduler.schedule();
    }, CTRL_C_EXIT_WINDOW_MS);
    this.hintTimer.unref();
  }

  private handleInput(ev: KeyEvent): void {
    if (this.closed) return;

    if (ev.type === "paste") {
      this.exitArmedUntil = 0;
      this.composer.insert(ev.text);
      this.refreshCompletion();
      this.scheduler.flushNow();
      return;
    }

    // 1. Ctrl+Y / Ctrl+N always answer pending approval regardless of composer focus.
    const pending = this.state.pending[0];
    if (pending && ev.ctrl && !ev.alt) {
      if (ev.name === "y") {
        this.active.session.approve(pending.id, true);
        this.scheduler.flushNow();
        return;
      }
      if (ev.name === "n") {
        this.active.session.approve(pending.id, false);
        this.scheduler.flushNow();
        return;
      }
    }

    // 2. Active completion menu navigation & acceptance.
    if (this.completion) {
      if (ev.name === "up" && !ev.ctrl && !ev.alt) {
        const len = this.completion.items.length;
        if (len > 0) {
          this.completion.selectedIndex = (this.completion.selectedIndex - 1 + len) % len;
          this.completion.touched = true;
          this.scheduler.flushNow();
        }
        return;
      }
      if (ev.name === "down" && !ev.ctrl && !ev.alt) {
        const len = this.completion.items.length;
        if (len > 0) {
          this.completion.selectedIndex = (this.completion.selectedIndex + 1) % len;
          this.completion.touched = true;
          this.scheduler.flushNow();
        }
        return;
      }
      if (ev.name === "tab" && !ev.ctrl && !ev.alt) {
        this.acceptCompletion();
        this.scheduler.flushNow();
        return;
      }
      if (ev.name === "escape" && !ev.ctrl && !ev.alt) {
        this.completion = null;
        this.scheduler.flushNow();
        return;
      }
      if (ev.name === "enter" && !ev.ctrl && !ev.alt && !ev.shift) {
        const shouldAccept =
          (this.completion.kind === "command" && parseCommand(this.composer.text) === null) ||
          (this.completion.kind === "mention" && this.completion.touched);
        if (shouldAccept) {
          this.acceptCompletion();
          this.scheduler.flushNow();
          return;
        }
      }
    }

    // 3. Pending approval quick keys when composer is empty.
    if (pending && this.composer.text === "" && !ev.ctrl && !ev.alt) {
      if ((ev.name === "enter" && !ev.shift) || (ev.name === "char" && ev.text?.toLowerCase() === "y")) {
        this.active.session.approve(pending.id, true);
        this.scheduler.flushNow();
        return;
      }
      if (ev.name === "char" && ev.text?.toLowerCase() === "a" && pending.scopeKey) {
        this.active.session.approve(pending.id, { allow: true, remember: "session" });
        this.scheduler.flushNow();
        return;
      }
      if (ev.name === "escape" || (ev.name === "char" && ev.text?.toLowerCase() === "n")) {
        this.active.session.approve(pending.id, false);
        this.scheduler.flushNow();
        return;
      }
    }

    // 4. Interrupts and exit shortcuts.
    if (ev.name === "escape" && !ev.ctrl && !ev.alt) {
      if (this.state.status === "running") {
        this.active.session.abort();
        this.scheduler.flushNow();
      }
      return;
    }

    if (ev.ctrl && !ev.alt && ev.name === "c") {
      if (this.state.status === "running") {
        this.active.session.abort();
        this.exitArmedUntil = 0;
        this.scheduler.flushNow();
        return;
      }
      if (this.composer.text !== "") {
        this.composer.clear();
        this.completion = null;
        this.mentionSeq++;
        this.exitArmedUntil = Date.now() + CTRL_C_EXIT_WINDOW_MS;
        this.setHint("Input cleared. Press Ctrl+C again to exit.");
        this.scheduler.flushNow();
        return;
      }
      const now = Date.now();
      if (now <= this.exitArmedUntil) {
        this.close();
        return;
      }
      this.exitArmedUntil = now + CTRL_C_EXIT_WINDOW_MS;
      this.setHint("Press Ctrl+C again to exit.");
      this.scheduler.flushNow();
      return;
    }

    this.exitArmedUntil = 0;

    if (ev.ctrl && !ev.alt && ev.name === "d") {
      if (this.composer.text === "") {
        this.close();
      } else {
        this.composer.deleteForward();
        this.refreshCompletion();
        this.scheduler.flushNow();
      }
      return;
    }

    if (ev.ctrl && !ev.alt && ev.name === "x") {
      const queued = this.state.queues.followUp.at(-1) ?? this.state.queues.steer.at(-1);
      if (queued) {
        this.active.session.cancelQueued(queued.id);
        this.scheduler.flushNow();
      }
      return;
    }

    // 5. Submit / newline / queue dispatch.
    if (ev.name === "enter" && !ev.ctrl) {
      if (ev.shift) {
        this.composer.newline();
        this.refreshCompletion();
        this.scheduler.flushNow();
        return;
      }
      if (ev.alt) {
        if (this.state.status === "running") {
          const text = this.composer.text.trim();
          if (text) {
            this.composer.pushHistory(this.composer.text);
            this.composer.clear();
            this.completion = null;
            this.active.session.followUp(text);
            this.scheduler.flushNow();
          }
        } else {
          this.composer.newline();
          this.refreshCompletion();
          this.scheduler.flushNow();
        }
        return;
      }
      this.submitComposer();
      return;
    }

    if (ev.ctrl && !ev.alt && ev.name === "j") {
      this.composer.newline();
      this.refreshCompletion();
      this.scheduler.flushNow();
      return;
    }

    // 6. Standard composer editing keys.
    this.handleComposerEditKey(ev);
    this.refreshCompletion();
    this.scheduler.flushNow();
  }

  private handleComposerEditKey(ev: KeyEvent): void {
    if (ev.type !== "key") return;
    const width = Math.max(10, this.terminal.columns);
    if (ev.ctrl && !ev.alt) {
      if (ev.name === "a") this.composer.moveHome();
      else if (ev.name === "e") this.composer.moveEnd();
      else if (ev.name === "w") this.composer.deleteWordBack();
      else if (ev.name === "u") this.composer.deleteToStart();
      else if (ev.name === "k") this.composer.deleteToEnd();
      return;
    }
    if (ev.alt && !ev.ctrl) {
      if (ev.name === "backspace") this.composer.deleteWordBack();
      return;
    }
    if (ev.name === "backspace") this.composer.backspace();
    else if (ev.name === "delete") this.composer.deleteForward();
    else if (ev.name === "left") this.composer.moveLeft();
    else if (ev.name === "right") this.composer.moveRight();
    else if (ev.name === "home") this.composer.moveHome();
    else if (ev.name === "end") this.composer.moveEnd();
    else if (ev.name === "up") this.composer.moveUp(width, PROMPT_WIDTH);
    else if (ev.name === "down") this.composer.moveDown(width, PROMPT_WIDTH);
    else if (ev.name === "char" && ev.text) this.composer.insert(ev.text);
  }

  private acceptCompletion(): void {
    if (!this.completion) return;
    const chosen = this.completion.items[this.completion.selectedIndex];
    if (!chosen) return;
    const next = applyCompletion(this.composer.text, this.completion.trigger, chosen.replacement);
    this.composer.setText(next.text, next.caret);
    this.completion = null;
    this.refreshCompletion();
  }

  private refreshCompletion(): void {
    const trigger = activeTrigger(this.composer.text, this.composer.caret);
    if (!trigger) {
      this.completion = null;
      return;
    }
    if (trigger.kind === "command") {
      const matches = matchCommands(trigger.query);
      if (matches.length === 0) {
        this.completion = null;
        return;
      }
      this.completion = {
        kind: "command",
        trigger,
        items: matches.map((c) => ({
          label: `/${c.name}`,
          description: c.summary,
          replacement: `/${c.name}`,
        })),
        selectedIndex: 0,
        touched: false,
      };
      return;
    }

    const ws = this.workspaceFor(this.active.session.cwd);
    if (!ws) {
      this.completion = null;
      return;
    }
    const seq = ++this.mentionSeq;
    void ws.files(trigger.query, 12).then(
      (res) => {
        if (this.closed || seq !== this.mentionSeq) return;
        const latest = activeTrigger(this.composer.text, this.composer.caret);
        if (latest?.kind !== "mention" || latest.query !== trigger.query) return;
        if (res.files.length === 0) {
          this.completion = null;
        } else {
          this.completion = {
            kind: "mention",
            trigger: latest,
            items: res.files.map((file) => ({
              label: file,
              replacement: formatMention(file),
            })),
            selectedIndex: 0,
            touched: false,
          };
        }
        this.scheduler.schedule();
      },
      () => {
        if (seq === this.mentionSeq) {
          this.completion = null;
          this.scheduler.schedule();
        }
      },
    );
  }

  private submitComposer(): void {
    const raw = this.composer.text;
    const trimmed = raw.trim();
    if (!trimmed) return;

    this.composer.pushHistory(raw);
    this.composer.clear();
    this.completion = null;
    this.mentionSeq++;

    const cmd = parseCommand(trimmed);
    if (cmd) {
      this.runSlashCommand(cmd.name, cmd.args, cmd.rawArgs);
      this.scheduler.flushNow();
      return;
    }

    if (this.state.status === "running") {
      this.active.session.steer(trimmed);
      this.scheduler.flushNow();
      return;
    }

    void this.active.session.send(trimmed).catch((err) => {
      this.pushNotice(err instanceof Error ? err.message : String(err));
    });
    this.scheduler.flushNow();
  }

  private runSlashCommand(name: string, args: string[], rawArgs: string): void {
    const session = this.active.session;
    switch (name) {
      case "exit":
        this.close();
        return;
      case "help":
        addLocalMessage(this.state, "notice", formatHelpText());
        return;
      case "context":
        addLocalMessage(this.state, "notice", formatContextSummary(this.state, this.opts.secrets.status()));
        return;
      case "retry":
        if (this.state.status === "running") {
          addLocalMessage(this.state, "notice", "A turn is currently running.");
          return;
        }
        if (!this.state.canRetry) {
          addLocalMessage(this.state, "notice", "Nothing to retry.");
          return;
        }
        void session.retry().catch((err) => {
          this.pushNotice(err instanceof Error ? err.message : String(err));
        });
        return;
      case "clear":
        if (this.state.status === "running") {
          addLocalMessage(this.state, "notice", "Wait for the running turn to finish before /clear.");
          return;
        }
        session.clear();
        return;
      case "compact":
        if (this.state.status === "running") {
          addLocalMessage(this.state, "notice", "Wait for the running turn to finish before /compact.");
          return;
        }
        void session
          .compact(rawArgs ? { instructions: rawArgs } : {})
          .then((res) => {
            if (!res.compacted) {
              this.pushNotice(res.summary || "Nothing to compact.");
            }
          })
          .catch((err) => {
            this.pushNotice(err instanceof Error ? err.message : String(err));
          });
        return;
      case "model": {
        const req = resolveModelArgs(args, this.state.providers, this.state.provider);
        if ("error" in req) {
          addLocalMessage(this.state, "error", req.error);
          return;
        }
        if (req.show) {
          const status = this.opts.secrets.status();
          const lines = [
            `Active: ${this.state.provider} · ${this.state.model}`,
            `Providers: ${this.state.providers.join(", ")}`,
          ];
          const models = status.providers[this.state.provider]?.models.map((m) => m.id) ?? [];
          if (models.length > 0) lines.push(`Suggested models (${this.state.provider}): ${models.join(", ")}`);
          lines.push("Usage: /model [provider] [model]");
          addLocalMessage(this.state, "notice", lines.join("\n"));
          return;
        }
        if (this.state.status === "running") {
          addLocalMessage(this.state, "notice", "Wait for the running turn to finish before switching models.");
          return;
        }
        try {
          session.switchProvider(req.provider, req.model);
          const vaultAlert = formatVaultAttention(this.opts.secrets.status(), session.providerId);
          if (vaultAlert) addLocalMessage(this.state, "notice", vaultAlert);
        } catch (err) {
          addLocalMessage(this.state, "error", err instanceof Error ? err.message : String(err));
        }
        return;
      }
      case "new":
        if (this.state.status === "running") {
          addLocalMessage(
            this.state,
            "notice",
            "Wait for the running turn to finish (or press Esc to abort) before /new.",
          );
          return;
        }
        if (!this.opts.manager.canCreate) {
          addLocalMessage(this.state, "notice", "Creating new sessions is disabled in single-session mode.");
          return;
        }
        void this.opts.manager
          .create({ cwd: session.cwd, provider: session.providerId })
          .then((created) => {
            if (this.closed) return;
            this.attachSession(created, true);
            this.scheduler.flushNow();
          })
          .catch((err) => {
            this.pushNotice(err instanceof Error ? err.message : String(err));
          });
        return;
    }
  }

  private flushRender(): void {
    if (this.closed) return;
    const width = Math.max(10, this.terminal.columns);
    const drained = drainCommittedItems(this.state);
    const commitLines: string[] = [...this.pendingScrollback];
    this.pendingScrollback = [];

    if (drained.resetBanner) {
      commitLines.push("", this.style.dim("─── conversation updated ───"));
    }
    for (const item of drained.items) {
      commitLines.push(...formatCommittedItem(item, width, this.style));
    }

    const liveItems = this.state.items.slice(this.state.committedCount);
    const liveLines: string[] = [];

    if (liveItems.length > 0) {
      liveLines.push(...formatLiveItems(liveItems, width, this.style));
    }

    const taskLines = formatTasksStrip(this.state.tasks, width, this.style);
    if (taskLines.length > 0) {
      liveLines.push(...taskLines);
    }

    const queueLines = formatQueuesStrip(this.state.queues, width, this.style);
    if (queueLines.length > 0) {
      liveLines.push(...queueLines);
    }

    // Everything below the approval box, laid out first: the box gets the rows that are left.
    const placeholder =
      this.state.status === "running"
        ? this.style.dim("Type to steer (Enter) or follow up (Alt+Enter)…")
        : this.style.dim("Ask Albiagent anything… (/help for commands)");
    const laid = this.composer.layout(
      width,
      this.style.bold(this.style.blue(PROMPT_FIRST)),
      this.style.dim(PROMPT_CONT),
      PROMPT_WIDTH,
      MAX_COMPOSER_LINES,
      placeholder,
    );
    const footer: string[] = [this.style.dim("─".repeat(width)), ...laid.lines];

    if (this.completion) {
      footer.push(...formatCompletionMenu(this.completion.items, this.completion.selectedIndex, width, this.style));
    }

    const secretsStatus = this.opts.secrets.status();
    const vaultWarning = formatVaultAttention(secretsStatus, this.state.provider) !== null;
    const contextWindow = activeModelContextWindow(secretsStatus, this.state.provider, this.state.model);
    footer.push(
      ...formatStatusBar(
        {
          provider: this.state.provider,
          model: this.state.model,
          cwd: this.state.cwd,
          status: this.state.status,
          contextTokens: this.state.context,
          contextWindow,
          runningTasks: this.state.tasks.filter((t) => t.status === "running").length,
          pendingApprovals: this.state.pending.length,
          vaultWarning,
          hint: this.hintMessage,
        },
        width,
        this.style,
      ),
    );

    const pending = this.state.pending[0];
    if (pending) {
      // Keep a row free for the renderer's "lines above" marker so it never lands on the box.
      const room = liveRegionRows(this.terminal.rows) - footer.length - (liveLines.length > 0 ? 1 : 0);
      const banner = formatApprovalBanner(
        pending,
        this.state.pending.length,
        this.composer.text === "",
        width,
        this.style,
        room,
      );
      if (!banner.complete && !this.printedRequests.has(pending)) {
        this.printedRequests.add(pending);
        for (const line of formatApprovalRequest(pending, width, this.style)) commitLines.push(line);
      }
      liveLines.push(...banner.lines);
    }

    const composerRowOffset = liveLines.length + 1;
    liveLines.push(...footer);

    this.renderer.render({
      ...(commitLines.length > 0 ? { commitLines } : {}),
      liveLines,
      cursor: {
        row: composerRowOffset + laid.cursor.row,
        col: laid.cursor.col,
      },
    });
  }
}

export async function runTui(opts: TuiOptions): Promise<void> {
  const app = new TuiApp(opts);
  await app.run();
}
