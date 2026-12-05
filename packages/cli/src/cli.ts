#!/usr/bin/env node
import { existsSync } from "node:fs";
import path from "node:path";
import { parseArgs } from "node:util";
import { builtinTools, type Risk } from "@albiagent/core";
import {
  defaultArtifactsDir,
  defaultMcpConfigFile,
  defaultSkillsDir,
  ManagerError,
  resumeChoice,
  SessionManager,
  startPanelServer,
} from "@albiagent/server";
import { FileArtifactStore, type LoadedSession, SessionStore, StoreError, sameDir } from "@albiagent/store";
import { runTui, type TuiController } from "@albiagent/tui";
import {
  createVaultRegistry,
  ProviderConfigStore,
  providerProblem,
  registerVaultProviders,
  SecretManager,
  VaultError,
  VaultSecretResolver,
  VaultStore,
} from "@albiagent/vault";
import { processKeysIO, runKeysCommand } from "./keys.js";
import { resolveCliMode, vaultNeededAtStart } from "./mode.js";
import { chooseSession, defaultSessionsDir, runSessionsCommand } from "./sessions.js";
import { CancelledError, promptHidden } from "./tty.js";

const DEFAULT_PROVIDER = "anthropic";

const HELP = `albiagent — provider-neutral coding agent

Usage: albiagent [options]
       albiagent keys [status | set <provider> | clear <provider>]   (see albiagent keys --help)
       albiagent sessions [list | delete <id>]                      (see albiagent sessions --help)
  In an interactive terminal (TTY), starts the terminal UI (TUI) by default.
  With --web (or when not a TTY), starts the kernel and prints the URL of the GUI panel.
  API keys live in an encrypted vault in your user config dir; custom provider endpoints
  live in providers.json beside it. Manage both under "API Keys" in the panel or with
  \`albiagent keys\`. Environment variables are not read for credentials.
  Conversations are saved there too (never inside a workspace).

  -p, --provider <id>   anthropic | openai | <custom> (default: anthropic, or the resumed session's)
  -m, --model <id>      model id                      (default: provider default, or the resumed session's)
      --cwd <dir>       workspace root                (default: current dir)
      --tui             start the interactive terminal UI (requires a TTY)
      --web             start the browser GUI panel server instead of the TUI
      --port <n>        panel port (with --web)       (default: random free port)
      --no-panel        with --prompt: do not start the panel server
      --yolo            auto-approve write + exec tools (use with care)
      --prompt <text>   run one prompt headlessly, print the result, exit
  -c, --continue        continue the latest saved session of this workspace
      --resume <id>     continue a saved session (ids: albiagent sessions)
      --no-save         do not save this conversation (it can still continue a saved one without changing it)
  -h, --help
`;

if (process.argv[2] === "keys") {
  process.exit(await runKeysCommand(process.argv.slice(3), processKeysIO()));
}

if (process.argv[2] === "sessions") {
  const io = { stdout: (t: string) => process.stdout.write(t), stderr: (t: string) => process.stderr.write(t) };
  process.exit(
    await runSessionsCommand(process.argv.slice(3), io, new SessionStore(defaultSessionsDir()), process.cwd()),
  );
}

const { values } = parseArgs({
  options: {
    provider: { type: "string", short: "p" },
    model: { type: "string", short: "m" },
    cwd: { type: "string" },
    tui: { type: "boolean", default: false },
    web: { type: "boolean", default: false },
    port: { type: "string" },
    "no-panel": { type: "boolean", default: false },
    yolo: { type: "boolean", default: false },
    prompt: { type: "string" },
    continue: { type: "boolean", short: "c", default: false },
    resume: { type: "string" },
    "no-save": { type: "boolean", default: false },
    help: { type: "boolean", short: "h", default: false },
  },
});

function fail(message: string, code = 1): never {
  process.stderr.write(`albiagent: ${message}\n`);
  process.exit(code);
}

if (values.help) {
  process.stdout.write(HELP);
  process.exit(0);
}
if (values.continue && values.resume !== undefined) {
  fail("--continue and --resume cannot be used together", 2);
}

const modeResult = resolveCliMode(
  {
    prompt: values.prompt,
    tui: values.tui,
    web: values.web,
    noPanel: values["no-panel"],
    port: values.port,
  },
  Boolean(process.stdin.isTTY && process.stdout.isTTY),
);
if (!modeResult.ok) fail(modeResult.message, 2);
const mode = modeResult.mode;

const initialNotices: string[] = [];
let tuiController: TuiController | undefined;
function note(message: string): void {
  if (mode === "tui") {
    if (tuiController) tuiController.pushNotice(message);
    else initialNotices.push(message);
    return;
  }
  process.stderr.write(`albiagent: ${message}\n`);
}

const autoApprove: Risk[] = values.yolo ? ["read", "write", "exec"] : ["read"];
const cwd = path.resolve(values.cwd ?? process.cwd());

// Credentials come only from the vault; endpoint definitions come from providers.json.
// Missing keys become placeholder providers, so the panel can still start and be used to add them.
// The vault is opened without asking the OS credential store yet (a process spawn: PowerShell on
// Windows); see vaultNeededAtStart below for when that happens.
const [vault, config] = await Promise.all([VaultStore.open({ deferKeychain: true }), ProviderConfigStore.open()]);
const registry = createVaultRegistry(vault, {}, config);
process.once("exit", () => vault.lock());

// Saved conversations live beside the vault. `--continue` / `--resume` pick one to carry on.
const store = new SessionStore(defaultSessionsDir());
let resumed: LoadedSession | undefined;
try {
  const choice = await chooseSession(store, { continueLast: values.continue, id: values.resume, cwd });
  resumed = choice.loaded;
  if (choice.note) note(choice.note);
} catch (err) {
  // StoreError messages are written for users; anything else may carry paths.
  fail(err instanceof StoreError ? err.message : "could not read the saved sessions");
}
if (resumed) {
  if (resumed.skipped > 0) note(`${resumed.skipped} unreadable line(s) in the saved session were skipped`);
  if (!sameDir(resumed.meta.cwd, cwd)) {
    note(`that session ran in ${resumed.meta.cwd}; tools now work in ${cwd} (change it with --cwd)`);
  }
}

// An explicit --provider and --model win; otherwise a resumed session goes back to the provider it used,
// and to its model only if it had chosen one of its own (see resumeChoice).
let providerId = values.provider ?? DEFAULT_PROVIDER;
let modelId = values.model;
if (resumed) {
  const choice = resumeChoice(resumed.meta, registry, DEFAULT_PROVIDER, {
    provider: values.provider,
    model: values.model,
  });
  providerId = choice.provider;
  modelId = choice.model;
  if (choice.note) note(choice.note);
}

const def = config.get(providerId);
if (!def) {
  const extra = config.error ? ` (${config.error})` : "";
  fail(`unknown provider "${providerId}". Available: ${config.ids().join(", ")}${extra}`);
}

// Unlock an os-keychain vault now if this run needs its keys from the start; the registry was built
// without them. Otherwise whatever needs the vault later finishes opening it on first use: the
// panel's /secrets routes, tool secrets, and subagents that name a provider.
if (vaultNeededAtStart(mode, vault, def.auth)) {
  await vault.ready();
  registerVaultProviders(registry, vault, {}, config);
}

if (values.prompt !== undefined) {
  if (def.auth !== "none" && vault.state === "locked" && vault.protection === "passphrase") {
    if (!process.stdin.isTTY) {
      fail(
        "the vault is locked and stdin is not a terminal; run albiagent without --prompt and unlock it in the panel",
      );
    }
    try {
      await vault.unlock(await promptHidden("Vault passphrase: "));
    } catch (err) {
      if (err instanceof CancelledError) fail("cancelled", 130);
      fail(err instanceof VaultError ? err.message : "could not unlock the vault");
    }
    registerVaultProviders(registry, vault, {}, config);
  }
  // The same check the registry makes, so a provider that passes it doesn't fail its first turn.
  const problem = providerProblem(vault, def);
  if (problem) fail(problem.message);
}

// The sessions of this run live in a manager: the first one is started or brought back here, and
// the panel can start and open more. Every message is saved as it happens (unless --no-save); a failed
// write is reported once and never interrupts the conversation.
let reportedSaveError = false;
const manager = new SessionManager({
  registry,
  tools: builtinTools,
  autoApprove,
  store,
  artifacts: new FileArtifactStore(defaultArtifactsDir()),
  skillsDir: defaultSkillsDir(),
  mcpConfigFile: defaultMcpConfigFile(),
  secrets: new VaultSecretResolver(vault),
  onPackError: (id, err) => note(`could not load ${id} (${err.message})`),
  save: !values["no-save"],
  provider: providerId,
  cwd,
  onSaveError: (err) => {
    if (reportedSaveError) return;
    reportedSaveError = true;
    note(`could not save the conversation (${err.message}); it continues unsaved`);
  },
});
let managed: Awaited<ReturnType<SessionManager["create"]>>;
try {
  managed = resumed
    ? await manager.open(resumed.meta.id, { cwd, provider: providerId, model: modelId })
    : await manager.create({ cwd, provider: providerId, model: modelId });
} catch (err) {
  fail(err instanceof ManagerError ? err.message : err instanceof Error ? err.message : String(err));
}
const session = managed.session;

// Every session follows the vault: a key saved in the panel reaches all of them.
const secrets = new SecretManager({ vault, registry, config });
manager.each((s) => secrets.track(s));

if (mode === "tui") {
  const stopSignal = () => tuiController?.close();
  process.once("SIGINT", stopSignal);
  process.once("SIGTERM", stopSignal);
  try {
    await runTui({
      manager,
      secrets,
      initialSessionId: managed.id,
      initialNotices,
      onReady: (controller) => {
        tuiController = controller;
      },
    });
  } finally {
    process.off("SIGINT", stopSignal);
    process.off("SIGTERM", stopSignal);
    await manager.dispose();
    secrets.dispose();
    vault.lock();
  }
  process.exit(0);
}

// The published package carries its own copy of the built panel (scripts/bundle-panel.mjs adds it while
// packing). In the repo there is none, and the server falls back to the sibling @albiagent/panel build.
const bundledPanel = new URL("../panel/", import.meta.url);
const publicDir = existsSync(new URL("index.html", bundledPanel)) ? bundledPanel : undefined;
const panel =
  mode === "web" || !values["no-panel"]
    ? await startPanelServer(manager, { port: values.port ? Number(values.port) : 0, publicDir, secrets })
    : undefined;

if (mode === "prompt") {
  // Headless: stream to stdout, deny anything that needs approval.
  session.on((e) => {
    if (e.type === "text_delta") process.stdout.write(e.text);
    else if (e.type === "tool_call") process.stderr.write(`\n[tool] ${e.name} ${JSON.stringify(e.input)}\n`);
    else if (e.type === "approval_request") session.approve(e.id, false);
    else if (e.type === "error") process.stderr.write(`\n[error] ${e.message}\n`);
  });
  await session.send(values.prompt as string);
  process.stdout.write("\n");
  await panel?.close();
  await manager.dispose();
  secrets.dispose();
  process.exit(0);
}

// Serve mode: the kernel keeps running; the GUI panel is the interface. What sessions do is told on
// stderr, each line with the folder it happened in once there is more than one.
if (!panel) fail("internal error: panel server was not started");
manager.each((s) => {
  const where = () => (manager.sessions().length > 1 ? ` [${path.basename(s.cwd)}]` : "");
  return s.on((e) => {
    if (e.type === "tool_call") process.stderr.write(`[tool]${where()} ${e.name}\n`);
    else if (e.type === "approval_request")
      process.stderr.write(`[approval needed]${where()} ${e.name} (${e.risk}) — answer it in the panel\n`);
    else if (e.type === "error") process.stderr.write(`[error]${where()} ${e.message}\n`);
  });
});
const vaultLine = (() => {
  if (vault.error) return `Vault: ${vault.error}`;
  const activeDef = config.get(session.providerId);
  if (activeDef?.auth === "none" && vault.state !== "unlocked") {
    const state = vault.keychainPending && vault.state === "locked" ? "not opened yet" : vault.state;
    return `Vault: ${state} (${session.providerId} requires no API key)`;
  }
  if (vault.state === "uninitialized") return `Vault: empty — add API keys under "API Keys" in the panel`;
  if (vault.state === "locked") return `Vault: locked — unlock it under "API Keys" in the panel`;
  const problem = activeDef && providerProblem(vault, activeDef);
  if (problem?.cause === "base-url") return `Vault: ${problem.message}`;
  if (problem) return `Vault: no ${session.providerId} key — add it in the panel`;
  return `Vault: unlocked (${vault.protection})`;
})();
const configLine = config.error ? `Providers: ${config.error}\n` : "";
const sessionLine = (() => {
  if (values["no-save"]) return "Session: not saved (--no-save)";
  if (resumed) return `Session: ${managed.id} (continued, ${resumed.meta.messageCount} messages so far)`;
  return `Session: ${managed.id} (saved from your first message)`;
})();
process.stdout.write(
  `Albiagent kernel running (${session.providerId} · ${session.model})\n${vaultLine}\n${configLine}${sessionLine}\nGUI panel: ${panel.url}\nPress Ctrl+C to stop.\n`,
);
await new Promise<void>((resolve) => {
  process.once("SIGINT", resolve);
  process.once("SIGTERM", resolve);
});
await panel.close();
await manager.dispose();
secrets.dispose();
process.exit(0);
