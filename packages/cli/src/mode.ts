export type CliMode = "prompt" | "tui" | "web";

export interface CliModeInput {
  prompt?: string;
  tui: boolean;
  web: boolean;
  noPanel: boolean;
  port?: string;
}

export type CliModeResult = { ok: true; mode: CliMode } | { ok: false; message: string };

/**
 * Resolves the CLI execution mode from flags and terminal interactivity.
 * TTY sessions default to TUI unless `--web` or `--prompt` is given; non-TTY invocations
 * keep web serve mode by default so piped automation and existing callers remain unchanged.
 */
export function resolveCliMode(input: CliModeInput, isTTY: boolean): CliModeResult {
  if (input.tui && input.web) {
    return { ok: false, message: "--tui and --web cannot be used together" };
  }
  if (input.prompt !== undefined && input.tui) {
    return { ok: false, message: "--tui cannot be used together with --prompt" };
  }
  if (input.prompt !== undefined && input.web) {
    return { ok: false, message: "--web cannot be used together with --prompt" };
  }
  if (input.noPanel && input.web) {
    return { ok: false, message: "--no-panel and --web cannot be used together" };
  }
  if (input.noPanel && input.prompt === undefined) {
    return {
      ok: false,
      message: "--no-panel only makes sense together with --prompt (otherwise there is nothing to serve)",
    };
  }
  if (input.tui && !isTTY) {
    return { ok: false, message: "--tui requires an interactive terminal (TTY)" };
  }

  const mode: CliMode =
    input.prompt !== undefined ? "prompt" : input.web ? "web" : input.tui ? "tui" : isTTY ? "tui" : "web";

  if (mode === "tui" && input.port !== undefined) {
    return {
      ok: false,
      message: "--port cannot be used in TUI mode (pass --web to start the browser panel server)",
    };
  }

  return { ok: true, mode };
}

/**
 * Whether the vault must finish opening (`VaultStore.ready`: asking the OS credential store, which
 * spawns PowerShell on Windows) before the CLI starts, for a vault opened with `deferKeychain`.
 * - A missing vault holds no keys. Only the mode a new one would get depends on the store, and the
 *   panel asks for that when it shows the vault (its routes call `SecretManager.ready`).
 * - An os-keychain vault holds keys. A provider that needs one needs it for the first turn; the
 *   TUI and the panel show the keys at once and can switch to such a provider. Only a headless run
 *   with a provider that needs no key (`auth: "none"`) leaves it shut; tool secrets
 *   (`VaultSecretResolver`) and subagents that name a provider (`ProviderRegistry.prepare`) open it
 *   on first use.
 */
export function vaultNeededAtStart(
  mode: CliMode,
  vault: { keychainPending: boolean; state: string },
  providerAuth: string,
): boolean {
  if (!vault.keychainPending || vault.state === "uninitialized") return false;
  return mode !== "prompt" || providerAuth !== "none";
}
