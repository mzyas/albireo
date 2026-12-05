import type { Style } from "./terminal.js";
import { sanitizeTerminalText, wrapStyledLine } from "./text.js";

const WORD_OR_PATH_RE = /[\p{L}\p{N}_/\\]/u;

function isWordOrPathChar(ch: string | undefined): boolean {
  return ch !== undefined && WORD_OR_PATH_RE.test(ch);
}

function styleInline(text: string, style: Style): string {
  // Process inline `code`, **bold**, and *italic* without corrupting path globs or math.
  let out = "";
  let i = 0;
  while (i < text.length) {
    if (text[i] === "`") {
      const end = text.indexOf("`", i + 1);
      if (end > i + 1) {
        out += style.cyan(text.slice(i + 1, end));
        i = end + 1;
        continue;
      }
    }
    if (text.startsWith("**", i)) {
      const end = text.indexOf("**", i + 2);
      if (end > i + 2) {
        out += style.bold(text.slice(i + 2, end));
        i = end + 2;
        continue;
      }
    }
    if (text[i] === "*" && text[i + 1] !== "*" && text[i + 1] !== " " && !isWordOrPathChar(text[i - 1])) {
      const end = text.indexOf("*", i + 1);
      if (end > i + 1 && text[end - 1] !== " " && text[end + 1] !== "*" && !isWordOrPathChar(text[end + 1])) {
        out += style.italic(text.slice(i + 1, end));
        i = end + 1;
        continue;
      }
    }
    out += text[i];
    i++;
  }
  return out;
}

/** Renders one line of sanitized text into `out`; returns the length of the code fence open after it. */
function renderLine(line: string, open: number, maxW: number, style: Style, out: string[]): number {
  let fenceLen = open;
  const trimmed = line.trim();
  if (fenceLen === 0) {
    const open = /^(`{3,})(.*)$/.exec(trimmed);
    if (open) {
      fenceLen = open[1]?.length ?? 3;
      const lang = (open[2] ?? "").trim();
      const label = lang ? `┌─ ${lang}` : "┌─ code";
      out.push(...wrapStyledLine(style.dim(label), maxW));
      return fenceLen;
    }
  } else {
    if (/^`+$/.test(trimmed) && trimmed.length >= fenceLen) {
      out.push(...wrapStyledLine(style.dim("└─"), maxW));
      fenceLen = 0;
    } else {
      out.push(...wrapStyledLine(`${style.dim("│ ")}${line}`, maxW));
    }
    return fenceLen;
  }

  if (trimmed === "") {
    out.push("");
    return fenceLen;
  }

  if (/^([-*_])\1{2,}$/.test(trimmed)) {
    out.push(style.dim("─".repeat(Math.min(40, maxW))));
    return fenceLen;
  }

  const heading = /^(#{1,6})\s+(.+)$/.exec(trimmed);
  if (heading) {
    const content = heading[2] ?? "";
    out.push(...wrapStyledLine(style.bold(styleInline(content, style)), maxW));
    return fenceLen;
  }

  const quote = /^>\s?(.*)$/.exec(line);
  if (quote) {
    out.push(...wrapStyledLine(`${style.dim("│ ")}${style.italic(styleInline(quote[1] ?? "", style))}`, maxW));
    return fenceLen;
  }

  const ul = /^(\s*)[-*]\s+(.+)$/.exec(line);
  if (ul) {
    const indent = ul[1] ?? "";
    const body = styleInline(ul[2] ?? "", style);
    out.push(...wrapStyledLine(`${indent}${style.blue("•")} ${body}`, maxW));
    return fenceLen;
  }

  const ol = /^(\s*)(\d+\.)\s+(.+)$/.exec(line);
  if (ol) {
    const indent = ol[1] ?? "";
    const marker = style.blue(ol[2] ?? "1.");
    const body = styleInline(ol[3] ?? "", style);
    out.push(...wrapStyledLine(`${indent}${marker} ${body}`, maxW));
    return fenceLen;
  }

  out.push(...wrapStyledLine(styleInline(line, style), maxW));
  return fenceLen;
}

/**
 * Lightweight zero-dependency block Markdown formatter for terminal rendering.
 * Sanitizes all input before styling and wraps every physical line to `width`.
 */
export function renderMarkdown(raw: string, width: number, style: Style): string[] {
  const clean = sanitizeTerminalText(raw);
  if (!clean) return [];
  const maxW = Math.max(4, width);
  const out: string[] = [];
  let fenceLen = 0;
  for (const line of clean.split("\n")) fenceLen = renderLine(line, fenceLen, maxW, style, out);
  return out;
}

/**
 * `renderMarkdown` for a text that is still growing, doing only the new part. Markdown here is
 * rendered line by line and all a line passes on is the open code fence, so a finished line never
 * needs rendering again. The unfinished last line is rendered on every call.
 */
export class StreamingMarkdown {
  private finished = ""; // the source of the rendered `lines`
  private lines: string[] = [];
  private fenceLen = 0;

  constructor(
    readonly width: number,
    readonly style: Style,
  ) {}

  render(raw: string): string[] {
    // An escape sequence can run over several lines, so such a text can only be cleaned as a whole.
    if (raw.includes("\x1b")) return renderMarkdown(raw, this.width, this.style);
    if (!raw.startsWith(this.finished)) {
      this.finished = "";
      this.lines = [];
      this.fenceLen = 0;
    }
    const maxW = Math.max(4, this.width);
    const end = raw.lastIndexOf("\n") + 1;
    if (end > this.finished.length) {
      const added = sanitizeTerminalText(raw.slice(this.finished.length, end)).split("\n");
      added.pop(); // nothing follows the final newline of this part
      for (const line of added) this.fenceLen = renderLine(line, this.fenceLen, maxW, this.style, this.lines);
      this.finished = raw.slice(0, end);
    }
    const rest = sanitizeTerminalText(raw.slice(end));
    if (end === 0 && !rest) return [];
    const unfinished: string[] = [];
    let fenceLen = this.fenceLen;
    for (const line of rest.split("\n")) fenceLen = renderLine(line, fenceLen, maxW, this.style, unfinished);
    return this.lines.concat(unfinished);
  }
}
