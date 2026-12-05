export const BSU = "\x1b[?2026h";
export const ESU = "\x1b[?2026l";
export const HIDE_CURSOR = "\x1b[?25l";
export const SHOW_CURSOR = "\x1b[?25h";
export const PASTE_ON = "\x1b[?2004h";
export const PASTE_OFF = "\x1b[?2004l";
export const RESET = "\x1b[0m";

export interface TerminalIO {
  readonly isTTY: boolean;
  readonly columns: number;
  readonly rows: number;
  readonly colorEnabled: boolean;
  write(data: string): void;
  setRawMode(raw: boolean): void;
  onData(listener: (chunk: string) => void): () => void;
  onResize(listener: () => void): () => void;
  pause?(): void;
  resume?(): void;
}

export function detectColorEnabled(): boolean {
  if (process.env.NO_COLOR !== undefined && process.env.NO_COLOR !== "") return false;
  if (process.env.FORCE_COLOR !== undefined && process.env.FORCE_COLOR !== "0") return true;
  return Boolean(process.stdout.isTTY) && process.env.TERM !== "dumb";
}

export class NodeTerminalIO implements TerminalIO {
  get isTTY(): boolean {
    return Boolean(process.stdin.isTTY && process.stdout.isTTY);
  }

  get columns(): number {
    return process.stdout.columns && process.stdout.columns > 0 ? process.stdout.columns : 80;
  }

  get rows(): number {
    return process.stdout.rows && process.stdout.rows > 0 ? process.stdout.rows : 24;
  }

  get colorEnabled(): boolean {
    return detectColorEnabled();
  }

  write(data: string): void {
    process.stdout.write(data);
  }

  setRawMode(raw: boolean): void {
    if (process.stdin.isTTY && typeof process.stdin.setRawMode === "function") {
      if (raw) process.stdin.setEncoding("utf8");
      process.stdin.setRawMode(raw);
    }
  }

  onData(listener: (chunk: string) => void): () => void {
    const handler = (chunk: Buffer | string) => {
      listener(typeof chunk === "string" ? chunk : chunk.toString("utf8"));
    };
    process.stdin.on("data", handler);
    return () => {
      process.stdin.off("data", handler);
    };
  }

  onResize(listener: () => void): () => void {
    process.stdout.on("resize", listener);
    return () => {
      process.stdout.off("resize", listener);
    };
  }

  pause(): void {
    process.stdin.pause();
  }

  resume(): void {
    process.stdin.resume();
  }
}

export interface MemoryTerminalOptions {
  columns?: number;
  rows?: number;
  isTTY?: boolean;
  colorEnabled?: boolean;
}

/** Deterministic in-memory terminal for automated tests without a real TTY. */
export class MemoryTerminalIO implements TerminalIO {
  readonly isTTY: boolean;
  readonly colorEnabled: boolean;
  columns: number;
  rows: number;
  rawMode = false;
  paused = true;
  readonly writes: string[] = [];
  private readonly dataListeners = new Set<(chunk: string) => void>();
  private readonly resizeListeners = new Set<() => void>();

  constructor(opts: MemoryTerminalOptions = {}) {
    this.columns = opts.columns ?? 80;
    this.rows = opts.rows ?? 24;
    this.isTTY = opts.isTTY ?? true;
    this.colorEnabled = opts.colorEnabled ?? false;
  }

  write(data: string): void {
    this.writes.push(data);
  }

  setRawMode(raw: boolean): void {
    this.rawMode = raw;
  }

  onData(listener: (chunk: string) => void): () => void {
    this.dataListeners.add(listener);
    return () => {
      this.dataListeners.delete(listener);
    };
  }

  onResize(listener: () => void): () => void {
    this.resizeListeners.add(listener);
    return () => {
      this.resizeListeners.delete(listener);
    };
  }

  pause(): void {
    this.paused = true;
  }

  resume(): void {
    this.paused = false;
  }

  emitData(chunk: string): void {
    for (const listener of [...this.dataListeners]) listener(chunk);
  }

  resize(columns: number, rows: number): void {
    this.columns = columns;
    this.rows = rows;
    for (const listener of [...this.resizeListeners]) listener();
  }

  output(): string {
    return this.writes.join("");
  }

  clearWrites(): void {
    this.writes.length = 0;
  }
}

export interface Style {
  readonly enabled: boolean;
  bold(text: string): string;
  dim(text: string): string;
  italic(text: string): string;
  blue(text: string): string;
  gold(text: string): string;
  green(text: string): string;
  red(text: string): string;
  cyan(text: string): string;
  gray(text: string): string;
  inverse(text: string): string;
  bgSubtle(text: string): string;
}

export function createStyle(enabled: boolean): Style {
  const wrap = (open: string, close: string) => (text: string) =>
    enabled && text.length > 0 ? `\x1b[${open}m${text}\x1b[${close}m` : text;
  return {
    enabled,
    bold: wrap("1", "22"),
    dim: wrap("2", "22"),
    italic: wrap("3", "23"),
    blue: wrap("34", "39"),
    gold: wrap("33", "39"),
    green: wrap("32", "39"),
    red: wrap("31", "39"),
    cyan: wrap("36", "39"),
    gray: wrap("90", "39"),
    inverse: wrap("7", "27"),
    bgSubtle: wrap("48;5;236", "49"),
  };
}

/** Idempotent raw-mode and bracketed-paste guard; always restores terminal state on exit. */
export class TerminalSession {
  private active = false;
  private readonly registerExitHook: boolean;
  private exitHook?: () => void;

  constructor(
    private readonly terminal: TerminalIO,
    registerExitHook = terminal instanceof NodeTerminalIO,
  ) {
    this.registerExitHook = registerExitHook;
  }

  enter(): void {
    if (this.active) return;
    this.active = true;
    if (this.registerExitHook) {
      this.exitHook = () => this.exit();
      process.once("exit", this.exitHook);
    }
    this.terminal.setRawMode(true);
    this.terminal.resume?.();
    this.terminal.write(PASTE_ON);
  }

  exit(): void {
    if (!this.active) return;
    this.active = false;
    if (this.exitHook) {
      process.off("exit", this.exitHook);
      this.exitHook = undefined;
    }
    this.terminal.write(ESU + PASTE_OFF + SHOW_CURSOR + RESET);
    try {
      this.terminal.setRawMode(false);
    } finally {
      this.terminal.pause?.();
    }
  }
}
