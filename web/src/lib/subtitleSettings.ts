import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";

const MODE = SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;
const LANGUAGE = SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE;
const FALLBACK = SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE;

/** The settings that choose a subtitle track, in the order every screen shows them. */
const SELECTION_ORDER: readonly string[] = [
  MODE,
  LANGUAGE,
  FALLBACK,
  SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES,
] satisfies SettingKey[];

/**
 * Puts the settings that choose a subtitle track together, in their shared
 * order, where the first of them stands. Everything else keeps its order.
 */
export function withSubtitleSettingsInOrder<T>(
  items: readonly T[],
  keyOf: (item: T) => string,
): T[] {
  const isSelection = (item: T) => SELECTION_ORDER.includes(keyOf(item));
  const selection = items
    .filter(isSelection)
    .sort((a, b) => SELECTION_ORDER.indexOf(keyOf(a)) - SELECTION_ORDER.indexOf(keyOf(b)));
  const first = items.findIndex(isSelection);
  return items.flatMap((item, index) => {
    if (index === first) return selection;
    return isSelection(item) ? [] : [item];
  });
}

/**
 * Whether nothing would use [key]: a subtitle language while subtitles are Off,
 * or a fallback with no preferred language. Pass the values in effect where the
 * setting is edited, and undefined for one that isn't known.
 */
export function isSubtitleSettingUnused(
  key: string,
  inEffect: { mode: unknown; language: unknown },
): boolean {
  if (key !== LANGUAGE && key !== FALLBACK) return false;
  if (inEffect.mode === "off") return true;
  return key === FALLBACK && (inEffect.language === null || inEffect.language === "");
}
