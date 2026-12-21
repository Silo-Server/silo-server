import type { OnboardingStep } from "@/api/v2/onboarding";
import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";

type SettingSpec = NonNullable<OnboardingStep["settings"]>[number];

/** The keys step 1 shows, in the order the server lists them. */
export const HOW_YOU_WATCH_KEYS = [
  SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
  SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
  SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
  SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE,
  SETTING_KEYS.PLAYBACK_AUTO_SKIP_RECAP,
] as const satisfies readonly SettingKey[];

export type HowYouWatchKey = (typeof HOW_YOU_WATCH_KEYS)[number];

/**
 * A toggle's value after the switch moves: its second option when turned on.
 * Turned off, it goes back to the value it opened with when that was off
 * (intro skip "never" stays "never"), else to its first option.
 */
export function toggledValue(spec: SettingSpec, on: boolean, initial: string): string {
  const [off, onOption] = spec.options ?? [];
  if (on) return onOption?.value ?? "true";
  return initial !== onOption?.value ? initial : (off?.value ?? "false");
}
