import { SETTING_KEYS } from "@/lib/settingsContract";

/** Whether Always on has no language to choose subtitles by, so it shows none. */
export function alwaysOnNeedsLanguage(mode: unknown, language: unknown): boolean {
  return mode === "always" && !language;
}

/**
 * Whether to say that no preferred subtitle language applies. Off doesn't use
 * one, and an unknown behavior may be Off.
 */
export function lacksSubtitleLanguage(mode: unknown, language: unknown): boolean {
  return (mode === "auto" || mode === "always") && !language;
}

/**
 * The row that says no preferred subtitle language applies, in a list that may
 * hold only stored settings: the language's own, or else the behavior's.
 */
export function subtitleLanguageNoteKey(keys: readonly string[]): string {
  return keys.includes(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE)
    ? SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE
    : SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;
}
