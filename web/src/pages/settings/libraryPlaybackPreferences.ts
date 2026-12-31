import type { EffectiveSettingsMap, SettingIdentity } from "@/hooks/queries/settingValues";
import { t } from "@/i18n";
import { getLanguageName } from "@/lib/languageNames";
import { languagePickerValue } from "@/lib/languageOptions";
import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { optionsFor } from "@/lib/settingsDisplay";
import { SETTING_DEFINITIONS } from "@/lib/settingsContract";
import { settingUnsetLabel } from "@/lib/settingsText";

export const INHERIT_VALUE = "inherit";
export const NONE_VALUE = "none";
export const DEFAULT_SUBTITLE_MODE = "auto";
export const DEFAULT_SHOW_FORCED_SUBTITLES = true;

/**
 * Behavior modes, from the contract rather than a parallel literal list, with
 * labels in the current interface language (so call it at render).
 */
export function subtitleModeOptions() {
  return optionsFor(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]);
}

/** "Original language": the contract's label for an unset audio language. */
function originalAudioLanguageLabel() {
  return settingUnsetLabel(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE]);
}

/** "None": the contract's label for an unset subtitle language. */
function noSubtitleLanguageLabel() {
  return settingUnsetLabel(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]);
}

/**
 * The playback preferences a library can override. All are declared
 * at profile_library in the manifest, resolving above the device and profile
 * rows and below a per-series choice.
 *
 * The fallback subtitle language is overridable too, but it is newer than the
 * others and an older server rejects it, so useWithFallbackSubtitleLanguage
 * reads it separately.
 */
export const LIBRARY_PLAYBACK_KEYS: SettingKey[] = [
  SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
  SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
  SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
  SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES,
];

/** The identity a per-library write addresses. */
export function libraryScope(libraryId: number): SettingIdentity {
  return { scope: "profile_library", libraryId };
}

export type LibraryPlaybackEditorState = {
  audioLanguage: string;
  subtitleLanguage: string;
  fallbackSubtitleLanguage: string;
  subtitleMode: string;
  showForcedSubtitles: string;
};

/** One canonical write implied by an editor change: a set, or a clear. */
export interface LibraryPlaybackMutation {
  key: SettingKey;
  /** Absent means "clear the row at this scope so the library inherits again". */
  value?: unknown;
}

export function getLanguageLabel(code: string) {
  if (!code) {
    return code;
  }
  return getLanguageName(code);
}

export function getSubtitleModeLabel(mode: string) {
  return subtitleModeOptions().find((option) => option.value === mode)?.label ?? mode;
}

export function getAudioLanguageLabel(value: string) {
  return value === "" || value === NONE_VALUE
    ? originalAudioLanguageLabel()
    : getLanguageLabel(value);
}

export function getForcedSubtitlesLabel(value: string) {
  return value === "on" ? t("web.settings.library.on") : t("web.settings.library.off");
}

export function buildLibraryPlaybackSummaryFromState(state: LibraryPlaybackEditorState) {
  const parts: string[] = [];

  if (state.audioLanguage !== INHERIT_VALUE) {
    parts.push(
      t("web.settings.library.summary.audio", {
        language: getAudioLanguageLabel(state.audioLanguage),
      }),
    );
  }
  if (state.subtitleLanguage !== INHERIT_VALUE) {
    parts.push(
      t("web.settings.library.summary.subtitles", {
        language:
          state.subtitleLanguage === NONE_VALUE
            ? noSubtitleLanguageLabel()
            : getLanguageLabel(state.subtitleLanguage),
      }),
    );
  }
  if (state.fallbackSubtitleLanguage !== INHERIT_VALUE) {
    parts.push(
      t("web.settings.library.summary.fallbackSubtitles", {
        language:
          state.fallbackSubtitleLanguage === NONE_VALUE
            ? noSubtitleLanguageLabel()
            : getLanguageLabel(state.fallbackSubtitleLanguage),
      }),
    );
  }
  if (state.subtitleMode !== INHERIT_VALUE) {
    parts.push(
      t("web.settings.library.summary.behavior", {
        mode: getSubtitleModeLabel(state.subtitleMode),
      }),
    );
  }
  if (state.showForcedSubtitles !== INHERIT_VALUE) {
    parts.push(
      t("web.settings.library.summary.forcedSubtitles", {
        value: getForcedSubtitlesLabel(state.showForcedSubtitles),
      }),
    );
  }

  return parts.length > 0 ? parts.join(" • ") : t("web.settings.library.summary.profileDefaults");
}

/**
 * Reads the editor state for one library out of a resolved settings map.
 *
 * The distinction the editor needs — "this library overrides the value" versus
 * "it inherits" — is the resolved source, not the value: a library row holding
 * the same value as the profile is still an override, and a library row holding
 * null is an explicit "no preferred language" (or, for audio, "Original language")
 * rather than an absent choice. Reading
 * source rather than comparing values is what keeps those three cases apart.
 */
export function createLibraryPlaybackEditorState(
  effective: EffectiveSettingsMap | undefined,
): LibraryPlaybackEditorState {
  const overridden = (key: SettingKey) =>
    effective?.[key]?.source === "profile_library" ? effective[key] : undefined;

  const audio = overridden(SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE);
  // x-silo-original equals the null "Original language" row.
  const audioValue = languagePickerValue(
    SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
    audio?.value as string | null | undefined,
  );
  const subtitleLanguage = overridden(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE);
  const fallbackLanguage = overridden(SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE);
  const subtitleMode = overridden(SETTING_KEYS.PLAYBACK_SUBTITLE_MODE);
  const forced = overridden(SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES);

  return {
    audioLanguage: audioValue ?? (audio ? NONE_VALUE : INHERIT_VALUE),
    subtitleLanguage:
      (subtitleLanguage?.value as string | null) ?? (subtitleLanguage ? NONE_VALUE : INHERIT_VALUE),
    fallbackSubtitleLanguage:
      (fallbackLanguage?.value as string | null) ?? (fallbackLanguage ? NONE_VALUE : INHERIT_VALUE),
    subtitleMode: (subtitleMode?.value as string | undefined) ?? INHERIT_VALUE,
    showForcedSubtitles:
      forced === undefined ? INHERIT_VALUE : (forced.value as boolean) ? "on" : "off",
  };
}

export function hasLibraryPlaybackOverride(state: LibraryPlaybackEditorState) {
  return (
    state.audioLanguage !== INHERIT_VALUE ||
    state.subtitleLanguage !== INHERIT_VALUE ||
    state.fallbackSubtitleLanguage !== INHERIT_VALUE ||
    state.subtitleMode !== INHERIT_VALUE ||
    state.showForcedSubtitles !== INHERIT_VALUE
  );
}

/**
 * Write only changed fields. In particular, editing subtitles must leave an
 * existing audio alias intact even though the editor displays it as null.
 */
export function buildLibraryPlaybackMutations(
  state: LibraryPlaybackEditorState,
  previous: LibraryPlaybackEditorState,
): LibraryPlaybackMutation[] {
  const mutations: LibraryPlaybackMutation[] = [];
  if (state.audioLanguage !== previous.audioLanguage) {
    mutations.push(planLanguage(SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE, state.audioLanguage));
  }
  if (state.subtitleLanguage !== previous.subtitleLanguage) {
    mutations.push(planLanguage(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, state.subtitleLanguage));
  }
  if (state.fallbackSubtitleLanguage !== previous.fallbackSubtitleLanguage) {
    mutations.push(
      planLanguage(
        SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE,
        state.fallbackSubtitleLanguage,
      ),
    );
  }
  if (state.subtitleMode !== previous.subtitleMode) {
    mutations.push({
      key: SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
      value: state.subtitleMode === INHERIT_VALUE ? undefined : state.subtitleMode,
    });
  }
  if (state.showForcedSubtitles !== previous.showForcedSubtitles) {
    mutations.push({
      key: SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES,
      value:
        state.showForcedSubtitles === INHERIT_VALUE
          ? undefined
          : state.showForcedSubtitles === "on",
    });
  }
  return mutations;
}

// A language field has three states, and the contract spells each differently:
// inherit is no row, "None" (audio: "Original language") is a stored null, and
// a code is a stored tag.
function planLanguage(key: SettingKey, value: string): LibraryPlaybackMutation {
  if (value === INHERIT_VALUE) return { key };
  if (value === NONE_VALUE) return { key, value: null };
  return { key, value };
}

export function buildInheritedLanguageLabel(_value: string) {
  return t("web.settings.library.profileDefault");
}

export function buildInheritedSubtitleLanguageLabel(_value: string) {
  return t("web.settings.library.profileDefault");
}

export function buildInheritedSubtitleModeLabel(_value: string) {
  return t("web.settings.library.profileDefault");
}

export function buildInheritedShowForcedSubtitlesLabel(_value: boolean | undefined) {
  return t("web.settings.library.profileDefault");
}

export function getProfileDefaultLanguageHint(value: string | null | undefined) {
  const language = languagePickerValue(SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE, value);
  return t("web.settings.library.defaultHint", {
    value: getAudioLanguageLabel(language ?? ""),
  });
}

export function getProfileDefaultSubtitleLanguageHint(value: string | null | undefined) {
  return t("web.settings.library.defaultHint", {
    value: value ? getLanguageLabel(value) : noSubtitleLanguageLabel(),
  });
}

export function getProfileDefaultSubtitleModeHint(value: string | null | undefined) {
  return t("web.settings.library.defaultHint", {
    value: getSubtitleModeLabel(value || DEFAULT_SUBTITLE_MODE),
  });
}

export function getProfileDefaultForcedSubtitlesHint(value: boolean | undefined) {
  return t("web.settings.library.defaultHint", {
    value: getForcedSubtitlesLabel((value ?? DEFAULT_SHOW_FORCED_SUBTITLES) ? "on" : "off"),
  });
}
