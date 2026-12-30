import { useSettingValue } from "@/hooks/queries/settingValues";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { deviceTimeZone, isUsableTimeZone } from "@/lib/datetime";

/**
 * The zone Live TV shows times in. `tv.timezone` defaults to `UTC`, which no
 * viewer chose: until the profile picks a zone, this device's zone reads
 * better, and the setting's source tells the two apart.
 */
export function useTVTimeZone(): {
  /** The IANA zone to format times in. */
  timeZone: string;
  /** The zone the profile picked, or null while it follows the device. */
  chosen: string | null;
} {
  const setting = useSettingValue<string>(SETTING_KEYS.TV_TIMEZONE);
  const chosen =
    setting.source !== "default" && isUsableTimeZone(setting.value) ? setting.value : null;
  return { timeZone: chosen ?? deviceTimeZone(), chosen };
}
