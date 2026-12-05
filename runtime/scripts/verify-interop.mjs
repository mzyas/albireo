import assert from "node:assert/strict";
import path from "node:path";
import { parseArgs } from "node:util";
import { FileArtifactStore, SessionStore } from "../../packages/store/dist/index.js";
import { DpapiProtector, ProviderConfigStore, VaultStore } from "../../packages/vault/dist/index.js";

const { values } = parseArgs({
  options: {
    dir: { type: "string" },
    mode: { type: "string" },
    passphrase: { type: "string" },
    "master-b64": { type: "string" },
    "session-id": { type: "string" },
    "artifact-id": { type: "string" },
    "dpapi-file": { type: "string" },
    "write-dpapi-file": { type: "string" },
    "expected-b64": { type: "string" },
  },
});

if (values["write-dpapi-file"]) {
  assert.ok(values["master-b64"], "--master-b64 is required with --write-dpapi-file");
  const dpapi = new DpapiProtector(values["write-dpapi-file"]);
  await dpapi.save(Buffer.from(values["master-b64"], "base64"));
  console.log("dpapi-write-ok");
  process.exit(0);
}

if (values["dpapi-file"]) {
  assert.ok(values["expected-b64"], "--expected-b64 is required with --dpapi-file");
  const dpapi = new DpapiProtector(values["dpapi-file"]);
  const loaded = await dpapi.load();
  assert.ok(loaded, "dpapi load returned null");
  assert.equal(loaded.toString("base64"), values["expected-b64"]);
  console.log("dpapi-load-ok");
  process.exit(0);
}

assert.ok(values.dir, "--dir is required");
const rootDir = path.resolve(values.dir);

if (values.mode === "passphrase") {
  assert.ok(values.passphrase, "--passphrase is required");
  const vault = await VaultStore.open({ dir: rootDir, protector: null });
  assert.equal(vault.state, "locked", vault.error);
  await vault.unlock(values.passphrase);
  const secrets = vault.read();
  assert.ok(secrets.providers.anthropic?.apiKey, "missing anthropic key");
  assert.equal(secrets.services?.["mcp:github"]?.token, "ghp-go-interop-token-1234");
  vault.lock();
} else if (values.mode === "keychain") {
  assert.ok(values["master-b64"], "--master-b64 is required");
  const master = Buffer.from(values["master-b64"], "base64");
  const protector = {
    label: "interop",
    available: async () => true,
    save: async () => {},
    load: async () => Buffer.from(master),
    clear: async () => {},
  };
  const vault = await VaultStore.open({ dir: rootDir, protector });
  assert.equal(vault.state, "unlocked", vault.error);
  const secrets = vault.read();
  assert.ok(secrets.providers.openai?.apiKey, "missing openai key");
  vault.lock();
}

const config = await ProviderConfigStore.open({ dir: rootDir });
assert.equal(config.error, undefined, `providers.json error: ${config.error}`);
assert.ok(config.has("custom-go"), "missing custom-go provider");
assert.equal(config.get("custom-go")?.headers?.["x-suppress"], null);

if (values["session-id"]) {
  const store = new SessionStore(path.join(rootDir, "sessions"));
  const loaded = await store.load(values["session-id"]);
  assert.equal(loaded.skipped, 0);
  assert.ok(loaded.messages.length >= 4, `expected >= 4 active branch messages, got ${loaded.messages.length}`);
  assert.equal(loaded.meta.provider, "anthropic");
  assert.ok(loaded.tree?.headId, "expected tree headId");
  const last = loaded.messages[loaded.messages.length - 1];
  assert.deepEqual(last?.native?.payload, { blocks: [{ type: "text", text: "go branch final" }] });
}

if (values["artifact-id"]) {
  const artifacts = new FileArtifactStore(path.join(rootDir, "artifacts"));
  const res = await artifacts.readText(values["artifact-id"], { offset: 0, limit: 1000 });
  assert.ok(res, "missing artifact");
  assert.ok(res.text.includes("Go → TS interop 测试"), "artifact text mismatch");
}

console.log("interop-ok");
