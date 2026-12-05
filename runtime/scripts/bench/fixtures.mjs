// Test data for bench.mjs: isolated config dirs, saved sessions and a grep corpus.
import { copyFileSync, existsSync, mkdirSync, readdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import path from "node:path";

/** The resumed session in the `resume-2000` scenario. */
export const BIG_SESSION_ID = "20261204-120000-b16b16";

/**
 * Environment that points both runtimes' user config dir at `root`, and the albiagent dir inside it.
 * Mirrors `defaultVaultDir` in packages/vault/src/fs.ts and `DefaultConfigDir` in internal/fsutil.
 */
export function configEnv(root) {
  if (process.platform === "win32") return { env: { APPDATA: root }, dir: path.join(root, "albiagent") };
  if (process.platform === "darwin") {
    return { env: { HOME: root }, dir: path.join(root, "Library", "Application Support", "albiagent") };
  }
  return { env: { XDG_CONFIG_HOME: root }, dir: path.join(root, "albiagent") };
}

/** A custom provider without credentials, served by the mock. */
export function writeProviders(dir, port) {
  mkdirSync(dir, { recursive: true });
  const providers = {
    mock: {
      api: "openai-completions",
      baseURL: `http://127.0.0.1:${port}/v1`,
      auth: "none",
      defaultModel: "bench-0-1",
    },
  };
  writeFileSync(path.join(dir, "providers.json"), `${JSON.stringify({ providers }, null, 2)}\n`);
}

const WORDS = ["const", "value", "export", "function", "return", "await", "session", "provider", "message", "tool"];
const filler = (n, seed) => {
  let s = "";
  for (let i = 0; s.length < n; i++) s += `${WORDS[(i * 7 + seed) % WORDS.length]} `;
  return s.slice(0, n);
};

/** One v2 session file: user / assistant tool_call / tool_result / assistant text, repeated. */
function writeSession(dir, id, cwd, count, createdAt, resultSize) {
  const lines = [JSON.stringify({ type: "session", v: 2, id, createdAt, cwd })];
  let parentId = null;
  for (let i = 0; i < count; i++) {
    let message;
    switch (i % 4) {
      case 0:
        message = {
          role: "user",
          content: [{ type: "text", text: i === 0 ? `Task ${id}: ${filler(80, i)}` : filler(200, i) }],
        };
        break;
      case 1:
        message = {
          role: "assistant",
          content: [
            { type: "text", text: filler(300, i) },
            { type: "tool_call", id: `call_${i}`, name: "read_file", input: { path: `src/file${i}.ts` } },
          ],
        };
        break;
      case 2:
        message = {
          role: "user",
          content: [{ type: "tool_result", callId: `call_${i - 1}`, content: filler(resultSize, i) }],
        };
        break;
      default:
        message = { role: "assistant", content: [{ type: "text", text: filler(600, i) }] };
    }
    const messageId = `m${i}`;
    lines.push(JSON.stringify({ type: "message", at: createdAt + i * 1000, id: messageId, parentId, message }));
    parentId = messageId;
  }
  writeFileSync(path.join(dir, `${id}.jsonl`), `${lines.join("\n")}\n`);
}

/** 300 small sessions of another workspace, plus one 2000-message session (~3.9 MB) of `bigCwd`. */
export function writeSessions(sessionsDir, bigCwd) {
  mkdirSync(sessionsDir, { recursive: true });
  const base = Date.UTC(2026, 10, 1);
  const p = (n) => String(n).padStart(2, "0");
  for (let k = 0; k < 300; k++) {
    const t = new Date(base + k * 3_600_000);
    const stamp = `${t.getUTCFullYear()}${p(t.getUTCMonth() + 1)}${p(t.getUTCDate())}-${p(t.getUTCHours())}0000`;
    const id = `${stamp}-${k.toString(16).padStart(6, "0")}`;
    writeSession(sessionsDir, id, path.join(path.parse(bigCwd).root, "bench-other-workspace"), 20, t.getTime(), 1500);
  }
  writeSession(sessionsDir, BIG_SESSION_ID, bigCwd, 2000, Date.UTC(2026, 11, 4, 12), 6000);
}

const CORPUS_EXTENSIONS = new Set([".js", ".mjs", ".cjs", ".ts", ".json", ".md"]);
const CORPUS_MAX_BYTES = 1_000_000; // the grep tools skip larger files

/**
 * Copies the text files under node_modules/.pnpm into `dest`, renaming `node_modules` path
 * segments (which grep skips) to `nm`. Links are not followed. Built once per work dir (the
 * marker file holds the count); returns the number of files.
 */
export function buildCorpus(repoRoot, dest) {
  const marker = path.join(dest, ".complete");
  if (existsSync(marker)) return Number(readFileSync(marker, "utf8"));
  const src = path.join(repoRoot, "node_modules", ".pnpm");
  if (!existsSync(src)) throw new Error(`no ${src}: run pnpm install first`);
  let files = 0;
  const walk = (dir, rel) => {
    for (const e of readdirSync(dir, { withFileTypes: true })) {
      if (e.isSymbolicLink()) continue;
      const abs = path.join(dir, e.name);
      const out = path.join(rel, e.name === "node_modules" ? "nm" : e.name);
      if (e.isDirectory()) {
        walk(abs, out);
      } else if (e.isFile() && CORPUS_EXTENSIONS.has(path.extname(e.name)) && statSync(abs).size < CORPUS_MAX_BYTES) {
        mkdirSync(path.join(dest, rel), { recursive: true });
        copyFileSync(abs, path.join(dest, out));
        files++;
      }
    }
  };
  walk(src, "");
  writeFileSync(marker, String(files));
  return files;
}
