import { useSettingValue } from "@/hooks/queries/settingValues";
import { SETTING_KEYS } from "@/lib/settingsContract";

/**
 * Whether this viewer's player draws channel logos over the picture. False
 * until the server has said so: a logo they turned off to spare their screen
 * shows neither for a moment nor because the setting could not be read.
 */
export function useOnScreenLogos(): boolean {
  const { setting } = useSettingValue<boolean>(SETTING_KEYS.TV_ON_SCREEN_LOGOS);
  return setting?.value === true;
}
