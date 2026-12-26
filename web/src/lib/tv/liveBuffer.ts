import { t } from "@/i18n";
import { SETTING_DEFINITIONS, SETTING_KEYS } from "@/lib/settingsContract";
import { optionsFor } from "@/lib/settingsDisplay";

export const LIVE_BUFFER = SETTING_DEFINITIONS[SETTING_KEYS.TV_LIVE_BUFFER_SECONDS];

/** "Automatic", or "5 seconds extra": also for an amount this build does not offer. */
export function liveBufferLabel(seconds: number): string {
  return seconds > 0
    ? t("settings.liveBuffer.extra", { seconds })
    : t("settings.liveBuffer.automatic");
}

/** The amounts to choose from, with the stored one among them. */
export function liveBufferChoices(stored?: number): number[] {
  const offered = optionsFor(LIVE_BUFFER).map((option) => Number(option.value));
  return stored === undefined || offered.includes(stored)
    ? offered
    : [...offered, stored].sort((a, b) => a - b);
}
