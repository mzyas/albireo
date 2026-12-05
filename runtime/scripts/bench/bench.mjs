// Go vs TypeScript albiagent runtime benchmark. See "性能基准" in runtime/AGENTS.md.
//
//   node runtime/scripts/bench/bench.mjs [scenario ...] [--quick] [--runtime go|ts] [--work <dir>] [--skip-build]
//
// Builds the Go CLI and pmeasure into the work dir, runs the TS CLI from packages/cli/dist (run
// `pnpm build` first), and points both at an isolated user config dir and a local mock provider,
// so no real API or user data is touched. Prints a table and writes results-<time>.json.
import { execFileSync, spawn } from "node:child_process";
import { existsSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";
import { BIG_SESSION_ID, buildCorpus, configEnv, writeProviders, writeSessions } from "./fixtures.mjs";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const RUNTIME = path.resolve(HERE, "..", "..");
const REPO = path.resolve(RUNTIME, "..");
const EXE = process.platform === "win32" ? ".exe" : "";

const { values: opts, positionals } = parseArgs({
  allowPositionals: true,
  options: {
    quick: { type: "boolean", default: false },
    runtime: { type: "string" },
    work: { type: "string", default: path.join(os.tmpdir(), "albiagent-bench") },
    "skip-build": { type: "boolean", default: false },
  },
});
const WORK = path.resolve(opts.work);
const BIN = path.join(WORK, "bin");
const GO_CLI = path.join(BIN, `albiagent${EXE}`);
const PMEASURE = path.join(BIN, `pmeasure${EXE}`);
const TS_CLI = path.join(REPO, "packages", "cli", "dist", "cli.js");
const CONFIG_EMPTY = path.join(WORK, "config-empty");
const CONFIG_SESSIONS = path.join(WORK, "config-sessions");
const CORPUS = path.join(WORK, "corpus");

const RUNTIMES = {
  go: (args) => [GO_CLI, ...args],
  ts: (args) => [process.execPath, TS_CLI, ...args],
};
const prompt = (model, extra = []) => [
  ...["--provider", "mock", "--model", model, "--no-panel", "--no-save", "--yolo"],
  ...extra,
  ...["--prompt", "hi"],
];

// n: measured runs. mock: talks to the mock provider. gaps: labels of the tool rounds, in the order
// the mock cycles through them (time in the runtime between a response and the next request).
const SCENARIOS = [
  { name: "help", desc: "--help (cold start)", args: ["--help"], n: 30, config: CONFIG_EMPTY },
  {
    name: "sessions-list",
    desc: "sessions list --all, 301 sessions",
    args: ["sessions", "list", "--all"],
    n: 20,
    config: CONFIG_SESSIONS,
  },
  { name: "turn-min", desc: "--prompt, 1 turn, 1 token", args: prompt("bench-0-1"), n: 20, mock: true },
  { name: "stream-20k", desc: "--prompt, 20k streamed deltas", args: prompt("bench-0-20000"), n: 10, mock: true },
  { name: "stream-100k", desc: "--prompt, 100k streamed deltas", args: prompt("bench-0-100000"), n: 6, mock: true },
  {
    name: "tools-30",
    desc: "--prompt, 30 tool rounds (read_file / grep / list_dir)",
    args: prompt("bench-30-1"),
    n: 8,
    mock: true,
    gaps: ["read_file", "grep packages *.ts", "list_dir"],
  },
  {
    name: "grep-corpus",
    desc: "--prompt, 3 greps over the corpus",
    args: prompt("benchg-3-1", ["--cwd", CORPUS]),
    n: 6,
    mock: true,
    gaps: ["grep corpus"],
    needsCorpus: true,
  },
  {
    name: "resume-2000",
    desc: "--resume 2000-message session (3.9 MB) + 1 turn",
    args: ["--resume", BIG_SESSION_ID, ...prompt("bench-0-1")],
    n: 10,
    mock: true,
    config: CONFIG_SESSIONS,
  },
  { name: "web", desc: "--web: time to URL, idle memory", web: true, n: 5 },
];

const wanted = positionals.flatMap((p) => p.split(",")).filter(Boolean);
const unknown = wanted.filter((w) => !SCENARIOS.some((s) => s.name === w));
if (unknown.length) {
  console.error(`unknown scenario(s): ${unknown.join(", ")}; known: ${SCENARIOS.map((s) => s.name).join(", ")}`);
  process.exit(2);
}
const scenarios = SCENARIOS.filter((s) => !wanted.length || wanted.includes(s.name));
const runtimes = Object.keys(RUNTIMES).filter((r) => !opts.runtime || r === opts.runtime);
if (!runtimes.length) {
  console.error(`--runtime must be one of: ${Object.keys(RUNTIMES).join(", ")}`);
  process.exit(2);
}
const runsFor = (sc) => (opts.quick ? Math.max(3, Math.ceil(sc.n / 4)) : sc.n);
const WARMUP = opts.quick ? 1 : 2;

const median = (xs) => {
  if (!xs.length) return Number.NaN;
  const s = [...xs].sort((a, b) => a - b);
  const m = Math.floor(s.length / 2);
  return s.length % 2 ? s[m] : (s[m - 1] + s[m]) / 2;
};
const p90 = (xs) => [...xs].sort((a, b) => a - b)[Math.min(xs.length - 1, Math.floor(xs.length * 0.9))];
const log = (msg) => console.error(msg);

// ---- setup ------------------------------------------------------------------------------------

function build() {
  mkdirSync(BIN, { recursive: true });
  log(`building Go CLI and pmeasure into ${BIN}`);
  execFileSync("go", ["build", "-o", GO_CLI, "./cmd/albiagent"], { cwd: RUNTIME, stdio: "inherit" });
  execFileSync("go", ["build", "-o", PMEASURE, "./scripts/bench/pmeasure"], { cwd: RUNTIME, stdio: "inherit" });
}

function startMock() {
  const child = spawn(process.execPath, [path.join(HERE, "mock-openai.mjs"), "0"], {
    stdio: ["ignore", "pipe", "inherit"],
  });
  return new Promise((resolve, reject) => {
    child.once("exit", (code) => reject(new Error(`mock provider exited (${code})`)));
    createInterface({ input: child.stdout }).once("line", (line) => resolve({ child, port: Number(line) }));
  });
}

function request(url, method = "GET") {
  return new Promise((resolve, reject) => {
    http
      .request(url, { method, agent: false }, (res) => {
        let body = "";
        res.setEncoding("utf8");
        res.on("data", (d) => {
          body += d;
        });
        res.on("end", () => resolve(body));
      })
      .on("error", reject)
      .end();
  });
}

function versionOf(cmd, args) {
  try {
    return execFileSync(cmd, args, { encoding: "utf8" }).trim();
  } catch {
    return "unknown";
  }
}

// ---- measuring --------------------------------------------------------------------------------

function pmeasure(sc, cmd) {
  const out = execFileSync(PMEASURE, ["-n", String(runsFor(sc)), "-warmup", String(WARMUP), "--", ...cmd], {
    cwd: REPO,
    env: { ...process.env, ...configEnv(sc.config ?? CONFIG_EMPTY).env },
    encoding: "utf8",
    maxBuffer: 64 << 20,
  });
  return out
    .trim()
    .split("\n")
    .map((l) => JSON.parse(l));
}

/** Splits the mock's request log into runs: a run starts at a request without tool results. */
function mockRuns(entries) {
  const runs = [];
  for (const e of entries) {
    if (e.toolMsgs === 0 || !runs.length) runs.push([]);
    runs.at(-1).push(e);
  }
  return runs.slice(WARMUP);
}

async function runCli(sc, rt, mockURL) {
  if (sc.mock) await request(`${mockURL}/reset`, "POST");
  const runs = pmeasure(sc, RUNTIMES[rt](sc.args));
  const row = {
    scenario: sc.name,
    runtime: rt,
    runs: runs.length,
    failed: runs.filter((r) => r.exit !== 0).length,
    wallMs: median(runs.map((r) => r.wallMs)),
    wallP90Ms: p90(runs.map((r) => r.wallMs)),
    cpuMs: median(runs.map((r) => r.userMs + r.kernelMs)),
    peakRssMB: median(runs.map((r) => r.peakRssMB)),
    peakCommitMB: median(runs.map((r) => r.peakCommitMB)),
    processes: median(runs.map((r) => r.processes)),
  };
  if (sc.mock) {
    const groups = mockRuns(JSON.parse(await request(`${mockURL}/stats`)));
    row.requests = median(groups.map((g) => g.length));
    row.requestBytes = median(groups.map((g) => g.reduce((sum, e) => sum + e.bytes, 0)));
    if (sc.gaps) {
      row.gapsMs = {};
      sc.gaps.forEach((label, k) => {
        const xs = [];
        for (const g of groups) {
          for (let i = k; i + 1 < g.length; i += sc.gaps.length) xs.push(g[i + 1].arrived - g[i].finished);
        }
        row.gapsMs[label] = median(xs);
      });
    }
  }
  return row;
}

function rssMB(pid) {
  if (process.platform === "win32") {
    const ps = `(Get-Process -Id ${pid}).WorkingSet64`;
    return Number(execFileSync("powershell", ["-NoProfile", "-Command", ps], { encoding: "utf8" })) / 2 ** 20;
  }
  return Number(execFileSync("ps", ["-o", "rss=", "-p", String(pid)], { encoding: "utf8" })) / 1024;
}

function startWeb(rt) {
  const [cmd, ...args] = RUNTIMES[rt](["--web"]);
  const t0 = performance.now();
  const child = spawn(cmd, args, {
    cwd: REPO,
    env: { ...process.env, ...configEnv(CONFIG_EMPTY).env },
    stdio: ["ignore", "pipe", "pipe"],
  });
  return new Promise((resolve, reject) => {
    let out = "";
    const onData = (d) => {
      out += d;
      if (/http:\/\/127\.0\.0\.1:\d+\/\?token=/.test(out)) resolve({ child, readyMs: performance.now() - t0 });
    };
    child.stdout.on("data", onData);
    child.stderr.on("data", onData);
    child.once("exit", (code) => reject(new Error(`${rt} --web exited (${code}): ${out}`)));
  });
}

async function stopWeb(child) {
  const exited = new Promise((resolve) => child.once("exit", resolve));
  child.kill();
  await exited;
}

async function runWeb(sc, rt) {
  const ready = [];
  for (let i = -WARMUP; i < runsFor(sc); i++) {
    const { child, readyMs } = await startWeb(rt);
    if (i >= 0) ready.push(readyMs);
    await stopWeb(child);
  }
  const { child } = await startWeb(rt);
  await new Promise((r) => setTimeout(r, 1500));
  const idleRssMB = rssMB(child.pid);
  await stopWeb(child);
  return { scenario: sc.name, runtime: rt, runs: ready.length, wallMs: median(ready), idleRssMB };
}

// ---- report -----------------------------------------------------------------------------------

const fmt = (v, digits = 1) => (v === undefined || Number.isNaN(v) ? "—" : v.toFixed(digits));

function report(results) {
  const by = (sc, rt) => results.find((r) => r.scenario === sc.name && r.runtime === rt);
  const head = ["scenario", ...runtimes.flatMap((rt) => [`${rt} wall ms`, `${rt} cpu ms`, `${rt} peak MB`])];
  if (runtimes.length === 2) head.push("ts / go");
  const lines = [`| ${head.join(" | ")} |`, `|${head.map(() => "---").join("|")}|`];
  const notes = [];
  for (const sc of scenarios) {
    const cells = [sc.name];
    for (const rt of runtimes) {
      const r = by(sc, rt);
      const procs = r?.processes > 1 ? ` (${r.processes} procs)` : "";
      const failed = r?.failed ? ` FAILED ${r.failed}/${r.runs}` : "";
      cells.push(`${fmt(r?.wallMs)}${failed}`, fmt(r?.cpuMs, 0), `${fmt(r?.peakRssMB ?? r?.idleRssMB)}${procs}`);
      if (r?.gapsMs) {
        const gaps = Object.entries(r.gapsMs).map(([k, v]) => `${k} ${fmt(v)} ms`);
        notes.push(`- ${sc.name} / ${rt}: time per tool round in the runtime: ${gaps.join(", ")}`);
      }
    }
    if (runtimes.length === 2) {
      const ratio = by(sc, "ts")?.wallMs / by(sc, "go")?.wallMs;
      cells.push(Number.isFinite(ratio) ? `${ratio.toFixed(2)}×` : "—");
    }
    lines.push(`| ${cells.join(" | ")} |`);
  }
  console.log(lines.join("\n"));
  if (notes.length) console.log(`\n${notes.join("\n")}`);
  console.log("\nwall: median; cpu: user + kernel; peak MB: peak RSS / working set (web: idle RSS after start).");
}

// ---- main -------------------------------------------------------------------------------------

if (!opts["skip-build"]) build();
if (!existsSync(GO_CLI) || !existsSync(PMEASURE)) throw new Error(`missing ${BIN}; run without --skip-build`);
if (runtimes.includes("ts") && !existsSync(TS_CLI)) throw new Error(`missing ${TS_CLI}; run pnpm build first`);

const mock = await startMock();
const mockURL = `http://127.0.0.1:${mock.port}`;
const results = [];
try {
  for (const config of [CONFIG_EMPTY, CONFIG_SESSIONS]) {
    rmSync(config, { recursive: true, force: true });
    writeProviders(configEnv(config).dir, mock.port);
  }
  if (scenarios.some((s) => s.config === CONFIG_SESSIONS)) {
    writeSessions(path.join(configEnv(CONFIG_SESSIONS).dir, "sessions"), REPO);
  }
  if (scenarios.some((s) => s.needsCorpus)) {
    log(`grep corpus: ${buildCorpus(REPO, CORPUS)} files in ${CORPUS}`);
  }

  for (const sc of scenarios) {
    for (const rt of runtimes) {
      const row = sc.web ? await runWeb(sc, rt) : await runCli(sc, rt, mockURL);
      results.push(row);
      log(
        `${sc.name.padEnd(14)} ${rt}  ${fmt(row.wallMs)} ms${row.failed ? `  FAILED ${row.failed}/${row.runs}` : ""}`,
      );
    }
  }
} finally {
  mock.child.kill();
}

report(results);
const file = path.join(WORK, `results-${new Date().toISOString().replace(/[:.]/g, "-")}.json`);
const environment = {
  platform: `${process.platform} ${os.release()} ${process.arch}`,
  cpus: `${os.cpus().length} × ${os.cpus()[0]?.model ?? "?"}`,
  node: process.version,
  go: versionOf("go", ["version"]),
  commit: versionOf("git", ["-C", REPO, "rev-parse", "--short", "HEAD"]),
  quick: opts.quick,
};
writeFileSync(file, `${JSON.stringify({ environment, results }, null, 2)}\n`);
log(`\nresults: ${file}`);
