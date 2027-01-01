import type { AICapability, AIModel, AIProvider } from "@/hooks/queries/admin/aiProviders";
import type { MessageKey } from "@/i18n";

/** A kind of work a feature needs a model for, and the settings that pick it. */
export interface AIJob {
  capability: AICapability;
  label: MessageKey;
  providerKey: string;
  modelKey: string;
  /** The server's connection check for it. */
  check: string;
}

export const AI_JOBS = {
  text: {
    capability: "chat",
    label: "web.admin.settings.ai.jobs.text",
    providerKey: "ai.text_provider_id",
    modelKey: "ai.chat_model",
    check: "ai_chat",
  },
  speech: {
    capability: "speech",
    label: "web.admin.settings.ai.jobs.speech",
    providerKey: "ai.speech_provider_id",
    modelKey: "ai.asr_model",
    check: "ai_transcription",
  },
  embeddings: {
    capability: "embeddings",
    label: "web.admin.settings.ai.jobs.embeddings",
    providerKey: "recommendations.embedding_provider_id",
    modelKey: "recommendations.embedding_model",
    check: "recommendations_embedding",
  },
} as const satisfies Record<string, AIJob>;

export type AIJobName = keyof typeof AI_JOBS;

export interface AIFeature {
  key: string;
  job: AIJobName;
  label: MessageKey;
  about: MessageKey;
  /** Settings that make the feature reachable, and what to save for them. */
  with?: Record<string, string>;
}

export const AI_FEATURES: AIFeature[] = [
  {
    key: "recommendations.enabled",
    job: "embeddings",
    label: "web.setup.features.recommendations",
    about: "web.setup.ai.recommendationsDescription",
  },
  {
    key: "subtitle_ai.enabled",
    job: "text",
    label: "web.admin.settings.ai.features.translateSubtitles",
    about: "web.admin.settings.ai.features.translateSubtitlesDescription",
  },
  {
    key: "subtitle_ai.transcribe_enabled",
    job: "speech",
    label: "web.admin.settings.ai.features.createSubtitles",
    about: "web.admin.settings.ai.features.createSubtitlesDescription",
  },
  {
    key: "metadata_ai.enabled",
    job: "text",
    label: "web.admin.settings.ai.features.translateDescriptions",
    about: "web.setup.ai.descriptionsDescription",
    // Without it only an admin could start a translation, from another page.
    with: { "metadata_ai.on_view": "button" },
  },
];

/** Good, inexpensive models of the providers most people connect. */
const USUAL_MODELS = [
  "gpt-6-luna",
  "gemini-2.5-flash",
  "text-embedding-3-small",
  "gemini-embedding-001",
  "whisper-1",
  "whisper-large-v3-turbo",
];

/**
 * The model to start with: the saved one if this provider has it, then a usual
 * one, then the first it lists. Empty when the provider lists none that fit.
 */
export function startingModel(models: AIModel[], capability: AICapability, saved: string): string {
  const fitting = models.filter((model) => model.kind === capability).map((model) => model.id);
  if (fitting.includes(saved)) return saved;
  const usual = USUAL_MODELS.flatMap((name) =>
    // A gateway puts the maker in front, as in openai/whisper-1.
    fitting.filter((id) => id === name || id.endsWith(`/${name}`)),
  );
  return usual[0] ?? fitting[0] ?? "";
}

export function serves(provider: AIProvider, capability: AICapability): boolean {
  return provider.capabilities.includes(capability);
}
