import assert from "node:assert/strict";
import { mkdtemp, readdir, readFile, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { builtinTools, createSubagentPack, ScriptedProvider, Session } from "@albiagent/core";
import { newKdf, parseEnvelope, seal, unseal } from "../dist/crypto.js";
import {
  createVaultRegistry,
  DpapiProtector,
  MemoryKeyProtector,
  maskApiKey,
  ProviderConfigStore,
  redactError,
  SecretManager,
  UnconfiguredProvider,
  VaultError,
  VaultSecretResolver,
  VaultStore,
} from "../dist/index.js";

const KEY = "sk-ant-test-0123456789abcdefWXYZ";
const PASS = "correct horse battery staple";

async function tempDir() {
  return mkdtemp(path.join(tmpdir(), "albiagent-vault-"));
}

async function withDir(fn) {
  const dir = await tempDir();
  try {
    await fn(dir);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

const isVaultError = (code) => (err) => err instanceof VaultError && err.code === code;

test("passphrase vault: round trip, lock, wrong passphrase", () =>
  withDir(async (dir) => {
    const store = await VaultStore.open({ dir, protector: null });
    assert.equal(store.state, "uninitialized");
    assert.equal(store.protection, "passphrase");
    await store.initialize(PASS);
    await store.updateProvider("anthropic", { apiKey: KEY, model: "claude-x" });
    assert.equal(store.read().providers.anthropic.apiKey, KEY);

    const again = await VaultStore.open({ dir, protector: null });
    assert.equal(again.state, "locked");
    await assert.rejects(again.unlock("wrong passphrase!"), isVaultError("bad_key"));
    assert.equal(again.state, "locked");
    await again.unlock(PASS);
    assert.deepEqual(again.read().providers.anthropic, { apiKey: KEY, model: "claude-x" });

    again.lock();
    assert.equal(again.state, "locked");
    assert.throws(() => again.read(), isVaultError("locked"));
  }));

test("os-keychain vault reopens unlocked; a missing master key leaves it locked with an error", () =>
  withDir(async (dir) => {
    const protector = new MemoryKeyProtector();
    const store = await VaultStore.open({ dir, protector });
    assert.equal(store.protection, "os-keychain");
    await store.initialize();
    await store.updateProvider("openai", { apiKey: KEY });

    const again = await VaultStore.open({ dir, protector });
    assert.equal(again.state, "unlocked");
    assert.equal(again.read().providers.openai.apiKey, KEY);

    const elsewhere = await VaultStore.open({ dir, protector: new MemoryKeyProtector() });
    assert.equal(elsewhere.state, "locked");
    assert.match(elsewhere.error, /master key is missing/);
  }));

test("without an OS credential store the vault falls back to passphrase mode", () =>
  withDir(async (dir) => {
    const store = await VaultStore.open({ dir, protector: new MemoryKeyProtector(false) });
    assert.equal(store.protection, "passphrase");
    await assert.rejects(store.initialize(), isVaultError("unavailable"));
    await assert.rejects(store.initialize("short"), isVaultError("invalid"));
    await store.initialize(PASS);
    assert.equal(store.state, "unlocked");
  }));

test("the file on disk holds no plaintext, and writes leave no temp files", () =>
  withDir(async (dir) => {
    const store = await VaultStore.open({ dir, protector: new MemoryKeyProtector() });
    await store.initialize();
    await store.updateProvider("anthropic", { apiKey: KEY, baseURL: "https://proxy.example/v1" });
    const text = await readFile(store.file, "utf8");
    assert.ok(!text.includes(KEY));
    assert.ok(!text.includes("proxy.example"));
    assert.deepEqual(await readdir(dir), ["vault.enc.json"]);
    if (process.platform !== "win32") {
      assert.equal((await stat(store.file)).mode & 0o777, 0o600);
      assert.equal((await stat(dir)).mode & 0o777, 0o700);
    }
  }));

test("every write uses a fresh IV", () =>
  withDir(async (dir) => {
    const store = await VaultStore.open({ dir, protector: new MemoryKeyProtector() });
    await store.initialize();
    const iv1 = JSON.parse(await readFile(store.file, "utf8")).iv;
    await store.updateProvider("openai", { model: "m" });
    const iv2 = JSON.parse(await readFile(store.file, "utf8")).iv;
    assert.notEqual(iv1, iv2);
  }));

test("tampering with the ciphertext or the header fails authentication", () => {
  const key = Buffer.alloc(32, 7);
  const kdf = newKdf("os-keychain");
  const env = seal(key, kdf, Buffer.from("secret payload"));
  assert.equal(unseal(key, env).toString(), "secret payload");

  const ct = Buffer.from(env.ciphertext, "base64");
  ct[0] ^= 1;
  assert.throws(() => unseal(key, { ...env, ciphertext: ct.toString("base64") }), isVaultError("bad_key"));
  // Same key, different header: only the AAD can catch this.
  assert.throws(() => unseal(key, { ...env, kdf: newKdf("os-keychain") }), isVaultError("bad_key"));
  assert.throws(
    () => unseal(key, { ...env, kdf: { ...newKdf("passphrase"), salt: kdf.salt } }),
    isVaultError("bad_key"),
  );
});

test("a tampered file is rejected before any key derivation", () =>
  withDir(async (dir) => {
    const store = await VaultStore.open({ dir, protector: null });
    await store.initialize(PASS);
    const env = JSON.parse(await readFile(store.file, "utf8"));
    assert.throws(
      () => parseEnvelope(JSON.stringify({ ...env, kdf: { ...env.kdf, scrypt: { N: 2 ** 30, r: 8, p: 1 } } })),
      isVaultError("corrupt"),
    );
    assert.throws(() => parseEnvelope(JSON.stringify({ ...env, version: 2 })), isVaultError("corrupt"));

    await writeFile(store.file, "not json");
    const broken = await VaultStore.open({ dir, protector: null });
    assert.equal(broken.state, "locked");
    assert.equal(broken.protection, "unknown");
    assert.ok(broken.error.includes(store.file));
    await assert.rejects(broken.unlock(PASS), isVaultError("corrupt"));
    await assert.rejects(broken.initialize(PASS), isVaultError("invalid"));
  }));

test("updates validate input and serialize", () =>
  withDir(async (dir) => {
    const protector = new MemoryKeyProtector();
    const store = await VaultStore.open({ dir, protector });
    await store.initialize();
    await assert.rejects(store.updateProvider("anthropic", { baseURL: "ftp://x" }), isVaultError("invalid"));
    await assert.rejects(store.updateProvider("anthropic", { baseURL: "https://u:p@x" }), isVaultError("invalid"));
    await assert.rejects(store.updateProvider("anthropic", { apiKey: "sk with space" }), isVaultError("invalid"));
    await assert.rejects(store.updateProvider("Bad ID", { apiKey: KEY }), isVaultError("invalid"));
    await assert.rejects(store.updateProvider("../escape", { apiKey: KEY }), isVaultError("invalid"));

    await Promise.all([
      store.updateProvider("anthropic", { apiKey: KEY }),
      store.updateProvider("openai", { apiKey: `${KEY}-o` }),
      store.updateProvider("deepseek", { apiKey: `${KEY}-d` }),
      store.updateProvider("anthropic", { model: "m1" }),
    ]);
    // Reopen from disk: no update was lost to a concurrent write.
    const read = (await VaultStore.open({ dir, protector })).read();
    assert.deepEqual(read.providers.anthropic, { apiKey: KEY, model: "m1" });
    assert.equal(read.providers.openai.apiKey, `${KEY}-o`);
    assert.equal(read.providers.deepseek.apiKey, `${KEY}-d`);

    await store.deleteProvider("deepseek");
    assert.equal(store.read().providers.deepseek, undefined);

    await store.updateProvider("anthropic", { clearApiKey: true, model: "" });
    assert.equal(store.read().providers.anthropic, undefined);
  }));

test("maskApiKey only ever shows a few characters", () => {
  assert.equal(maskApiKey(undefined), null);
  assert.equal(maskApiKey(""), null);
  assert.equal(maskApiKey("short"), "••••");
  assert.equal(maskApiKey("123456789012345"), "••••");
  assert.equal(maskApiKey("sk-proj-abcdefgh1234a1b2"), "sk-••••a1b2");
});

test("redactError removes the key from error messages", () => {
  const err = redactError(new Error(`401 invalid x-api-key ${KEY}`), KEY);
  assert.ok(!err.message.includes(KEY));
  assert.match(err.message, /sk-••••WXYZ/);
  const untouched = new Error("plain");
  assert.equal(redactError(untouched, KEY), untouched);
});

test("the vault registry never falls back to API keys in the environment", () =>
  withDir(async (dir) => {
    const saved = { a: process.env.ANTHROPIC_API_KEY, o: process.env.OPENAI_API_KEY };
    process.env.ANTHROPIC_API_KEY = "sk-env-anthropic-should-not-be-used";
    process.env.OPENAI_API_KEY = "sk-env-openai-should-not-be-used";
    try {
      const store = await VaultStore.open({ dir, protector: new MemoryKeyProtector() });
      const registry = createVaultRegistry(store);
      for (const id of ["anthropic", "openai"]) {
        const provider = registry.get(id);
        assert.ok(provider instanceof UnconfiguredProvider);
        await assert.rejects(
          provider.runTurn({}, () => {}),
          /not configured in the Albiagent vault/,
        );
      }
    } finally {
      if (saved.a === undefined) delete process.env.ANTHROPIC_API_KEY;
      else process.env.ANTHROPIC_API_KEY = saved.a;
      if (saved.o === undefined) delete process.env.OPENAI_API_KEY;
      else process.env.OPENAI_API_KEY = saved.o;
    }
  }));

test("a locked vault yields placeholder providers that say so", () =>
  withDir(async (dir) => {
    const store = await VaultStore.open({ dir, protector: null });
    await store.initialize(PASS);
    await store.updateProvider("openai", { apiKey: KEY });
    store.lock();
    const provider = createVaultRegistry(store).get("openai");
    await assert.rejects(
      provider.runTurn({}, () => {}),
      /vault is locked/,
    );
  }));

test("SecretManager rebuilds providers and refreshes the session, deferring while a turn runs", () =>
  withDir(async (dir) => {
    const built = [];
    let gate = null;
    const factories = {
      anthropic: (config) => {
        built.push(config);
        return {
          id: "anthropic",
          defaultModel: config.model ?? "claude-default",
          async runTurn() {
            if (gate) await gate;
            return {
              message: { role: "assistant", content: [{ type: "text", text: "ok" }] },
              stopReason: "end_turn",
              usage: { inputTokens: 0, outputTokens: 0 },
            };
          },
        };
      },
    };
    const vault = await VaultStore.open({ dir, protector: new MemoryKeyProtector() });
    const registry = createVaultRegistry(vault, factories);
    const cwd = await tempDir();
    const session = new Session({ providers: registry, provider: "anthropic", tools: builtinTools, cwd });
    const manager = new SecretManager({ vault, registry, session, factories });
    let changes = 0;
    manager.onChange(() => changes++);

    const status = await manager.setProvider({ provider: "anthropic", apiKey: KEY, model: "claude-custom" });
    assert.equal(status.state, "unlocked");
    assert.equal(status.protection, "os-keychain");
    assert.deepEqual(status.providerOrder, ["anthropic", "openai"]);
    assert.equal(status.providers.anthropic.hasKey, true);
    assert.equal(status.providers.anthropic.configured, true);
    assert.equal(status.providers.anthropic.keyHint, "sk-••••WXYZ");
    assert.equal(status.providers.anthropic.model, "claude-custom");
    assert.equal(status.providers.anthropic.builtin, true);
    assert.equal(status.providers.anthropic.api, "anthropic-messages");
    assert.equal(status.providers.anthropic.auth, "api-key");
    assert.ok(!JSON.stringify(status).includes(KEY));
    assert.equal(session.model, "claude-custom");
    assert.equal(changes, 1);

    await session.send("hi");
    assert.equal(built.length, 1);
    assert.equal(built[0].apiKey, KEY);
    assert.equal(built[0].baseURL, "https://api.anthropic.com");

    // A change during a turn is applied once the turn ends.
    let release;
    gate = new Promise((r) => {
      release = r;
    });
    const turn = session.send("again");
    const during = await manager.setProvider({ provider: "anthropic", model: "later" });
    assert.equal(during.refreshPending, true);
    assert.equal(session.model, "claude-custom");
    release();
    await turn;
    assert.equal(manager.status().refreshPending, false);
    assert.equal(session.model, "later");
    assert.equal(changes, 3); // the save, then the deferred refresh

    await assert.rejects(manager.setProvider({ provider: "nope" }), isVaultError("invalid"));
    await assert.rejects(manager.lock(), isVaultError("invalid"));
    manager.dispose();
    await rm(cwd, { recursive: true, force: true });
  }));

test("SecretManager: passphrase vault is created and unlocked through unlock()", () =>
  withDir(async (dir) => {
    const vault = await VaultStore.open({ dir, protector: new MemoryKeyProtector(false) });
    const registry = createVaultRegistry(vault);
    const manager = new SecretManager({ vault, registry });
    await assert.rejects(manager.setProvider({ provider: "openai", apiKey: KEY }), isVaultError("unavailable"));
    await manager.unlock({ passphrase: PASS });
    await manager.setProvider({ provider: "openai", apiKey: KEY });
    assert.ok(!(registry.get("openai") instanceof UnconfiguredProvider));
    const locked = await manager.lock();
    assert.equal(locked.state, "locked");
    assert.equal(locked.providers.openai.hasKey, false);
    assert.ok(registry.get("openai") instanceof UnconfiguredProvider);
    await assert.rejects(manager.unlock({ passphrase: "nope nope nope" }), isVaultError("bad_key"));
    await manager.unlock({ passphrase: PASS });
    assert.equal(manager.status().providers.openai.hasKey, true);
  }));

test("a write merges with what another process saved since this store was opened", () =>
  withDir(async (dir) => {
    const protector = new MemoryKeyProtector();
    const kernel = await VaultStore.open({ dir, protector });
    await kernel.initialize();
    await kernel.updateProvider("anthropic", { apiKey: KEY });

    // e.g. `albiagent keys set openai` while the kernel keeps running
    const cli = await VaultStore.open({ dir, protector });
    await cli.updateProvider("openai", { apiKey: "sk-openai-0123456789abcdef" });

    await kernel.updateProvider("anthropic", { model: "claude-x" });
    const merged = (await VaultStore.open({ dir, protector })).read().providers;
    assert.equal(merged.openai.apiKey, "sk-openai-0123456789abcdef");
    assert.deepEqual(merged.anthropic, { apiKey: KEY, model: "claude-x" });
    assert.equal(kernel.read().providers.openai.apiKey, "sk-openai-0123456789abcdef");
  }));

test("initialize refuses to overwrite a vault another process created meanwhile", () =>
  withDir(async (dir) => {
    const protector = new MemoryKeyProtector();
    const stale = await VaultStore.open({ dir, protector });
    const other = await VaultStore.open({ dir, protector });
    await other.initialize();
    await other.updateProvider("anthropic", { apiKey: KEY });
    const file = path.join(dir, "vault.enc.json");
    const before = await readFile(file, "utf8");

    await assert.rejects(stale.initialize(), isVaultError("invalid"));
    await assert.rejects(stale.initialize(PASS), isVaultError("invalid"));
    assert.equal(await readFile(file, "utf8"), before);
    assert.equal((await VaultStore.open({ dir, protector })).read().providers.anthropic.apiKey, KEY);
  }));

test("a write fails instead of clobbering a vault that was replaced on disk", () =>
  withDir(async (dir) => {
    const protector = new MemoryKeyProtector();
    const store = await VaultStore.open({ dir, protector: null });
    await store.initialize(PASS);
    await rm(path.join(dir, "vault.enc.json"));
    const other = await VaultStore.open({ dir, protector });
    await other.initialize();
    await assert.rejects(store.updateProvider("anthropic", { apiKey: KEY }), isVaultError("invalid"));
    assert.equal((await VaultStore.open({ dir, protector })).read().providers.anthropic, undefined);
  }));

test("Windows DPAPI protector round-trips a key", { skip: process.platform !== "win32" }, () =>
  withDir(async (dir) => {
    const protector = new DpapiProtector(path.join(dir, "master.dpapi"));
    assert.equal(await protector.available(), true);
    assert.equal(await protector.load(), null);
    const key = Buffer.alloc(32, 9);
    await protector.save(key);
    const wrapped = await readFile(path.join(dir, "master.dpapi"), "utf8");
    assert.ok(!wrapped.includes(key.toString("base64")));
    assert.ok((await protector.load()).equals(key));
    await protector.clear();
    assert.equal(await protector.load(), null);
  }),
);

test("service secrets persist encrypted alongside providers and isolate per scope via VaultSecretResolver", () =>
  withDir(async (dir) => {
    const store = await VaultStore.open({ dir, protector: null });
    await store.initialize(PASS);
    await store.updateProvider("anthropic", { apiKey: KEY });

    const GH_SECRET = "ghp_service_secret_0123456789abcd";
    const SLACK_SECRET = "xoxb_slack_secret_9876543210wxyz";
    await store.setServiceSecret("mcp:github", "token", GH_SECRET);
    await store.setServiceSecret("mcp:slack", "bot_token", SLACK_SECRET);

    // Updating or deleting provider keys must preserve service secrets.
    await store.updateProvider("openai", { apiKey: "sk-openai-0123456789abcdef" });
    await store.deleteProvider("openai");

    const rawFile = await readFile(store.file, "utf8");
    assert.equal(rawFile.includes(GH_SECRET), false);
    assert.equal(rawFile.includes("mcp:github"), false);

    // Reopen locked -> VaultSecretResolver rejects cleanly, never reading process.env.
    const savedEnv = process.env.GITHUB_TOKEN;
    process.env.GITHUB_TOKEN = "ghp_env_should_not_be_used";
    try {
      const reopened = await VaultStore.open({ dir, protector: null });
      const lockedResolver = new VaultSecretResolver(reopened);
      await assert.rejects(lockedResolver.forScope("mcp:github").get("token"), isVaultError("locked"));

      await reopened.unlock(PASS);
      const resolver = new VaultSecretResolver(reopened, { allowedScopes: ["mcp:github"] });
      const gh = resolver.forScope("mcp:github");
      assert.equal(gh.scope, "mcp:github");
      assert.equal(await gh.get("token"), GH_SECRET);
      assert.deepEqual(await gh.keys(), ["token"]);
      assert.equal(await gh.get("missing"), undefined);
      await assert.rejects(gh.require("missing"), isVaultError("invalid"));

      // Disallowed scope or cross-scope access is blocked; provider keys are unreachable.
      assert.throws(() => resolver.forScope("mcp:slack"), isVaultError("invalid"));
      assert.throws(() => resolver.forScope("providers"), isVaultError("invalid"));
      assert.equal(await resolver.get("mcp:github", "apiKey"), undefined);

      // SecretManager exposes masked hints only and supports delete/update.
      const manager = new SecretManager({
        vault: reopened,
        registry: createVaultRegistry(reopened, {}, undefined),
      });
      await manager.setServiceSecret({ scope: "mcp:github", name: "extra", value: "abcd_1234_5678_9012" });
      const st = manager.status();
      assert.equal(st.services?.["mcp:github"]?.token.includes(GH_SECRET), false);
      assert.match(st.services?.["mcp:github"]?.token ?? "", /••••/);

      await manager.deleteServiceSecret("mcp:github", "token");
      assert.equal(await gh.get("token"), undefined);
    } finally {
      if (savedEnv === undefined) delete process.env.GITHUB_TOKEN;
      else process.env.GITHUB_TOKEN = savedEnv;
    }
  }));

/** Counts every question to the OS credential store (each one is a process spawn on Windows/macOS/Linux). */
class CountingProtector extends MemoryKeyProtector {
  calls = 0;
  async available() {
    this.calls++;
    return super.available();
  }
  async load() {
    this.calls++;
    return super.load();
  }
}

test("deferKeychain: open leaves the OS store alone until ready(), which then does what open would have", () =>
  withDir(async (dir) => {
    const protector = new CountingProtector();
    const empty = await VaultStore.open({ dir, protector, deferKeychain: true });
    assert.equal(protector.calls, 0, "no availability probe for a missing vault");
    assert.equal(empty.state, "uninitialized");
    assert.equal(empty.keychainPending, true);
    await empty.ready();
    await empty.ready();
    assert.equal(protector.calls, 1, "ready() asks once");
    assert.equal(empty.keychainPending, false);
    assert.equal(empty.protection, "os-keychain");
    await empty.initialize();
    await empty.updateProvider("openai", { apiKey: KEY });

    protector.calls = 0;
    const deferred = await VaultStore.open({ dir, protector, deferKeychain: true });
    assert.equal(protector.calls, 0, "no unlock of an os-keychain vault");
    assert.equal(deferred.state, "locked");
    assert.equal(deferred.protection, "os-keychain");
    assert.equal(deferred.error, undefined);
    await deferred.ready();
    assert.equal(deferred.state, "unlocked");
    assert.equal(deferred.read().providers.openai.apiKey, KEY);

    // A failing unlock is reported the way open() reports it, not thrown.
    const elsewhere = await VaultStore.open({ dir, protector: new MemoryKeyProtector(), deferKeychain: true });
    await elsewhere.ready();
    assert.equal(elsewhere.state, "locked");
    assert.match(elsewhere.error, /master key is missing/);

    // Without deferKeychain nothing is pending.
    const eager = await VaultStore.open({ dir, protector });
    assert.equal(eager.keychainPending, false);
    assert.equal(eager.state, "unlocked");
  }));

test("deferKeychain: a passphrase vault never asks the OS store", () =>
  withDir(async (dir) => {
    const created = await VaultStore.open({ dir, protector: null });
    await created.initialize(PASS);
    const protector = new CountingProtector();
    const deferred = await VaultStore.open({ dir, protector, deferKeychain: true });
    await deferred.ready();
    assert.equal(protector.calls, 0);
    assert.equal(deferred.state, "locked");
    assert.equal(deferred.protection, "passphrase");
  }));

test("deferKeychain: service secrets and SecretManager open the vault when first needed", () =>
  withDir(async (dir) => {
    const protector = new CountingProtector();
    const created = await VaultStore.open({ dir, protector });
    await created.initialize();
    await created.updateProvider("openai", { apiKey: KEY });
    await created.setServiceSecret("github", "token", "ghp_secret_value_123");

    protector.calls = 0;
    const forTools = await VaultStore.open({ dir, protector, deferKeychain: true });
    assert.equal(await new VaultSecretResolver(forTools).get("github", "token"), "ghp_secret_value_123");
    assert.equal(protector.calls, 1);

    const vault = await VaultStore.open({ dir, protector, deferKeychain: true });
    const registry = createVaultRegistry(vault);
    const manager = new SecretManager({ vault, registry });
    assert.equal(manager.status().providers.openai.configured, false);
    assert.ok(registry.get("openai") instanceof UnconfiguredProvider);
    await manager.ready();
    const status = manager.status();
    assert.equal(status.state, "unlocked");
    assert.equal(status.providers.openai.hasKey, true);
    assert.equal(status.providers.openai.configured, true);
    assert.ok(!(registry.get("openai") instanceof UnconfiguredProvider), "providers re-registered with the key");
  }));

test("deferKeychain: a subagent that names a keyed provider opens the vault first", () =>
  withDir(async (dir) => {
    const local = { name: "Local", api: "openai-completions", baseURL: "http://127.0.0.1:9/v1", auth: "none" };
    await writeFile(
      path.join(dir, "providers.json"),
      JSON.stringify({ providers: { local: { ...local, defaultModel: "m1" } } }),
    );
    const protector = new CountingProtector();
    const created = await VaultStore.open({ dir, protector });
    await created.initialize();
    await created.updateProvider("anthropic", { apiKey: KEY, model: "saved-model" });
    const config = await ProviderConfigStore.open({ dir });

    // A headless run on a provider that needs no key leaves the vault shut. A tool secret may open it
    // before the subagent is spawned, or the subagent may be the first to need it.
    for (const openedByAToolFirst of [false, true]) {
      const vault = await VaultStore.open({ dir, protector, deferKeychain: true });
      const parentSteps = (provider) => [
        ...(provider
          ? [
              {
                toolCalls: [
                  { name: "spawn_subagent", input: { label: "ask", prompt: "p", provider, deliver: "none" } },
                ],
              },
            ]
          : []),
        { text: "done" },
      ];
      let spawnOn;
      const registry = createVaultRegistry(
        vault,
        {
          local: () => new ScriptedProvider(parentSteps(spawnOn), "local"),
          anthropic: (cfg) => ({
            id: "anthropic",
            defaultModel: cfg.model,
            async runTurn() {
              return {
                message: { role: "assistant", content: [{ type: "text", text: "child answer" }] },
                stopReason: "end_turn",
                usage: { inputTokens: 1, outputTokens: 1 },
              };
            },
          }),
        },
        config,
      );
      const run = async () => {
        const session = new Session({ providers: registry, provider: "local", packs: [createSubagentPack()] });
        await session.send("go");
        await Promise.all(session.tasks().map((t) => session.waitForTask(t.id)));
        const tasks = session.tasks();
        await session.dispose();
        return tasks;
      };

      protector.calls = 0;
      await run();
      assert.equal(protector.calls, 0, "a run that names no other provider leaves the OS store alone");

      if (openedByAToolFirst) await vault.ready();
      spawnOn = "anthropic";
      registry.register("local", () => new ScriptedProvider(parentSteps(spawnOn), "local"));
      const [task] = await run();
      assert.equal(task.status, "completed", task.error);
      assert.equal(task.output, "child answer");
      assert.equal(task.model, "saved-model");
    }
  }));

test("deferKeychain: SecretManager.ready() re-registers even if something else opened the vault before it", () =>
  withDir(async (dir) => {
    const protector = new MemoryKeyProtector();
    const created = await VaultStore.open({ dir, protector });
    await created.initialize();
    await created.updateProvider("openai", { apiKey: KEY });

    const vault = await VaultStore.open({ dir, protector, deferKeychain: true });
    const registry = createVaultRegistry(vault);
    await vault.ready(); // e.g. a tool secret read while the first session was being set up
    const manager = new SecretManager({ vault, registry });
    await manager.ready();
    assert.ok(!(registry.get("openai") instanceof UnconfiguredProvider));
  }));
