import assert from "node:assert/strict";
import test from "node:test";
import { resolveCliMode, vaultNeededAtStart } from "../dist/mode.js";

test("resolveCliMode defaults to TUI in TTY and web panel outside TTY", () => {
  assert.deepEqual(resolveCliMode({ tui: false, web: false, noPanel: false }, true), {
    ok: true,
    mode: "tui",
  });
  assert.deepEqual(resolveCliMode({ tui: false, web: false, noPanel: false }, false), {
    ok: true,
    mode: "web",
  });
});

test("resolveCliMode handles explicit --web, --tui, and --prompt flags", () => {
  assert.deepEqual(resolveCliMode({ tui: false, web: true, noPanel: false, port: "3000" }, true), {
    ok: true,
    mode: "web",
  });
  assert.deepEqual(resolveCliMode({ tui: true, web: false, noPanel: false }, true), {
    ok: true,
    mode: "tui",
  });
  assert.deepEqual(resolveCliMode({ prompt: "hi", tui: false, web: false, noPanel: true }, false), {
    ok: true,
    mode: "prompt",
  });
  assert.deepEqual(resolveCliMode({ prompt: "hi", tui: false, web: false, noPanel: false, port: "0" }, true), {
    ok: true,
    mode: "prompt",
  });
});

test("resolveCliMode rejects conflicting flags, non-TTY --tui, and --port in TUI mode", () => {
  assert.equal(resolveCliMode({ tui: true, web: true, noPanel: false }, true).ok, false);
  assert.equal(resolveCliMode({ prompt: "hi", tui: true, web: false, noPanel: false }, true).ok, false);
  assert.equal(resolveCliMode({ prompt: "hi", tui: false, web: true, noPanel: false }, true).ok, false);
  assert.equal(resolveCliMode({ prompt: "hi", tui: false, web: true, noPanel: true }, true).ok, false);
  assert.equal(resolveCliMode({ tui: false, web: false, noPanel: true }, false).ok, false);
  assert.equal(resolveCliMode({ tui: true, web: false, noPanel: false }, false).ok, false);
  const portInTui = resolveCliMode({ tui: false, web: false, noPanel: false, port: "3000" }, true);
  assert.equal(portInTui.ok, false);
  if (!portInTui.ok) assert.match(portInTui.message, /--web/);
});

test("vaultNeededAtStart asks the OS credential store only when keys are needed right away", () => {
  const missing = { keychainPending: true, state: "uninitialized" };
  const keychain = { keychainPending: true, state: "locked" };
  const opened = { keychainPending: false, state: "unlocked" };

  // A missing vault holds no keys: nothing to unlock, whatever the mode or provider.
  for (const mode of ["prompt", "tui", "web"]) {
    assert.equal(vaultNeededAtStart(mode, missing, "api-key"), false);
    assert.equal(vaultNeededAtStart(mode, missing, "none"), false);
  }
  // An os-keychain vault: a headless run with a provider that needs no key leaves it shut.
  assert.equal(vaultNeededAtStart("prompt", keychain, "none"), false);
  assert.equal(vaultNeededAtStart("prompt", keychain, "api-key"), true);
  assert.equal(vaultNeededAtStart("prompt", keychain, "bearer"), true);
  // The TUI and the panel show the keys at once, and may switch to a provider that needs one.
  assert.equal(vaultNeededAtStart("tui", keychain, "none"), true);
  assert.equal(vaultNeededAtStart("web", keychain, "none"), true);
  // Nothing left to do.
  assert.equal(vaultNeededAtStart("web", opened, "api-key"), false);
});
