import type { ScopedSecretResolver, SecretResolver } from "@albiagent/core";
import { VaultError } from "./errors.js";
import { isValidServiceScope, isValidServiceSecretName, type VaultStore } from "./store.js";

export interface VaultSecretResolverOptions {
  /** Optional allowlist of service scopes this resolver may ever access. */
  allowedScopes?: readonly string[];
}

/**
 * Vault-backed scoped credential resolver for tools, capability packs, and MCP servers. Never
 * falls back to `process.env` and never exposes LLM provider credentials from `providers`.
 */
export class VaultSecretResolver implements SecretResolver {
  private readonly vault: VaultStore;
  private readonly allowedScopes?: ReadonlySet<string>;

  constructor(vault: VaultStore, opts: VaultSecretResolverOptions = {}) {
    this.vault = vault;
    if (opts.allowedScopes) {
      const set = new Set<string>();
      for (const scope of opts.allowedScopes) {
        if (!isValidServiceScope(scope)) {
          throw new VaultError("invalid", `Invalid service scope "${scope}".`);
        }
        set.add(scope);
      }
      this.allowedScopes = set;
    }
  }

  forScope(scope: string): ScopedSecretResolver {
    this.assertPermittedScope(scope);
    return Object.freeze({
      scope,
      get: (name: string) => this.get(scope, name),
      require: async (name: string) => {
        const value = await this.get(scope, name);
        if (value === undefined) {
          throw new VaultError("invalid", `Secret "${name}" is not configured for scope "${scope}".`);
        }
        return value;
      },
      keys: () => this.keys(scope),
    });
  }

  async get(scope: string, name: string): Promise<string | undefined> {
    this.assertPermittedScope(scope);
    if (!isValidServiceSecretName(name)) {
      throw new VaultError("invalid", `Invalid secret name "${String(name)}".`);
    }
    await this.vault.ready();
    if (this.vault.error) {
      throw new VaultError("unavailable", `The Albiagent vault could not be opened: ${this.vault.error}`);
    }
    if (this.vault.state === "locked") {
      throw new VaultError("locked", "The Albiagent vault is locked; unlock it to access service secrets.");
    }
    if (this.vault.state === "uninitialized") return undefined;
    return this.vault.read().services?.[scope]?.[name];
  }

  async keys(scope: string): Promise<string[]> {
    this.assertPermittedScope(scope);
    await this.vault.ready();
    if (this.vault.error) {
      throw new VaultError("unavailable", `The Albiagent vault could not be opened: ${this.vault.error}`);
    }
    if (this.vault.state === "locked") {
      throw new VaultError("locked", "The Albiagent vault is locked; unlock it to access service secrets.");
    }
    if (this.vault.state === "uninitialized") return [];
    return Object.keys(this.vault.read().services?.[scope] ?? {}).sort();
  }

  private assertPermittedScope(scope: string): void {
    if (!isValidServiceScope(scope)) {
      throw new VaultError("invalid", `Invalid service scope "${String(scope)}".`);
    }
    if (this.allowedScopes && !this.allowedScopes.has(scope)) {
      throw new VaultError("invalid", `Secret scope "${scope}" is not permitted.`);
    }
  }
}
