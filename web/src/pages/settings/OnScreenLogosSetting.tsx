import { toast } from "sonner";

import { SettingRow } from "@/components/settings/SettingRow";
import { Switch } from "@/components/ui/switch";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import { useEffectiveSettings } from "@/hooks/queries/settingValues";
import { useT } from "@/i18n";
import { SETTING_DEFINITIONS, SETTING_KEYS } from "@/lib/settingsContract";
import { settingDescription, settingLabel } from "@/lib/settingsText";

const KEY = SETTING_KEYS.TV_ON_SCREEN_LOGOS;

/** Whether the player draws channel logos over the picture, for every channel. */
export function OnScreenLogosSetting() {
  const t = useT();
  const { data: effective } = useEffectiveSettings({ keys: [KEY] });
  const { save, isSaving } = useProfileDefaultWriter(effective);
  const setting = effective?.[KEY];
  return (
    <SettingRow
      label={settingLabel(SETTING_DEFINITIONS[KEY])}
      description={settingDescription(SETTING_DEFINITIONS[KEY])}
      control={(id) => (
        <Switch
          id={id}
          checked={setting ? setting.value === true : true}
          disabled={!setting || isSaving}
          onCheckedChange={(shown) =>
            save(KEY, shown).catch(() => toast.error(t("web.settings.playback.saveFailed")))
          }
        />
      )}
    />
  );
}
