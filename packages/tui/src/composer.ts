import { graphemeWidth, sanitizeTerminalText, segmentGraphemes } from "./text.js";

export interface Trigger {
  kind: "mention" | "command";
  query: string;
  start: number;
  end: number;
}

/**
 * Finds the `@file` or `/command` token under `caret`.
 * Mentions start a word with `@` (emails are ignored); commands start at offset 0 with `/`.
 */
export function activeTrigger(text: string, caret: number): Trigger | null {
  let start = caret;
  while (start > 0 && !/\s/.test(text[start - 1] as string)) start--;
  let end = caret;
  while (end < text.length && !/\s/.test(text[end] as string)) end++;
  const word = text.slice(start, caret);
  if (word.startsWith("@")) {
    return { kind: "mention", query: word.slice(1).replace(/^"/, ""), start, end };
  }
  if (word.startsWith("/") && start === 0) {
    return { kind: "command", query: word.slice(1), start, end };
  }
  return null;
}

export function applyCompletion(text: string, trigger: Trigger, replacement: string): { text: string; caret: number } {
  const after = text.slice(trigger.end);
  const next = text.slice(0, trigger.start) + replacement + (after.startsWith(" ") ? "" : " ") + after;
  return { text: next, caret: trigger.start + replacement.length + 1 };
}

export function formatMention(filePath: string): string {
  return /\s/.test(filePath) ? `@"${filePath}"` : `@${filePath}`;
}

interface CaretPos {
  offset: number;
  col: number;
}

interface VisualRow {
  logicalIndex: number;
  text: string;
  positions: CaretPos[];
}

function buildVisualRows(text: string, prefixWidth: number, contentWidth: number): VisualRow[] {
  const safeContentWidth = Math.max(2, contentWidth);
  const logicalLines = text.split("\n");
  const rows: VisualRow[] = [];
  let lineStartOffset = 0;

  for (let li = 0; li < logicalLines.length; li++) {
    const line = logicalLines[li] ?? "";
    const graphemes = segmentGraphemes(line);
    let rowText = "";
    let rowW = 0;
    let positions: CaretPos[] = [{ offset: lineStartOffset, col: prefixWidth }];
    let offset = lineStartOffset;

    for (const g of graphemes) {
      const gw = graphemeWidth(g);
      if (rowW > 0 && rowW + gw > safeContentWidth) {
        rows.push({ logicalIndex: li, text: rowText, positions });
        rowText = "";
        rowW = 0;
        positions = [{ offset, col: prefixWidth }];
      }
      rowText += g;
      rowW += gw;
      offset += g.length;
      positions.push({ offset, col: prefixWidth + rowW });
    }
    rows.push({ logicalIndex: li, text: rowText, positions });
    lineStartOffset += line.length + 1; // +1 for "\n"
  }

  return rows;
}

function findCursorInRows(rows: readonly VisualRow[], caret: number): { row: number; col: number } {
  for (let r = rows.length - 1; r >= 0; r--) {
    const row = rows[r];
    if (!row) continue;
    for (const p of row.positions) {
      if (p.offset === caret) return { row: r, col: p.col };
    }
  }
  const lastRow = Math.max(0, rows.length - 1);
  const lastPos = rows[lastRow]?.positions.at(-1);
  return { row: lastRow, col: lastPos?.col ?? 0 };
}

function closestOffsetInRow(row: VisualRow, targetCol: number): number {
  let best = row.positions[0]?.offset ?? 0;
  let bestDist = Number.POSITIVE_INFINITY;
  for (const p of row.positions) {
    const dist = Math.abs(p.col - targetCol);
    if (dist < bestDist) {
      bestDist = dist;
      best = p.offset;
    }
  }
  return best;
}

function graphemeRanges(text: string): Array<{ start: number; end: number }> {
  const ranges: Array<{ start: number; end: number }> = [];
  let offset = 0;
  for (const g of segmentGraphemes(text)) {
    ranges.push({ start: offset, end: offset + g.length });
    offset += g.length;
  }
  return ranges;
}

const MAX_HISTORY = 200;

/** Multi-line, grapheme-aware terminal composer with history and per-session drafts. */
export class Composer {
  private _text = "";
  private _caret = 0;
  private history: string[] = [];
  private historyIndex = -1;
  private stashDraft = "";
  private drafts = new Map<string, string>();

  get text(): string {
    return this._text;
  }

  get caret(): number {
    return this._caret;
  }

  setText(text: string, caret = text.length): void {
    const clean = sanitizeTerminalText(text);
    this._text = clean;
    this._caret = this.clampToGraphemeBoundary(Math.max(0, Math.min(clean.length, caret)));
    this.historyIndex = -1;
  }

  clear(): void {
    this._text = "";
    this._caret = 0;
    this.historyIndex = -1;
  }

  insert(raw: string): void {
    const clean = sanitizeTerminalText(raw);
    if (!clean) return;
    this._text = this._text.slice(0, this._caret) + clean + this._text.slice(this._caret);
    this._caret += clean.length;
    this.historyIndex = -1;
  }

  newline(): void {
    this.insert("\n");
  }

  backspace(): void {
    if (this._caret === 0) return;
    const ranges = graphemeRanges(this._text);
    for (let i = ranges.length - 1; i >= 0; i--) {
      const r = ranges[i];
      if (r && r.end <= this._caret) {
        this._text = this._text.slice(0, r.start) + this._text.slice(this._caret);
        this._caret = r.start;
        this.historyIndex = -1;
        return;
      }
    }
    this._text = this._text.slice(this._caret);
    this._caret = 0;
    this.historyIndex = -1;
  }

  deleteForward(): void {
    if (this._caret >= this._text.length) return;
    const ranges = graphemeRanges(this._text);
    for (const r of ranges) {
      if (r.start >= this._caret) {
        this._text = this._text.slice(0, this._caret) + this._text.slice(r.end);
        this.historyIndex = -1;
        return;
      }
    }
  }

  moveLeft(): void {
    if (this._caret === 0) return;
    const ranges = graphemeRanges(this._text);
    for (let i = ranges.length - 1; i >= 0; i--) {
      const r = ranges[i];
      if (r && r.start < this._caret) {
        this._caret = r.start;
        return;
      }
    }
    this._caret = 0;
  }

  moveRight(): void {
    if (this._caret >= this._text.length) return;
    const ranges = graphemeRanges(this._text);
    for (const r of ranges) {
      if (r.end > this._caret) {
        this._caret = r.end;
        return;
      }
    }
    this._caret = this._text.length;
  }

  private currentLineStart(): number {
    if (this._caret === 0) return 0;
    const prevNl = this._text.lastIndexOf("\n", this._caret - 1);
    return prevNl >= 0 ? prevNl + 1 : 0;
  }

  moveHome(): void {
    this._caret = this.currentLineStart();
  }

  moveEnd(): void {
    const nextNl = this._text.indexOf("\n", this._caret);
    this._caret = nextNl >= 0 ? nextNl : this._text.length;
  }

  deleteWordBack(): void {
    if (this._caret === 0) return;
    const lineStart = this.currentLineStart();
    let pos = this._caret;
    if (pos === lineStart) {
      this.backspace();
      return;
    }
    while (pos > lineStart && /[ \t]/.test(this._text[pos - 1] ?? "")) pos--;
    while (pos > lineStart && !/[ \t]/.test(this._text[pos - 1] ?? "")) pos--;
    pos = this.clampToGraphemeBoundary(pos);
    this._text = this._text.slice(0, pos) + this._text.slice(this._caret);
    this._caret = pos;
    this.historyIndex = -1;
  }

  deleteToStart(): void {
    const lineStart = this.currentLineStart();
    if (this._caret === lineStart) return;
    this._text = this._text.slice(0, lineStart) + this._text.slice(this._caret);
    this._caret = lineStart;
    this.historyIndex = -1;
  }

  deleteToEnd(): void {
    const nextNl = this._text.indexOf("\n", this._caret);
    const lineEnd = nextNl >= 0 ? nextNl : this._text.length;
    if (this._caret === lineEnd) return;
    this._text = this._text.slice(0, this._caret) + this._text.slice(lineEnd);
    this.historyIndex = -1;
  }

  moveUp(width: number, prefixWidth: number): void {
    const contentWidth = Math.max(2, width - prefixWidth - 1);
    const rows = buildVisualRows(this._text, prefixWidth, contentWidth);
    const cur = findCursorInRows(rows, this._caret);
    if (cur.row > 0) {
      const targetRow = rows[cur.row - 1];
      if (targetRow) this._caret = closestOffsetInRow(targetRow, cur.col);
      return;
    }
    this.historyPrev();
  }

  moveDown(width: number, prefixWidth: number): void {
    const contentWidth = Math.max(2, width - prefixWidth - 1);
    const rows = buildVisualRows(this._text, prefixWidth, contentWidth);
    const cur = findCursorInRows(rows, this._caret);
    if (cur.row < rows.length - 1) {
      const targetRow = rows[cur.row + 1];
      if (targetRow) this._caret = closestOffsetInRow(targetRow, cur.col);
      return;
    }
    this.historyNext();
  }

  pushHistory(entry: string): void {
    if (!entry.trim()) return;
    if (this.history[this.history.length - 1] !== entry) {
      this.history.push(entry);
      if (this.history.length > MAX_HISTORY) this.history.shift();
    }
    this.historyIndex = -1;
    this.stashDraft = "";
  }

  historyPrev(): void {
    if (this.history.length === 0) return;
    if (this.historyIndex === -1) {
      this.stashDraft = this._text;
      this.historyIndex = this.history.length - 1;
    } else if (this.historyIndex > 0) {
      this.historyIndex--;
    } else {
      return;
    }
    this._text = this.history[this.historyIndex] ?? "";
    this._caret = this._text.length;
  }

  historyNext(): void {
    if (this.historyIndex === -1) return;
    if (this.historyIndex < this.history.length - 1) {
      this.historyIndex++;
      this._text = this.history[this.historyIndex] ?? "";
    } else {
      this.historyIndex = -1;
      this._text = this.stashDraft;
    }
    this._caret = this._text.length;
  }

  saveDraft(sessionId: string): void {
    if (this._text) this.drafts.set(sessionId, this._text);
    else this.drafts.delete(sessionId);
  }

  loadDraft(sessionId: string): void {
    const saved = this.drafts.get(sessionId) ?? "";
    this.setText(saved, saved.length);
  }

  layout(
    width: number,
    firstPrefix: string,
    contPrefix: string,
    prefixWidth: number,
    maxLines: number,
    placeholder = "",
  ): { lines: string[]; cursor: { row: number; col: number } } {
    const contentWidth = Math.max(2, width - prefixWidth - 1);
    if (this._text === "" && placeholder) {
      return {
        lines: [`${firstPrefix}${placeholder}`],
        cursor: { row: 0, col: prefixWidth },
      };
    }
    const rows = buildVisualRows(this._text, prefixWidth, contentWidth);
    const cur = findCursorInRows(rows, this._caret);
    const cap = Math.max(1, maxLines);
    const start = rows.length > cap ? Math.max(0, Math.min(rows.length - cap, cur.row - cap + 1)) : 0;
    const end = Math.min(rows.length, start + cap);
    const lines: string[] = [];
    for (let i = start; i < end; i++) {
      const row = rows[i];
      const prefix = i === 0 ? firstPrefix : contPrefix;
      lines.push(`${prefix}${row?.text ?? ""}`);
    }
    return {
      lines,
      cursor: { row: cur.row - start, col: Math.min(Math.max(0, width - 1), cur.col) },
    };
  }

  private clampToGraphemeBoundary(pos: number): number {
    for (const r of graphemeRanges(this._text)) {
      if (pos === r.start || pos === r.end) return pos;
      if (pos > r.start && pos < r.end) return r.start;
    }
    return this._text.length;
  }
}
