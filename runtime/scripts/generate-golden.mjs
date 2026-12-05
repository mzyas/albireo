import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { copyFile, mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  toAnthropicMessages,
  toGoogleContents,
  toOpenAIMessages,
  toOpenAIResponsesInput,
} from "../../packages/core/dist/index.js";
import {
  encodeRecord,
  FileArtifactStore,
  FORMAT_VERSION,
  SessionStore,
  titleFromMessage,
} from "../../packages/store/dist/index.js";
import { deriveFromMasterKey, newKdf, seal } from "../../packages/vault/dist/crypto.js";
import { MemoryKeyProtector, ProviderConfigStore, VAULT_FILE, VaultStore } from "../../packages/vault/dist/index.js";

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const GOLDEN_DIR = path.resolve(SCRIPT_DIR, "../testdata/golden");
const FORCE = process.argv.includes("--force");

const GOLDEN_PASSPHRASE = "albiagent-golden-passphrase";
const GOLDEN_MASTER_KEY = Buffer.from(Array.from({ length: 32 }, (_, i) => i));

const GOLDEN_ARTIFACT_TEXT = "Albiagent golden artifact line 1\n第二行中文内容 🚀\nline 3\n";
const GOLDEN_ARTIFACT_BYTES = Buffer.byteLength(GOLDEN_ARTIFACT_TEXT, "utf8");

const EXPECTED_PROVIDERS = {
  anthropic: {
    apiKey: "sk-ant-golden-fake-0123456789abcdef",
    model: "claude-opus-5-5",
  },
  openai: {
    apiKey: "sk-proj-golden-fake-0123456789abcdef",
    baseURL: "https://api.openai.com/v1?api-version=2026-01",
  },
  local: {
    baseURL: "http://127.0.0.1:11434/v1",
    model: "qwen3-coder",
  },
};

const EXPECTED_SERVICES = {
  "mcp:github": { token: "ghp_golden_fake_token_0123456789" },
  "tool:linear": { api_key: "lin_api_golden_fake_0123456789" },
};

function fixedKeyProtector(masterKey) {
  return {
    label: "golden-fixed",
    available: async () => true,
    save: async () => {},
    load: async () => Buffer.from(masterKey),
    clear: async () => {},
  };
}

async function writeLF(filePath, content) {
  await mkdir(path.dirname(filePath), { recursive: true });
  const buf = typeof content === "string" ? content.replace(/\r\n/g, "\n") : content;
  await writeFile(filePath, buf);
}

async function ensurePassphraseVault() {
  const dest = path.join(GOLDEN_DIR, "vault-passphrase.enc.json");
  if (!FORCE && existsSync(dest)) {
    const dir = await mkdtemp(path.join(tmpdir(), "albiagent-golden-pass-"));
    try {
      await copyFile(dest, path.join(dir, VAULT_FILE));
      const store = await VaultStore.open({ dir, protector: null });
      assert.equal(store.state, "locked");
      await store.unlock(GOLDEN_PASSPHRASE);
      const secrets = store.read();
      assert.deepEqual(secrets.providers, EXPECTED_PROVIDERS);
      assert.deepEqual(secrets.services, EXPECTED_SERVICES);
      return;
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  }

  const dir = await mkdtemp(path.join(tmpdir(), "albiagent-golden-pass-"));
  try {
    const store = await VaultStore.open({ dir, protector: null });
    await store.initialize(GOLDEN_PASSPHRASE);
    await store.updateProvider("anthropic", EXPECTED_PROVIDERS.anthropic);
    await store.updateProvider("openai", EXPECTED_PROVIDERS.openai);
    await store.updateProvider("local", EXPECTED_PROVIDERS.local);
    await store.setServiceSecret("mcp:github", "token", EXPECTED_SERVICES["mcp:github"].token);
    await store.setServiceSecret("tool:linear", "api_key", EXPECTED_SERVICES["tool:linear"].api_key);
    store.lock();
    const raw = await readFile(path.join(dir, VAULT_FILE), "utf8");
    await writeLF(dest, raw);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

async function ensureKeychainVault() {
  const dest = path.join(GOLDEN_DIR, "vault-keychain.enc.json");
  const masterPath = path.join(GOLDEN_DIR, "vault-keychain.master.b64");
  await writeLF(masterPath, `${GOLDEN_MASTER_KEY.toString("base64")}\n`);

  if (!FORCE && existsSync(dest)) {
    const dir = await mkdtemp(path.join(tmpdir(), "albiagent-golden-kc-"));
    try {
      await copyFile(dest, path.join(dir, VAULT_FILE));
      const store = await VaultStore.open({ dir, protector: fixedKeyProtector(GOLDEN_MASTER_KEY) });
      assert.equal(store.state, "unlocked", store.error);
      const secrets = store.read();
      assert.deepEqual(secrets.providers, EXPECTED_PROVIDERS);
      assert.deepEqual(secrets.services, EXPECTED_SERVICES);
      return;
    } finally {
      await rm(dir, { recursive: true, force: true });
    }
  }

  const kdf = newKdf("os-keychain");
  const key = deriveFromMasterKey(GOLDEN_MASTER_KEY, kdf);
  const secrets = {
    providers: EXPECTED_PROVIDERS,
    services: EXPECTED_SERVICES,
    updatedAt: 1763807445000,
  };
  const envelope = seal(key, kdf, Buffer.from(JSON.stringify(secrets), "utf8"));
  key.fill(0);
  await writeLF(dest, `${JSON.stringify(envelope, null, 2)}\n`);

  const dir = await mkdtemp(path.join(tmpdir(), "albiagent-golden-kc-verify-"));
  try {
    await copyFile(dest, path.join(dir, VAULT_FILE));
    const store = await VaultStore.open({ dir, protector: fixedKeyProtector(GOLDEN_MASTER_KEY) });
    assert.equal(store.state, "unlocked", store.error);
    assert.deepEqual(store.read().providers, EXPECTED_PROVIDERS);
    assert.deepEqual(store.read().services, EXPECTED_SERVICES);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

async function generateProvidersGolden() {
  const providersConfig = {
    providers: {
      anthropic: {
        defaultModel: "claude-opus-5-5",
        headers: { "x-custom-meta": "golden", "anthropic-beta": null },
        compat: { thinkingMode: "adaptive", supportsFallbacks: false },
      },
      openai: {
        headers: { "x-org": "albiagent-test" },
        compat: { maxTokensField: "max_tokens", supportsDeveloperRole: true },
      },
      "custom-responses": {
        name: "OpenAI Responses Custom",
        api: "openai-responses",
        baseURL: "https://responses.example.com/v1?version=v1&api-version=2026-05",
        auth: "bearer",
        defaultModel: "gpt-5",
        compat: {
          reasoningEffort: "high",
          reasoningSummary: "detailed",
          store: false,
          includeEncryptedReasoning: true,
        },
        models: [
          {
            id: "gpt-5",
            name: "GPT 5",
            maxTokens: 16384,
            contextWindow: 400000,
            headers: { "x-model-tag": "r1", "x-suppress": null },
            compat: { reasoningEffort: "xhigh" },
          },
        ],
      },
      "gemini-custom": {
        name: "Gemini Proxy",
        api: "google-generative-ai",
        baseURL: "https://gemini.example.com/v1beta",
        auth: "api-key",
        defaultModel: "gemini-2.5-pro",
        compat: {
          schemaField: "parameters",
          includeThoughts: true,
          thinkingBudget: 2048,
          thinkingLevel: "medium",
        },
        models: [{ id: "gemini-2.5-pro", contextWindow: 1000000 }],
      },
      local: {
        name: "Local Ollama",
        api: "openai-completions",
        baseURL: "http://127.0.0.1:11434/v1",
        auth: "none",
        defaultModel: "qwen3-coder",
        compat: {
          supportsUsageInStreaming: false,
          requiresNonNullAssistantContent: true,
        },
      },
    },
  };

  const dest = path.join(GOLDEN_DIR, "providers.golden.json");
  await writeLF(dest, `${JSON.stringify(providersConfig, null, 2)}\n`);

  const dir = await mkdtemp(path.join(tmpdir(), "albiagent-golden-prov-"));
  try {
    await copyFile(dest, path.join(dir, "providers.json"));
    const configStore = await ProviderConfigStore.open({ dir });
    assert.equal(configStore.error, undefined);
    assert.deepEqual(configStore.ids(), ["anthropic", "openai", "custom-responses", "gemini-custom", "local"]);
    // Also sanity-check MemoryKeyProtector import stays used/compatible
    const mem = new MemoryKeyProtector(true);
    assert.equal(await mem.available(), true);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

async function generateSessionsGolden() {
  const sessionsDir = path.join(GOLDEN_DIR, "sessions");
  const cwd = "/tmp/albiagent-golden-work";

  // 1. v1 session with malformed trailing line
  const v1Id = "20261122-103045-v1test";
  const v1Lines = [
    encodeRecord({
      type: "session",
      v: 1,
      id: v1Id,
      createdAt: 1763807445000,
      cwd,
    }),
    encodeRecord({
      type: "message",
      at: 1763807446000,
      message: {
        role: "user",
        content: [{ type: "text", text: "Inspect file & check image" }],
      },
    }),
    encodeRecord({
      type: "message",
      at: 1763807447000,
      message: {
        role: "assistant",
        content: [
          { type: "text", text: "Reading file now." },
          { type: "tool_call", id: "call_v1_1", name: "read_file", input: { path: "README.md" } },
        ],
        native: {
          provider: "anthropic",
          model: "claude-opus-5-5",
          api: "anthropic-messages",
          payload: {
            blocks: [
              { type: "thinking", thinking: "check README", signature: "sig==" },
              { type: "text", text: "Reading file now." },
            ],
          },
        },
        meta: {
          provider: "anthropic",
          model: "claude-opus-5-5",
          stopReason: "tool_use",
          usage: { inputTokens: 120, outputTokens: 35, cacheReadTokens: 60 },
          at: 1763807447000,
        },
      },
    }),
    encodeRecord({
      type: "message",
      at: 1763807448000,
      message: {
        role: "user",
        content: [
          {
            type: "tool_result",
            callId: "call_v1_1",
            content: "# Albiagent",
            isError: false,
            parts: [
              { type: "text", text: "# Albiagent" },
              { type: "image", mimeType: "image/png", data: "iVBORw0KGgo=" },
            ],
          },
          { type: "image", mimeType: "image/png", data: "iVBORw0KGgo=" },
        ],
      },
    }),
    '{"type":"message","at":1763807449000,"broken":\n',
  ].join("");
  await writeLF(path.join(sessionsDir, `${v1Id}.jsonl`), v1Lines);

  // 2. v2 tree session exercising message, compaction, clear, branch, artifact_ref, native
  const v2Id = "20261122-103045-v2tree";
  const u1Msg = {
    id: "n1",
    role: "user",
    kind: "message",
    content: [{ type: "text", text: "First line title\nSecond line details" }],
  };
  const a1Msg = {
    id: "n2",
    role: "assistant",
    kind: "message",
    content: [{ type: "text", text: "Initial response" }],
    meta: {
      provider: "openai",
      model: "gpt-5",
      stopReason: "end_turn",
      usage: { inputTokens: 20, outputTokens: 10 },
      at: 1763807451000,
    },
  };
  const c1Msg = {
    id: "c1",
    role: "user",
    kind: "compaction",
    content: [{ type: "text", text: "Compacted earlier discussion." }],
  };
  const k3Msg = {
    id: "n3",
    role: "user",
    kind: "message",
    content: [{ type: "text", text: "Run build check" }],
  };
  const a4Msg = {
    id: "n4",
    role: "assistant",
    kind: "message",
    content: [{ type: "tool_call", id: "call_v2_1", name: "run_command", input: { command: "pnpm test" } }],
  };
  const u5Msg = {
    id: "n5",
    role: "user",
    kind: "message",
    content: [
      {
        type: "tool_result",
        callId: "call_v2_1",
        content: "Full output offloaded to artifact",
        isError: false,
        parts: [
          { type: "text", text: "preview" },
          {
            type: "artifact_ref",
            id: "art_20261122103045_a1b2c3d4",
            mimeType: "text/plain",
            summary: "Golden UTF-8 artifact",
            bytes: GOLDEN_ARTIFACT_BYTES,
          },
        ],
      },
    ],
  };
  const u6Msg = {
    id: "n6",
    role: "user",
    kind: "message",
    content: [{ type: "text", text: "After clear branch" }],
  };
  const a7Msg = {
    id: "n7",
    role: "assistant",
    kind: "message",
    content: [{ type: "text", text: "Tests passed on branched timeline." }],
    native: {
      provider: "anthropic",
      model: "claude-opus-5-5",
      api: "anthropic-messages",
      payload: { blocks: [{ type: "text", text: "Tests passed on branched timeline." }] },
    },
    meta: {
      provider: "anthropic",
      model: "claude-opus-5-5",
      stopReason: "end_turn",
      usage: { inputTokens: 80, outputTokens: 25, cacheReadTokens: 40 },
      at: 1763807458000,
    },
  };

  const v2Lines = [
    encodeRecord({ type: "session", v: FORMAT_VERSION, id: v2Id, createdAt: 1763807450000, cwd }),
    encodeRecord({ type: "message", at: 1763807450100, id: "n1", parentId: null, message: u1Msg }),
    encodeRecord({ type: "message", at: 1763807451000, id: "n2", parentId: "n1", message: a1Msg }),
    encodeRecord({
      type: "compaction",
      at: 1763807452000,
      id: "c1",
      parentId: null,
      summary: "Compacted earlier discussion.",
      message: c1Msg,
      kept: [{ id: "n3", at: 1763807452100, message: k3Msg }],
    }),
    encodeRecord({ type: "message", at: 1763807453000, id: "n4", parentId: "n3", message: a4Msg }),
    encodeRecord({ type: "message", at: 1763807454000, id: "n5", parentId: "n4", message: u5Msg }),
    encodeRecord({ type: "clear", at: 1763807455000, id: "clr1", parentId: "n5" }),
    encodeRecord({ type: "message", at: 1763807456000, id: "n6", parentId: null, message: u6Msg }),
    encodeRecord({ type: "branch", at: 1763807457000, targetId: "n5" }),
    encodeRecord({ type: "message", at: 1763807458000, id: "n7", parentId: "n5", message: a7Msg }),
  ].join("");
  await writeLF(path.join(sessionsDir, `${v2Id}.jsonl`), v2Lines);

  const v2Meta = {
    v: FORMAT_VERSION,
    id: v2Id,
    createdAt: 1763807450000,
    updatedAt: 1763807458000,
    cwd,
    title: titleFromMessage(u1Msg),
    provider: "anthropic",
    model: "claude-opus-5-5",
    messageCount: 5,
  };
  await writeLF(path.join(sessionsDir, `${v2Id}.json`), `${JSON.stringify(v2Meta, null, 2)}\n`);

  // Verify with TS SessionStore
  const store = new SessionStore(sessionsDir);
  const loadedV1 = await store.load(v1Id);
  assert.equal(loadedV1.skipped, 1);
  assert.equal(loadedV1.messages.length, 3);

  const loadedV2 = await store.load(v2Id);
  assert.equal(loadedV2.skipped, 0);
  assert.equal(loadedV2.messages.length, 5);
  assert.equal(loadedV2.meta.title, "First line title");
  assert.equal(loadedV2.meta.provider, "anthropic");
  assert.equal(loadedV2.tree?.headId, "n7");
}

async function generateArtifactsGolden() {
  const artifactsDir = path.join(GOLDEN_DIR, "artifacts");
  const id = "art_20261122103045_a1b2c3d4";
  const text = GOLDEN_ARTIFACT_TEXT;
  const bytes = Buffer.from(text, "utf8");
  const meta = {
    id,
    mimeType: "text/plain",
    bytes: bytes.byteLength,
    summary: "Golden UTF-8 artifact",
    createdAt: 1763807445000,
  };
  await writeLF(path.join(artifactsDir, `${id}.blob`), bytes);
  await writeLF(path.join(artifactsDir, `${id}.meta.json`), `${JSON.stringify(meta, null, 2)}\n`);

  const store = new FileArtifactStore(artifactsDir);
  const read = await store.readText(id, { offset: 0, limit: 1000 });
  assert.ok(read);
  assert.equal(read.text, text);
  assert.equal(read.meta.bytes, bytes.byteLength);
}

async function generateCompatMatrixGolden() {
  const PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==";
  const THOUGHT = "SECRET-THOUGHTS";
  const LONG_ID = `toolu_01/ABC.def!${"x".repeat(70)}`;

  const history = [
    {
      role: "user",
      content: [
        { type: "text", text: "look at this" },
        { type: "image", mimeType: "image/png", data: PNG },
        { type: "image", mimeType: "image/svg+xml", data: "PHN2Zz48L3N2Zz4=" },
      ],
    },
    {
      role: "assistant",
      content: [
        { type: "text", text: "part-a" },
        { type: "text", text: "part-b" },
        { type: "tool_call", id: LONG_ID, name: "list_dir", input: { path: "." } },
      ],
      native: {
        provider: "anthropic",
        model: "claude-x",
        api: "anthropic-messages",
        payload: [
          { type: "thinking", thinking: THOUGHT, signature: "sig-1" },
          { type: "text", text: "part-a" },
          { type: "text", text: "part-b" },
          { type: "tool_use", id: LONG_ID, name: "list_dir", input: { path: "." } },
        ],
      },
    },
    {
      role: "user",
      content: [
        {
          type: "tool_result",
          callId: LONG_ID,
          content: "boom",
          isError: true,
          parts: [{ type: "image", mimeType: "image/png", data: PNG }],
        },
      ],
    },
    { role: "assistant", content: [{ type: "tool_call", id: "orphan-1", name: "list_dir", input: {} }] },
    { role: "user", content: [{ type: "text", text: "next" }] },
  ];

  const matrix = {
    history,
    anthropicNative: toAnthropicMessages(structuredClone(history), "claude-x"),
    anthropicRebuilt: toAnthropicMessages(structuredClone(history), "claude-other"),
    openaiCompletions: toOpenAIMessages("SYS", structuredClone(history), "gpt-x", { provider: "openai" }),
    openaiResponses: toOpenAIResponsesInput(structuredClone(history), "gpt-5", { provider: "openai-responses" }),
    google: toGoogleContents(structuredClone(history), "gemini-x", { provider: "google" }),
  };

  await writeLF(path.join(GOLDEN_DIR, "compat-matrix.json"), `${JSON.stringify(matrix, null, 2)}\n`);
}

await mkdir(GOLDEN_DIR, { recursive: true });
await ensurePassphraseVault();
await ensureKeychainVault();
await generateProvidersGolden();
await generateSessionsGolden();
await generateArtifactsGolden();
await generateCompatMatrixGolden();
console.log(`Golden fixtures verified & ready in ${GOLDEN_DIR}`);
