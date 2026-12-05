import path from "node:path";
import type { BackgroundTaskState, QueuedInput } from "@albiagent/core";
import type { SecretsStatus } from "@albiagent/vault";
import { COMMANDS } from "./commands.js";
import { renderMarkdown, StreamingMarkdown } from "./markdown.js";
import type { ApprovalRequest, ChatItem, ToolCall, TuiChatState } from "./state.js";
import type { Style } from "./terminal.js";
import {
  sanitizeInlineText,
  sanitizeTerminalText,
  truncateWidth,
  visibleWidth,
  wrapStyledLine,
  wrapStyledText,
} from "./text.js";

export function formatTokens(n: number): string {
  if (n < 1000) return String(n);
  if (n < 1_000_000) return `${(n / 1000).toFixed(n < 10_000 ? 1 : 0)}k`;
  return `${(n / 1_000_000).toFixed(1)}M`;
}

export function activeModelContextWindow(
  status: SecretsStatus | null | undefined,
  providerId: string,
  modelId: string,
): number | undefined {
  if (!status || !providerId || !modelId) return undefined;
  return status.providers[providerId]?.models.find((m) => m.id === modelId)?.contextWindow;
}

export function formatContextUsage(contextTokens: number, contextWindow: number | undefined): string {
  if (!contextWindow || contextWindow <= 0) return formatTokens(contextTokens);
  const pct = Math.min(999, Math.round((contextTokens / contextWindow) * 100));
  return `${formatTokens(contextTokens)}/${formatTokens(contextWindow)} (${pct}%)`;
}

export function toolSummary(input: unknown): string {
  if (typeof input === "object" && input !== null) {
    const o = input as Record<string, unknown>;
    if (typeof o.command === "string") {
      const firstLine = sanitizeTerminalText(o.command).split("\n")[0] ?? "";
      return sanitizeInlineText(firstLine).slice(0, 120);
    }
    if (typeof o.path === "string") {
      return sanitizeInlineText(o.path);
    }
  }
  let json: string | undefined;
  try {
    json = JSON.stringify(input);
  } catch {
    json = String(input);
  }
  return sanitizeInlineText(json ?? String(input)).slice(0, 120);
}

/** What a request would run or write, in full. The approval box previews the head of each section. */
export interface ApprovalBody {
  label: string;
  sections: { lines: string[]; noun: "lines" | "removed" | "added" }[];
  /** True for diffs: every line starts with its `- ` or `+ ` marker. */
  preformatted?: boolean;
}

export function approvalBody(name: string, input: unknown): ApprovalBody {
  const o = typeof input === "object" && input !== null ? (input as Record<string, unknown>) : {};
  if (name === "run_command" && typeof o.command === "string") {
    return { label: "Command", sections: [{ lines: splitCleanLines(o.command), noun: "lines" }] };
  }
  if (name === "write_file" && typeof o.path === "string" && typeof o.contents === "string") {
    return { label: sanitizeInlineText(o.path), sections: [{ lines: splitCleanLines(o.contents), noun: "lines" }] };
  }
  if (name === "edit_file" && typeof o.path === "string") {
    const side = (raw: unknown, marker: "- " | "+ ") =>
      sanitizeTerminalText(typeof raw === "string" ? raw : "")
        .split("\n")
        .map((line) => `${marker}${line}`);
    return {
      label: sanitizeInlineText(o.path),
      sections: [
        { lines: side(o.old_string, "- "), noun: "removed" },
        { lines: side(o.new_string, "+ "), noun: "added" },
      ],
      preformatted: true,
    };
  }
  let json: string | undefined;
  try {
    json = JSON.stringify(input, null, 2);
  } catch {
    json = String(input);
  }
  return { label: "Input", sections: [{ lines: splitCleanLines(json ?? String(input)), noun: "lines" }] };
}

function splitCleanLines(raw: string): string[] {
  const all = sanitizeTerminalText(raw).split("\n");
  while (all.length > 0 && all[all.length - 1] === "") all.pop();
  return all;
}

function tailLines(raw: string, maxLines: number): { lines: string[]; hidden: number } {
  const all = splitCleanLines(raw);
  if (all.length <= maxLines) return { lines: all, hidden: 0 };
  return { lines: all.slice(-maxLines), hidden: all.length - maxLines };
}

function formatToolCall(call: ToolCall, width: number, style: Style, verboseResult: boolean): string[] {
  const out: string[] = [];
  const summary = toolSummary(call.input);
  const name = sanitizeInlineText(call.name);
  if (!call.result) {
    const statusParts: string[] = [];
    if (call.live?.status) statusParts.push(sanitizeInlineText(call.live.status));
    if (call.live?.progress !== undefined) statusParts.push(`${Math.round(call.live.progress * 100)}%`);
    const extra = statusParts.length > 0 ? ` ${style.dim(`(${statusParts.join(" · ")})`)}` : "";
    out.push(truncateWidth(`${style.blue("⠋")} ${style.bold(name)} ${style.dim(summary)}${extra}`, width));
    if (call.live?.text) {
      const { lines, hidden } = tailLines(call.live.text, 6);
      if (hidden > 0) out.push(style.dim(`  … (${hidden} earlier lines)`));
      for (const l of lines) out.push(...wrapStyledLine(style.dim(`  │ ${l}`), width));
    }
    return out;
  }

  const icon = call.result.isError ? style.red("✗") : style.green("✓");
  out.push(truncateWidth(`${icon} ${style.bold(name)} ${style.dim(summary)}`, width));
  if (call.result.isError || verboseResult) {
    const maxLines = call.result.isError ? 6 : 8;
    const { lines, hidden } = tailLines(call.result.content, maxLines);
    if (lines.length > 0) {
      if (hidden > 0) out.push(style.dim(`  … (${hidden} earlier lines)`));
      for (const l of lines) {
        const styled = call.result.isError ? style.red(`  │ ${l}`) : style.dim(`  │ ${l}`);
        out.push(...wrapStyledLine(styled, width));
      }
    }
  }
  return out;
}

export function formatCommittedItem(item: ChatItem, width: number, style: Style): string[] {
  const maxW = Math.max(10, width);
  switch (item.kind) {
    case "user": {
      const clean = sanitizeTerminalText(item.text);
      const wrapped = wrapStyledText(clean, Math.max(4, maxW - 2));
      const out = [""];
      for (let i = 0; i < wrapped.length; i++) {
        const prefix = i === 0 ? style.bold(style.blue("› ")) : "  ";
        out.push(`${prefix}${wrapped[i] ?? ""}`);
      }
      return out;
    }
    case "assistant": {
      const out: string[] = [""];
      if (item.reasoning.trim()) {
        out.push(style.dim(`· thought (${item.reasoning.trim().length} chars)`));
      }
      if (item.text.trim()) {
        out.push(...renderMarkdown(item.text, maxW, style));
      }
      return out.length > 1 ? out : [];
    }
    case "tools": {
      const out: string[] = [];
      for (const call of item.calls) {
        out.push(...formatToolCall(call, maxW, style, !item.merge));
      }
      return out;
    }
    case "notice":
      return wrapStyledText(style.dim(`· ${sanitizeTerminalText(item.text)}`), maxW);
    case "error":
      return wrapStyledText(style.red(`✗ ${sanitizeTerminalText(item.text)}`), maxW);
  }
}

/** The finished lines of the answers still on screen: redoing them every frame stalls long answers. */
const streams = new WeakMap<ChatItem, StreamingMarkdown>();

function renderLiveText(item: ChatItem, text: string, width: number, style: Style): string[] {
  let stream = streams.get(item);
  if (stream?.width !== width || stream.style !== style) {
    stream = new StreamingMarkdown(width, style);
    streams.set(item, stream);
  }
  return stream.render(text);
}

export function formatLiveItems(items: readonly ChatItem[], width: number, style: Style): string[] {
  const maxW = Math.max(10, width);
  const out: string[] = [];
  for (const item of items) {
    if (item.kind === "assistant") {
      if (item.reasoning.trim()) {
        const { lines } = tailLines(item.reasoning, 4);
        out.push(style.dim("· thinking…"));
        for (const l of lines) out.push(...wrapStyledLine(style.dim(style.italic(`  ${l}`)), maxW));
      }
      if (item.text) {
        out.push(...renderLiveText(item, item.text, maxW, style));
      } else if (!item.reasoning.trim()) {
        out.push(style.blue("⠋ thinking…"));
      }
    } else if (item.kind === "tools") {
      for (const call of item.calls) {
        out.push(...formatToolCall(call, maxW, style, !item.merge));
      }
    } else {
      out.push(...formatCommittedItem(item, maxW, style));
    }
  }
  return out;
}

const PREVIEW_LINES = 8;
const PREVIEW_DIFF_LINES = 4;
/** No line needs more than this to fill the approval box; the rest only costs time on every frame. */
const PREVIEW_LINE_CHARS = 2000;

/** A request can carry a whole file, and the box is redrawn on every frame. */
const bodies = new WeakMap<ApprovalRequest, ApprovalBody>();

function bodyOf(req: ApprovalRequest): ApprovalBody {
  let body = bodies.get(req);
  if (!body) {
    body = approvalBody(req.name, req.input);
    bodies.set(req, body);
  }
  return body;
}

function styleBodyLine(line: string, body: ApprovalBody, style: Style): string {
  const text = `  │ ${line}`;
  if (!body.preformatted) return text;
  return line.startsWith("- ") ? style.red(text) : style.green(text);
}

export interface ApprovalBanner {
  lines: string[];
  /** False when part of the request is missing from `lines`: print `formatApprovalRequest` above them. */
  complete: boolean;
}

/**
 * The box shown while a request waits for an answer. It never takes more than `maxRows` rows (as long
 * as the header, the hint and the answer keys fit in them), so the renderer cannot cut those off.
 */
export function formatApprovalBanner(
  req: ApprovalRequest,
  pendingCount: number,
  composerEmpty: boolean,
  width: number,
  style: Style,
  maxRows = Number.POSITIVE_INFINITY,
): ApprovalBanner {
  const maxW = Math.max(10, width);
  const more = pendingCount > 1 ? ` (+${pendingCount - 1} more)` : "";
  const header = `${style.bold(style.gold("⚠ Approval required"))} ${style.bold(sanitizeInlineText(req.name))} ${style.dim(`[${req.risk}]${more}`)}`;
  const top = [style.gold("─".repeat(Math.min(maxW, 60))), truncateWidth(header, maxW)];

  const actions = composerEmpty
    ? [
        `${style.green("[y / Enter]")} Allow once`,
        ...(req.scopeKey ? [`${style.gold("[a]")} Allow for session`] : []),
        `${style.red("[n / Esc]")} Deny`,
      ]
    : [`${style.green("[Ctrl+Y]")} Allow once`, `${style.red("[Ctrl+N]")} Deny`, style.dim("(clear input for y/a/n)")];
  const keys = wrapStyledLine(`  ${actions.join("  ")}`, maxW);

  const body = bodyOf(req);
  const label = style.dim(`  ${body.label}:`);
  let complete = visibleWidth(header) <= maxW && visibleWidth(label) <= maxW;
  const detail: string[] = [];
  if (req.reason) {
    detail.push(...wrapStyledText(style.dim(`  ${sanitizeTerminalText(req.reason)}`), maxW));
  }
  detail.push(truncateWidth(label, maxW));
  const limit = body.preformatted ? PREVIEW_DIFF_LINES : PREVIEW_LINES;
  for (const { lines, noun } of body.sections) {
    for (const line of lines.slice(0, limit)) {
      if (line.length > PREVIEW_LINE_CHARS) complete = false;
      detail.push(...wrapStyledLine(styleBodyLine(line.slice(0, PREVIEW_LINE_CHARS), body, style), maxW));
    }
    if (lines.length > limit) {
      complete = false;
      detail.push(style.dim(`  … (+${lines.length - limit} more ${noun})`));
    }
  }

  const fixed = top.length + keys.length;
  if (complete && fixed + detail.length <= maxRows) return { lines: [...top, ...detail, ...keys], complete };
  const hint = truncateWidth(style.gold("  ↑ Full request printed above"), maxW);
  const lines = [...top, ...detail.slice(0, Math.max(0, maxRows - fixed - 1)), hint, ...keys];
  // On a very small screen the decorative rule goes first.
  if (lines.length > maxRows) lines.shift();
  return { lines, complete: false };
}

/** The whole request, for the terminal's scrollback: nothing in it is shortened. */
export function formatApprovalRequest(req: ApprovalRequest, width: number, style: Style): string[] {
  const maxW = Math.max(10, width);
  const body = bodyOf(req);
  const out: string[] = [""];
  const push = (line: string) => {
    for (const piece of wrapStyledLine(line, maxW)) out.push(piece);
  };
  push(
    `${style.gold("⚠ Full request awaiting approval:")} ${style.bold(sanitizeInlineText(req.name))} ${style.dim(`[${req.risk}]`)}`,
  );
  if (req.reason) {
    for (const line of sanitizeTerminalText(req.reason).split("\n")) push(style.dim(`  ${line}`));
  }
  push(style.dim(`  ${body.label}:`));
  for (const section of body.sections) {
    for (const line of section.lines) push(styleBodyLine(line, body, style));
  }
  return out;
}

export function formatQueuesStrip(
  queues: { steer: readonly QueuedInput[]; followUp: readonly QueuedInput[] },
  width: number,
  style: Style,
): string[] {
  const out: string[] = [];
  for (const item of queues.steer) {
    out.push(truncateWidth(`${style.gold("↳ steer:")} ${sanitizeInlineText(item.text)}`, width));
  }
  for (const item of queues.followUp) {
    out.push(truncateWidth(`${style.blue("↳ follow-up:")} ${sanitizeInlineText(item.text)}`, width));
  }
  if (out.length > 0) {
    out[out.length - 1] = truncateWidth(`${out[out.length - 1]} ${style.dim("[Ctrl+X cancel]")}`, width);
  }
  return out;
}

export function formatTasksStrip(tasks: readonly BackgroundTaskState[], width: number, style: Style): string[] {
  const running = tasks.filter((t) => t.status === "running");
  if (running.length === 0) return [];
  const out: string[] = [];
  for (const t of running.slice(0, 3)) {
    const label = sanitizeInlineText(t.label || t.id);
    const prog = t.progress ? ` · ${sanitizeInlineText(t.progress.split("\n").pop() ?? "")}` : "";
    out.push(truncateWidth(`${style.blue("⚙")} ${label}${style.dim(prog)}`, width));
  }
  if (running.length > 3) out.push(style.dim(`  … +${running.length - 3} running tasks`));
  return out;
}

export interface CompletionDisplayItem {
  label: string;
  description?: string;
}

export function formatCompletionMenu(
  items: readonly CompletionDisplayItem[],
  selectedIndex: number,
  width: number,
  style: Style,
): string[] {
  if (items.length === 0) return [];
  const maxVisible = 6;
  const clamped = Math.max(0, Math.min(items.length - 1, selectedIndex));
  const start =
    items.length > maxVisible ? Math.max(0, Math.min(items.length - maxVisible, clamped - maxVisible + 1)) : 0;
  const end = Math.min(items.length, start + maxVisible);
  const out: string[] = [];
  for (let i = start; i < end; i++) {
    const item = items[i];
    if (!item) continue;
    const active = i === clamped;
    const prefix = active ? style.blue("❯ ") : "  ";
    const label = active ? style.bold(sanitizeInlineText(item.label)) : sanitizeInlineText(item.label);
    const desc = item.description ? `  ${style.dim(sanitizeInlineText(item.description))}` : "";
    out.push(truncateWidth(`${prefix}${label}${desc}`, width));
  }
  return out;
}

export function formatVaultAttention(status: SecretsStatus, currentProvider: string): string | null {
  const current = status.providers[currentProvider];
  const needsVault = current?.auth !== "none";
  const needed =
    Boolean(status.error || status.configError || current?.problem) ||
    (needsVault && (status.state !== "unlocked" || !current?.configured));
  if (!needed) return null;
  if (status.configError) return status.configError;
  if (current?.problem) return current.problem;
  if (status.error) return status.error;
  if (status.state === "locked") {
    return "Vault is locked. Run `albiagent --web` or unlock keys via CLI (`albiagent keys`).";
  }
  if (status.state === "uninitialized") {
    return `No ${currentProvider} API key configured. Run \`albiagent keys set ${currentProvider}\` or use \`--web\`.`;
  }
  return `No ${currentProvider} API key saved. Run \`albiagent keys set ${currentProvider}\` or use \`--web\`.`;
}

export interface StatusBarInfo {
  provider: string;
  model: string;
  cwd: string;
  status: "idle" | "running";
  contextTokens: number;
  contextWindow?: number;
  runningTasks: number;
  pendingApprovals: number;
  vaultWarning: boolean;
  hint?: string;
}

export function formatStatusBar(info: StatusBarInfo, width: number, style: Style): string[] {
  const maxW = Math.max(10, width);
  const folder = info.cwd ? path.basename(info.cwd) || info.cwd : "no-cwd";
  const stateLabel = info.status === "running" ? style.blue("● running") : style.green("○ idle");
  const ctxLabel = info.contextTokens > 0 ? `ctx ${formatContextUsage(info.contextTokens, info.contextWindow)}` : "";
  const badges: string[] = [
    `${style.bold(sanitizeInlineText(info.provider))} · ${sanitizeInlineText(info.model)}`,
    sanitizeInlineText(folder),
    stateLabel,
  ];
  if (ctxLabel) badges.push(ctxLabel);
  if (info.runningTasks > 0) badges.push(style.blue(`${info.runningTasks} task${info.runningTasks > 1 ? "s" : ""}`));
  if (info.pendingApprovals > 0) badges.push(style.gold(`${info.pendingApprovals} approval`));
  if (info.vaultWarning) badges.push(style.gold("key needed"));

  const divider = style.dim("─".repeat(maxW));
  const top = truncateWidth(badges.join(style.dim(" | ")), maxW);
  const defaultHint =
    info.status === "running"
      ? "Esc abort · Enter steer · Alt+Enter follow-up · Ctrl+C stop"
      : "Enter send · Shift/Alt+Enter or Ctrl+J newline · / commands · @ files · Ctrl+C×2 exit";
  const bottom = truncateWidth(style.dim(info.hint ? sanitizeInlineText(info.hint) : defaultHint), maxW);
  return [divider, top, bottom];
}

export function formatContextSummary(state: TuiChatState, secretsStatus: SecretsStatus | null): string {
  const cw = activeModelContextWindow(secretsStatus, state.provider, state.model);
  const lines = [
    `Provider: ${state.provider} · ${state.model}`,
    `Workspace: ${state.cwd || "(none)"}`,
    `Context: ${formatContextUsage(state.context, cw)} (total in ${formatTokens(state.usage.input)}, out ${formatTokens(state.usage.output)}, cached ${formatTokens(state.usage.cacheRead)})`,
    `Instructions: ${
      state.instructions.length > 0
        ? state.instructions.map((f) => `${f.path} (${f.bytes}B${f.truncated ? ", truncated" : ""})`).join(", ")
        : "none"
    }`,
    `Skills: ${state.skills.length > 0 ? state.skills.map((s) => s.name).join(", ") : "none"}`,
  ];
  return lines.join("\n");
}

export function formatHelpText(): string {
  const rows = COMMANDS.map((c) => `  ${(c.usage ?? `/${c.name}`).padEnd(28)} ${c.summary}`);
  return [
    "Slash commands (run locally, never sent to the model):",
    ...rows,
    "",
    "Shortcuts:",
    "  Enter                  Send (idle) / Steer (running)",
    "  Shift+Enter / Ctrl+J   Insert newline",
    "  Alt+Enter              Newline (idle) / Follow-up (running)",
    "  Tab                    Accept @file or /command completion",
    "  Esc                    Abort running turn / Deny approval (when input empty)",
    "  Ctrl+Y / Ctrl+N        Approve once / Deny pending tool call",
    "  Ctrl+X                 Cancel newest queued steer or follow-up",
    "  Ctrl+C                 Abort (running) / Clear input / Press twice to exit",
  ].join("\n");
}
