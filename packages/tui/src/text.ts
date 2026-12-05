import { RESET } from "./terminal.js";

const GRAPHEME_SEGMENTER = new Intl.Segmenter(undefined, { granularity: "grapheme" });

// biome-ignore lint/suspicious/noControlCharactersInRegex: stripping untrusted terminal escape sequences
const OSC_RE = /\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?/g;
// biome-ignore lint/suspicious/noControlCharactersInRegex: stripping untrusted DCS/APC/PM/SOS sequences
const DCS_RE = /\x1b[PX^_][\s\S]*?(?:\x1b\\|\x07|$)/g;
// biome-ignore lint/suspicious/noControlCharactersInRegex: stripping untrusted CSI escape sequences
const CSI_RE = /\x1b\[[0-?]*[ -/]*[@-~]?/g;
const C1_CSI_RE = /\x9b[0-?]*[ -/]*[@-~]?/g;
// biome-ignore lint/suspicious/noControlCharactersInRegex: stripping remaining ESC sequences
const ESC_RE = /\x1b(?:[ -/]*[@-~])?/g;
// biome-ignore lint/suspicious/noControlCharactersInRegex: stripping C0/C1 control chars while keeping LF
const CTRL_RE = /[\u0000-\u0009\u000b-\u001f\u007f-\u009f]/g;
// biome-ignore lint/suspicious/noControlCharactersInRegex: matching our own SGR style codes for width/wrapping
const SGR_RE = /\x1b\[([0-9;]*)m/g;

const EXTENDED_PICTOGRAPHIC_OR_RI_RE = /\p{Extended_Pictographic}|\u20e3|[\u{1F1E6}-\u{1F1FF}]/u;
const ZERO_WIDTH_CHAR_RE = /^[\p{Mn}\p{Me}\p{Cf}]$/u;

/**
 * Removes all untrusted terminal escape sequences and control characters before styling or printing.
 * Prevents OSC 52 clipboard injection, cursor hijacking, and screen clearing from model/tool output.
 */
export function sanitizeTerminalText(raw: string): string {
  return raw
    .replace(/\r\n?/g, "\n")
    .replace(/\t/g, "  ")
    .replace(OSC_RE, "")
    .replace(DCS_RE, "")
    .replace(CSI_RE, "")
    .replace(C1_CSI_RE, "")
    .replace(ESC_RE, "")
    .replace(CTRL_RE, "");
}

/** Sanitizes untrusted text for single-line slots by collapsing newlines into spaces. */
export function sanitizeInlineText(raw: string): string {
  return sanitizeTerminalText(raw).replace(/\n+/g, " ");
}

export function segmentGraphemes(text: string): string[] {
  if (!text) return [];
  const out: string[] = [];
  for (const seg of GRAPHEME_SEGMENTER.segment(text)) out.push(seg.segment);
  return out;
}

function isWideCodePoint(cp: number): boolean {
  return (
    (cp >= 0x1100 && cp <= 0x115f) ||
    cp === 0x2329 ||
    cp === 0x232a ||
    (cp >= 0x2e80 && cp <= 0x303e) ||
    (cp >= 0x3040 && cp <= 0x3247) ||
    (cp >= 0x3250 && cp <= 0x4dbf) ||
    (cp >= 0x4e00 && cp <= 0xa4c6) ||
    (cp >= 0xa960 && cp <= 0xa97f) ||
    (cp >= 0xac00 && cp <= 0xd7a3) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe10 && cp <= 0xfe19) ||
    (cp >= 0xfe30 && cp <= 0xfe6b) ||
    (cp >= 0xff01 && cp <= 0xff60) ||
    (cp >= 0xffe0 && cp <= 0xffe6) ||
    (cp >= 0x1b000 && cp <= 0x1b12f) ||
    (cp >= 0x1b170 && cp <= 0x1b2ff) ||
    (cp >= 0x1f200 && cp <= 0x1f2ff) ||
    (cp >= 0x20000 && cp <= 0x2fffd) ||
    (cp >= 0x30000 && cp <= 0x3fffd)
  );
}

function isZeroWidthChar(ch: string, cp: number): boolean {
  return (
    cp < 0x20 ||
    (cp >= 0x7f && cp <= 0x9f) ||
    cp === 0x200b ||
    cp === 0x200c ||
    cp === 0x200d ||
    (cp >= 0xfe00 && cp <= 0xfe0f) ||
    (cp >= 0x2060 && cp <= 0x206f) ||
    ZERO_WIDTH_CHAR_RE.test(ch)
  );
}

export function graphemeWidth(grapheme: string): number {
  if (!grapheme) return 0;
  if (grapheme.length === 1) {
    const code = grapheme.charCodeAt(0);
    if (code >= 0x20 && code <= 0x7e) return 1;
    if (code < 0x20 || (code >= 0x7f && code <= 0x9f)) return 0;
  }
  if (EXTENDED_PICTOGRAPHIC_OR_RI_RE.test(grapheme)) return 2;
  let hasBase = false;
  for (const ch of grapheme) {
    const cp = ch.codePointAt(0);
    if (cp === undefined || isZeroWidthChar(ch, cp)) continue;
    hasBase = true;
    if (isWideCodePoint(cp)) return 2;
  }
  return hasBase ? 1 : 0;
}

export function stripSgr(text: string): string {
  return text.replace(SGR_RE, "");
}

export function visibleWidth(text: string): number {
  let width = 0;
  for (const g of segmentGraphemes(stripSgr(text))) {
    width += graphemeWidth(g);
  }
  return width;
}

interface SgrState {
  boldDim?: string;
  italic?: string;
  inverse?: string;
  fg?: string;
  bg?: string;
}

function applySgrParams(state: SgrState, paramsText: string): void {
  const parts = paramsText === "" ? [0] : paramsText.split(";").map((p) => (p === "" ? 0 : Number(p)));
  for (let i = 0; i < parts.length; i++) {
    const code = parts[i] ?? 0;
    if (code === 0) {
      delete state.boldDim;
      delete state.italic;
      delete state.inverse;
      delete state.fg;
      delete state.bg;
    } else if (code === 1 || code === 2) {
      state.boldDim = String(code);
    } else if (code === 22) {
      delete state.boldDim;
    } else if (code === 3) {
      state.italic = "3";
    } else if (code === 23) {
      delete state.italic;
    } else if (code === 7) {
      state.inverse = "7";
    } else if (code === 27) {
      delete state.inverse;
    } else if ((code >= 30 && code <= 37) || (code >= 90 && code <= 97)) {
      state.fg = String(code);
    } else if (code === 39) {
      delete state.fg;
    } else if ((code >= 40 && code <= 47) || (code >= 100 && code <= 107)) {
      state.bg = String(code);
    } else if (code === 49) {
      delete state.bg;
    } else if (code === 38 || code === 48) {
      const mode = parts[i + 1];
      let sliceLen = 1;
      if (mode === 5) sliceLen = 3;
      else if (mode === 2) sliceLen = 5;
      const seq = parts.slice(i, i + sliceLen).join(";");
      if (code === 38) state.fg = seq;
      else state.bg = seq;
      i += sliceLen - 1;
    }
  }
}

function formatSgrState(state: SgrState): string {
  const codes = [state.boldDim, state.italic, state.inverse, state.fg, state.bg].filter(
    (x): x is string => x !== undefined,
  );
  return codes.length > 0 ? `\x1b[${codes.join(";")}m` : "";
}

function hasActiveSgr(state: SgrState): boolean {
  return Boolean(state.boldDim || state.italic || state.inverse || state.fg || state.bg);
}

/**
 * Truncates an SGR-styled single line so its visible width never exceeds `maxWidth`.
 * Appends SGR reset if any styling was active before truncation.
 */
export function truncateWidth(text: string, maxWidth: number, ellipsis = "…"): string {
  const cap = Math.max(0, maxWidth);
  if (cap === 0) return "";
  if (visibleWidth(text) <= cap) return text;
  const ellipsisW = visibleWidth(ellipsis);
  const target = ellipsisW <= cap ? cap - ellipsisW : cap;
  const keepEllipsis = ellipsisW <= cap;

  let out = "";
  let w = 0;
  let sawSgr = false;
  let lastIndex = 0;
  const re = new RegExp(SGR_RE.source, "g");
  for (const match of text.matchAll(re)) {
    const idx = match.index ?? 0;
    const chunk = text.slice(lastIndex, idx);
    for (const g of segmentGraphemes(chunk)) {
      const gw = graphemeWidth(g);
      if (w + gw > target) {
        return `${out}${keepEllipsis ? ellipsis : ""}${sawSgr ? RESET : ""}`;
      }
      out += g;
      w += gw;
    }
    out += match[0];
    sawSgr = true;
    lastIndex = idx + match[0].length;
  }
  const tail = text.slice(lastIndex);
  for (const g of segmentGraphemes(tail)) {
    const gw = graphemeWidth(g);
    if (w + gw > target) {
      return `${out}${keepEllipsis ? ellipsis : ""}${sawSgr ? RESET : ""}`;
    }
    out += g;
    w += gw;
  }
  return sawSgr ? `${out}${RESET}` : out;
}

/**
 * Wraps a single SGR-styled line (no newlines) into physical lines with `visibleWidth <= width`.
 * Active SGR styles carry cleanly across line breaks and reset at the end of styled physical lines.
 */
export function wrapStyledLine(line: string, width: number): string[] {
  const maxW = Math.max(1, width);
  if (line === "") return [""];

  const out: string[] = [];
  const sgr: SgrState = {};
  let current = "";
  let currentW = 0;
  let lineHasSgr = false;

  const pushLine = () => {
    out.push(lineHasSgr && hasActiveSgr(sgr) ? `${current}${RESET}` : current);
    const reopen = formatSgrState(sgr);
    current = reopen;
    currentW = 0;
    lineHasSgr = reopen !== "";
  };

  const re = new RegExp(SGR_RE.source, "g");
  let lastIndex = 0;
  const consumePlain = (plain: string) => {
    for (const g of segmentGraphemes(plain)) {
      const gw = graphemeWidth(g);
      if (currentW > 0 && currentW + gw > maxW) {
        pushLine();
      }
      current += g;
      currentW += gw;
    }
  };

  for (const match of line.matchAll(re)) {
    const idx = match.index ?? 0;
    if (idx > lastIndex) consumePlain(line.slice(lastIndex, idx));
    applySgrParams(sgr, match[1] ?? "");
    current += match[0];
    lineHasSgr = true;
    lastIndex = idx + match[0].length;
  }
  if (lastIndex < line.length) consumePlain(line.slice(lastIndex));

  if (current !== "" || out.length === 0) {
    out.push(lineHasSgr && hasActiveSgr(sgr) ? `${current}${RESET}` : current);
  }
  return out;
}

export function wrapStyledText(text: string, width: number): string[] {
  const lines = text.split("\n");
  const out: string[] = [];
  for (const line of lines) {
    out.push(...wrapStyledLine(line, width));
  }
  return out;
}
