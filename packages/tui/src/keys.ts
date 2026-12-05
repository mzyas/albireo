export type KeyEvent =
  | {
      type: "key";
      name: string;
      ctrl?: boolean;
      alt?: boolean;
      shift?: boolean;
      text?: string;
    }
  | {
      type: "paste";
      text: string;
    };

const PASTE_START = "\x1b[200~";
const PASTE_END = "\x1b[201~";

function decodeModifiers(mod: number): { shift: boolean; alt: boolean; ctrl: boolean } {
  const mask = Math.max(0, mod - 1);
  return {
    shift: Boolean(mask & 1),
    alt: Boolean(mask & 2),
    ctrl: Boolean(mask & 4),
  };
}

function makeKey(name: string, mods: { shift?: boolean; alt?: boolean; ctrl?: boolean } = {}, text?: string): KeyEvent {
  return {
    type: "key",
    name,
    ...(mods.ctrl ? { ctrl: true } : {}),
    ...(mods.alt ? { alt: true } : {}),
    ...(mods.shift ? { shift: true } : {}),
    ...(text !== undefined ? { text } : {}),
  };
}

function keyFromCodepoint(cp: number, mods: { shift: boolean; alt: boolean; ctrl: boolean }): KeyEvent | null {
  if (cp === 13) return makeKey("enter", mods);
  if (cp === 9) return makeKey("tab", mods);
  if (cp === 27) return makeKey("escape", mods);
  if (cp === 127 || cp === 8) return makeKey("backspace", mods);
  if (cp >= 32 && cp <= 0x10ffff) {
    const ch = String.fromCodePoint(cp);
    if (!mods.ctrl && !mods.alt) return makeKey("char", { shift: mods.shift }, ch);
    return makeKey(ch.toLowerCase(), mods);
  }
  return null;
}

function parseModParam(param: string | undefined): {
  mods: { shift: boolean; alt: boolean; ctrl: boolean };
  release: boolean;
} {
  if (!param) return { mods: decodeModifiers(1), release: false };
  const [modRaw, eventType] = param.split(":");
  const mod = Number(modRaw || 1);
  return {
    mods: decodeModifiers(Number.isFinite(mod) ? mod : 1),
    release: eventType === "3",
  };
}

function parseCsi(params: string, final: string): KeyEvent | null {
  const arrowOrNav: Record<string, string> = { A: "up", B: "down", C: "right", D: "left", H: "home", F: "end" };
  const mappedNav = arrowOrNav[final];
  if (mappedNav) {
    const { mods, release } = parseModParam(params.split(";")[1]);
    return release ? null : makeKey(mappedNav, mods);
  }
  if (final === "Z") return makeKey("tab", { shift: true });

  if (final === "u") {
    const [cpRaw, modRaw] = params.split(";");
    const cp = Number(cpRaw?.split(":")[0] ?? NaN);
    const { mods, release } = parseModParam(modRaw);
    if (release || !Number.isFinite(cp)) return null;
    return keyFromCodepoint(cp, mods);
  }

  if (final === "~") {
    const parts = params.split(";");
    const code = Number(parts[0]);
    if (code === 27 && parts.length >= 3) {
      const { mods, release } = parseModParam(parts[1]);
      const cp = Number(parts[2]);
      if (release || !Number.isFinite(cp)) return null;
      return keyFromCodepoint(cp, mods);
    }
    const { mods, release } = parseModParam(parts[1]);
    if (release) return null;
    if (code === 1 || code === 7) return makeKey("home", mods);
    if (code === 3) return makeKey("delete", mods);
    if (code === 4 || code === 8) return makeKey("end", mods);
    if (code === 5) return makeKey("pageup", mods);
    if (code === 6) return makeKey("pagedown", mods);
  }
  return null;
}

/**
 * Incremental parser for raw terminal input chunks. Handles split ANSI escape sequences,
 * lone-Escape timeout disambiguation, CSI u / modifyOtherKeys newlines, and Bracketed Paste.
 */
export class KeyParser {
  private buffer = "";
  private inPaste = false;
  private escTimer?: ReturnType<typeof setTimeout>;
  private disposed = false;

  constructor(
    private readonly onEvent: (ev: KeyEvent) => void,
    private readonly escTimeoutMs = 25,
  ) {}

  feed(chunk: string): void {
    if (this.disposed || !chunk) return;
    this.clearTimer();
    this.buffer += chunk;
    this.drain();
  }

  dispose(): void {
    this.disposed = true;
    this.clearTimer();
    this.buffer = "";
    this.inPaste = false;
  }

  private clearTimer(): void {
    if (this.escTimer) {
      clearTimeout(this.escTimer);
      this.escTimer = undefined;
    }
  }

  private scheduleIncompleteFlush(): void {
    this.clearTimer();
    this.escTimer = setTimeout(() => {
      this.escTimer = undefined;
      if (this.disposed || this.buffer.length === 0) return;
      if (this.buffer === "\x1b") {
        this.buffer = "";
        this.onEvent(makeKey("escape"));
        return;
      }
      // Drop stalled incomplete sequence and resume parsing any remaining bytes.
      this.buffer = this.buffer.slice(1);
      this.drain();
    }, this.escTimeoutMs);
    this.escTimer.unref();
  }

  private drain(): void {
    while (this.buffer.length > 0 && !this.disposed) {
      if (this.inPaste) {
        const endIdx = this.buffer.indexOf(PASTE_END);
        if (endIdx < 0) return;
        const pasted = this.buffer.slice(0, endIdx);
        this.buffer = this.buffer.slice(endIdx + PASTE_END.length);
        this.inPaste = false;
        this.onEvent({ type: "paste", text: pasted });
        continue;
      }

      if (this.buffer.startsWith(PASTE_START)) {
        this.buffer = this.buffer.slice(PASTE_START.length);
        this.inPaste = true;
        continue;
      }

      const first = this.buffer[0] as string;
      if (first === "\x1b") {
        if (this.buffer.length === 1) {
          this.scheduleIncompleteFlush();
          return;
        }
        const second = this.buffer[1] as string;
        if (second === "[") {
          if (PASTE_START.startsWith(this.buffer)) {
            this.scheduleIncompleteFlush();
            return;
          }
          // Scan CSI parameter/intermediate bytes until final 0x40..0x7E
          let end = 2;
          while (end < this.buffer.length && end < 40) {
            const code = this.buffer.charCodeAt(end);
            if (code >= 0x40 && code <= 0x7e) break;
            end++;
          }
          if (end >= this.buffer.length) {
            if (this.buffer.length < 40) {
              this.scheduleIncompleteFlush();
              return;
            }
            this.buffer = this.buffer.slice(2);
            continue;
          }
          const params = this.buffer.slice(2, end);
          const final = this.buffer[end] as string;
          this.buffer = this.buffer.slice(end + 1);
          const ev = parseCsi(params, final);
          if (ev) this.onEvent(ev);
          continue;
        }
        if (second === "O") {
          if (this.buffer.length < 3) {
            this.scheduleIncompleteFlush();
            return;
          }
          const code = this.buffer[2] as string;
          this.buffer = this.buffer.slice(3);
          const map: Record<string, string> = { A: "up", B: "down", C: "right", D: "left", H: "home", F: "end" };
          const name = map[code];
          if (name) this.onEvent(makeKey(name));
          continue;
        }
        if (second === "\r" || second === "\n") {
          this.buffer = this.buffer.slice(2);
          this.onEvent(makeKey("enter", { alt: true }));
          continue;
        }
        if (second === "\x7f" || second === "\x08") {
          this.buffer = this.buffer.slice(2);
          this.onEvent(makeKey("backspace", { alt: true }));
          continue;
        }
        if (second === "\x1b") {
          this.buffer = this.buffer.slice(1);
          this.onEvent(makeKey("escape"));
          continue;
        }
        const cp2 = this.buffer.codePointAt(1) ?? 0;
        const step = cp2 > 0xffff ? 3 : 2;
        const ch = this.buffer.slice(1, step);
        this.buffer = this.buffer.slice(step);
        if (cp2 >= 1 && cp2 <= 26) {
          this.onEvent(makeKey(String.fromCharCode(cp2 + 96), { alt: true, ctrl: true }));
        } else {
          this.onEvent(makeKey(ch.toLowerCase(), { alt: true }));
        }
        continue;
      }

      const code = first.charCodeAt(0);
      if (first === "\r") {
        this.buffer = this.buffer.slice(1);
        this.onEvent(makeKey("enter"));
      } else if (first === "\n") {
        this.buffer = this.buffer.slice(1);
        this.onEvent(makeKey("j", { ctrl: true }));
      } else if (first === "\t") {
        this.buffer = this.buffer.slice(1);
        this.onEvent(makeKey("tab"));
      } else if (first === "\x7f" || first === "\x08") {
        this.buffer = this.buffer.slice(1);
        this.onEvent(makeKey("backspace"));
      } else if (code >= 1 && code <= 26) {
        this.buffer = this.buffer.slice(1);
        this.onEvent(makeKey(String.fromCharCode(code + 96), { ctrl: true }));
      } else if (code >= 0x20) {
        // Avoid splitting a UTF-16 surrogate pair at the end of a chunk.
        if (code >= 0xd800 && code <= 0xdbff && this.buffer.length === 1) {
          return;
        }
        const cp = this.buffer.codePointAt(0) ?? code;
        const len = cp > 0xffff ? 2 : 1;
        const text = this.buffer.slice(0, len);
        this.buffer = this.buffer.slice(len);
        this.onEvent(makeKey("char", {}, text));
      } else {
        this.buffer = this.buffer.slice(1);
      }
    }
  }
}
