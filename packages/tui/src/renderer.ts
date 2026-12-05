import { BSU, ESU, HIDE_CURSOR, RESET, SHOW_CURSOR, type TerminalIO } from "./terminal.js";
import { truncateWidth } from "./text.js";

export interface RenderFrame {
  /** Finalized lines to append once into the terminal's native scrollback buffer. */
  commitLines?: readonly string[];
  /** Active bottom region lines; each line must fit within `terminal.columns`. */
  liveLines: readonly string[];
  /** Target cursor row/col inside `liveLines`, or null to keep cursor hidden. */
  cursor: { row: number; col: number } | null;
}

/** The most rows the bottom region may take on a terminal this tall; anything above that is cut off. */
export function liveRegionRows(rows: number): number {
  return Math.max(4, Math.max(4, rows) - 1);
}

/**
 * Primary-screen streaming renderer with line-level differential updates for the bottom live zone.
 * Finalized items scroll naturally into native terminal scrollback; the live zone stays bounded
 * below `rows - 1` so cursor-up sequences never cross the top of the viewport.
 */
export class ScreenRenderer {
  private prevLines: string[] = [];
  private prevCursorRow = 0;
  private prevWidth = 0;
  private prevRows = 0;

  constructor(private readonly terminal: TerminalIO) {}

  render(frame: RenderFrame): void {
    const width = Math.max(10, this.terminal.columns);
    const rows = Math.max(4, this.terminal.rows);
    const maxLive = liveRegionRows(rows);

    const commits = (frame.commitLines ?? []).map((line) => truncateWidth(line.replace(/\r?\n/g, " "), width));
    // Only the rows that will be shown are measured: a streaming answer can be thousands of lines.
    const dropped = Math.max(0, frame.liveLines.length - maxLive);
    const live = frame.liveLines.slice(dropped).map((line) => truncateWidth(line.replace(/\r?\n/g, " "), width));
    let cursor = frame.cursor ? { ...frame.cursor } : null;

    if (dropped > 0) {
      live[0] = truncateWidth(`… (${dropped + 1} lines above)`, width);
      if (cursor) {
        cursor.row -= dropped;
        if (cursor.row <= 0 || cursor.row >= live.length) cursor = null;
      }
    }

    const parts: string[] = [BSU, HIDE_CURSOR];
    const sizeChanged =
      (this.prevWidth !== 0 && this.prevWidth !== width) || (this.prevRows !== 0 && this.prevRows !== rows);
    let curRow = this.prevCursorRow;

    if (commits.length > 0 || this.prevLines.length === 0 || sizeChanged) {
      const up = Math.min(curRow, Math.max(0, rows - 1));
      if (this.prevLines.length > 0 && up > 0) {
        parts.push(`\x1b[${up}A`);
      }
      parts.push("\r\x1b[J");
      if (commits.length > 0) {
        parts.push(`${commits.join("\n")}\n`);
      }
      if (live.length > 0) {
        parts.push(live.join("\n"));
      }
      curRow = Math.max(0, live.length - 1);
    } else {
      const pLen = this.prevLines.length;
      const lLen = live.length;
      const same = pLen === lLen && this.prevLines.every((line, i) => line === live[i]);
      if (!same) {
        let allocatedBottom = pLen - 1;
        const moveTo = (target: number) => {
          if (target === curRow) return;
          if (target < curRow) {
            parts.push(`\x1b[${curRow - target}A`);
            curRow = target;
            return;
          }
          if (target <= allocatedBottom) {
            parts.push(`\x1b[${target - curRow}B`);
            curRow = target;
            return;
          }
          if (curRow < allocatedBottom) {
            parts.push(`\x1b[${allocatedBottom - curRow}B`);
          }
          parts.push("\n".repeat(target - allocatedBottom));
          allocatedBottom = target;
          curRow = target;
        };

        for (let i = 0; i < lLen; i++) {
          if (i < pLen && this.prevLines[i] === live[i]) continue;
          moveTo(i);
          parts.push(`\r${live[i] ?? ""}\x1b[K`);
        }
        if (lLen < pLen) {
          moveTo(lLen);
          parts.push("\r\x1b[J");
        }
      }
    }

    let nextCursorRow = Math.max(0, live.length - 1);
    if (cursor && live.length > 0) {
      const targetRow = Math.max(0, Math.min(live.length - 1, cursor.row));
      const targetCol = Math.max(0, Math.min(width - 1, cursor.col));
      if (targetRow < curRow) parts.push(`\x1b[${curRow - targetRow}A`);
      else if (targetRow > curRow) parts.push(`\x1b[${targetRow - curRow}B`);
      parts.push("\r");
      if (targetCol > 0) parts.push(`\x1b[${targetCol}C`);
      parts.push(SHOW_CURSOR);
      nextCursorRow = targetRow;
    } else {
      const endRow = Math.max(0, live.length - 1);
      if (endRow < curRow) parts.push(`\x1b[${curRow - endRow}A`);
      else if (endRow > curRow) parts.push(`\x1b[${endRow - curRow}B`);
      parts.push("\r");
      nextCursorRow = endRow;
    }

    parts.push(ESU);
    this.terminal.write(parts.join(""));

    this.prevLines = live;
    this.prevCursorRow = nextCursorRow;
    this.prevWidth = width;
    this.prevRows = rows;
  }

  /** Moves past the live zone onto a clean new line so the shell prompt never overwrites TUI lines. */
  finalize(): void {
    if (this.prevLines.length > 0) {
      const tail = this.prevLines.length - 1;
      const down = tail - this.prevCursorRow;
      const move = down > 0 ? `\x1b[${down}B` : "";
      this.terminal.write(`${move}\r\n${SHOW_CURSOR}${RESET}`);
    } else {
      this.terminal.write(`${SHOW_CURSOR}${RESET}`);
    }
    this.prevLines = [];
    this.prevCursorRow = 0;
    this.prevWidth = 0;
    this.prevRows = 0;
  }
}

/** Coalesces high-frequency streaming updates while letting discrete control events flush immediately. */
export class RenderScheduler {
  private timer?: ReturnType<typeof setTimeout>;
  private disposed = false;

  constructor(
    private readonly onFlush: () => void,
    private readonly intervalMs = 16,
  ) {}

  schedule(): void {
    if (this.disposed || this.timer) return;
    this.timer = setTimeout(() => {
      this.timer = undefined;
      if (!this.disposed) this.onFlush();
    }, this.intervalMs);
    this.timer.unref();
  }

  flushNow(): void {
    if (this.disposed) return;
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = undefined;
    }
    this.onFlush();
  }

  dispose(): void {
    this.disposed = true;
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = undefined;
    }
  }
}
