import type { Provider } from "../types.js";
import { AnthropicProvider } from "./anthropic.js";
import { GoogleProvider } from "./google.js";
import { OpenAIProvider } from "./openai.js";

export {
  ANTHROPIC_DEFAULT_BASE_URL,
  ANTHROPIC_DEFAULT_MODEL,
  ANTHROPIC_MESSAGES_API,
  type AnthropicCompat,
  type AnthropicModelOverride,
  type AnthropicOptions,
  AnthropicProvider,
  type BuildAnthropicParamsOptions,
  buildAnthropicParams,
  toAnthropicMessages,
} from "./anthropic.js";
export {
  type BuildGoogleParamsOptions,
  buildGoogleParams,
  buildGoogleStreamURL,
  GOOGLE_DEFAULT_BASE_URL,
  GOOGLE_DEFAULT_MODEL,
  GOOGLE_GENERATIVE_AI_API,
  type GoogleCompat,
  type GoogleContent,
  type GoogleModelOverride,
  type GoogleOptions,
  GoogleProvider,
  type GoogleWirePart,
  toGoogleContents,
} from "./google.js";
export {
  ALLOWED_IMAGE_MIME_TYPES,
  type AllowedImageMimeType,
  extractToolResultImages,
  MAX_IMAGE_BYTES,
  type ValidatedImage,
  validateImagePart,
} from "./media.js";
export {
  type BuildOpenAIParamsOptions,
  buildOpenAIParams,
  OPENAI_COMPLETIONS_API,
  OPENAI_DEFAULT_BASE_URL,
  OPENAI_DEFAULT_MODEL,
  type OpenAICompletionsCompat,
  type OpenAIModelOverride,
  type OpenAIOptions,
  OpenAIProvider,
  type ToOpenAIMessagesOptions,
  toOpenAIMessages,
} from "./openai.js";
export {
  type BuildOpenAIResponsesParamsOptions,
  buildOpenAIResponsesParams,
  OPENAI_RESPONSES_API,
  OPENAI_RESPONSES_DEFAULT_BASE_URL,
  OPENAI_RESPONSES_DEFAULT_MODEL,
  type OpenAIResponsesCompat,
  type OpenAIResponsesModelOverride,
  type OpenAIResponsesOptions,
  OpenAIResponsesProvider,
  toOpenAIResponsesInput,
} from "./openai-responses.js";
export { ScriptedProvider, type ScriptStep } from "./scripted.js";

/** Lazily constructs providers so a missing key for one vendor doesn't block the other. */
export class ProviderRegistry {
  private factories = new Map<string, () => Provider>();
  private cache = new Map<string, Provider>();
  private preparer?: () => Promise<void>;

  register(id: string, factory: () => Provider): this {
    this.factories.set(id, factory);
    this.cache.delete(id);
    return this;
  }

  unregister(id: string): boolean {
    this.cache.delete(id);
    return this.factories.delete(id);
  }

  has(id: string): boolean {
    return this.factories.has(id);
  }

  ids(): string[] {
    return [...this.factories.keys()];
  }

  /**
   * For a host that registers providers before it has all they need (e.g. keys it hasn't read yet):
   * `prepare` runs `preparer` until it is cleared with `undefined`.
   */
  setPreparer(preparer: (() => Promise<void>) | undefined): this {
    this.preparer = preparer;
    return this;
  }

  /** True while `prepare` still has something to do. */
  get needsPreparation(): boolean {
    return this.preparer !== undefined;
  }

  /** Finishes what the host put off, ahead of picking a provider by id with `get`. */
  async prepare(): Promise<void> {
    await this.preparer?.();
  }

  get(id: string): Provider {
    const cached = this.cache.get(id);
    if (cached) return cached;
    const factory = this.factories.get(id);
    if (!factory) throw new Error(`Unknown provider "${id}". Available: ${this.ids().join(", ")}`);
    const provider = factory();
    this.cache.set(id, provider);
    return provider;
  }
}

/**
 * Reads keys, endpoints and models from the environment. The CLI does not use this (its registry
 * comes from the encrypted vault in @albiagent/vault); test-live does.
 */
export function defaultRegistry(env: NodeJS.ProcessEnv = process.env): ProviderRegistry {
  return new ProviderRegistry()
    .register("anthropic", () => new AnthropicProvider({ model: env.ALBIAGENT_ANTHROPIC_MODEL }))
    .register("openai", () => {
      if (!env.OPENAI_API_KEY) throw new Error("OPENAI_API_KEY is not set");
      return new OpenAIProvider({
        apiKey: env.OPENAI_API_KEY,
        baseURL: env.OPENAI_BASE_URL,
        model: env.ALBIAGENT_OPENAI_MODEL,
      });
    })
    .register("google", () => {
      const apiKey = env.GEMINI_API_KEY || env.GOOGLE_API_KEY;
      if (!apiKey) throw new Error("GEMINI_API_KEY is not set");
      return new GoogleProvider({
        apiKey,
        baseURL: env.GOOGLE_GEMINI_BASE_URL,
        model: env.ALBIAGENT_GOOGLE_MODEL,
      });
    });
}
