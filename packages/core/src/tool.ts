import { z } from "zod";
import { defaultCapabilitiesForRisk, type ToolCapability } from "./policy.js";
import type { ScopedSecretResolver } from "./secrets.js";
import type { BackgroundTaskState, TaskDeliveryMode, ToolOutput, ToolSpec, ToolUpdate } from "./types.js";

/** read: no side effects. write: changes files. exec: runs arbitrary commands. */
export type Risk = "read" | "write" | "exec";

export type ToolConcurrency = "parallel" | "sequential";

export interface SubagentRequest {
  label: string;
  prompt: string;
  system?: string;
  provider?: string;
  model?: string;
  maxSteps?: number;
  timeoutMs?: number;
  deliver?: TaskDeliveryMode;
}

export interface TaskHost {
  /** Await this before spawning on a provider named by id: see `ProviderRegistry.prepare`. */
  prepareProviders?(): Promise<void>;
  spawnSubagent(req: SubagentRequest): BackgroundTaskState;
  tasks(): BackgroundTaskState[];
  getTask(id: string): BackgroundTaskState | undefined;
  cancelTask(id: string): boolean;
}

export interface ToolContext {
  cwd?: string;
  signal?: AbortSignal;
  onUpdate?: (update: ToolUpdate) => void;
  resources?: Readonly<Record<string, unknown>>;
  secrets?: ScopedSecretResolver;
  tasks?: TaskHost;
}

export interface Tool<S extends z.ZodType = z.ZodType> {
  name: string;
  description: string;
  input: S;
  /** Optional raw JSON Schema sent to model providers (validation still always runs through `input`). */
  inputSchema?: Record<string, unknown>;
  risk: Risk;
  capabilities?: readonly ToolCapability[];
  concurrency?: ToolConcurrency;
  /** Optional vault service scope name; when set, `Session` injects `ctx.secrets` strictly bound to this scope. */
  secretScope?: string;
  run(input: z.infer<S>, ctx: ToolContext): Promise<string | ToolOutput>;
}

// biome-ignore lint/suspicious/noExplicitAny: a heterogeneous tool list needs to erase each tool's schema type
export type AnyTool = Tool<any>;

export function defineTool<S extends z.ZodType>(tool: Tool<S>): Tool<S> {
  return tool;
}

export function toolCapabilities(tool: Pick<AnyTool, "risk" | "capabilities">): readonly ToolCapability[] {
  return tool.capabilities ?? defaultCapabilitiesForRisk(tool.risk);
}

export function toolConcurrency(tool: Pick<AnyTool, "concurrency">): ToolConcurrency {
  return tool.concurrency ?? "sequential";
}

export function normalizeToolOutput(raw: string | ToolOutput): ToolOutput {
  return typeof raw === "string" ? { text: raw } : raw;
}

export function toSpec(tool: AnyTool): ToolSpec {
  if (tool.inputSchema) {
    const { $schema: _ignored, ...rest } = structuredClone(tool.inputSchema);
    return { name: tool.name, description: tool.description, inputSchema: rest };
  }
  const { $schema: _ignored, ...schema } = z.toJSONSchema(tool.input) as Record<string, unknown>;
  return { name: tool.name, description: tool.description, inputSchema: schema };
}
