import { toast } from "sonner";

import { SettingsGroup } from "@/components/settings/SettingsGroup";
import { SettingRow } from "@/components/settings/SettingRow";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import {
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
} from "@/hooks/queries/settingValues";
import { useLiveBufferDefault, useLiveTVAvailable } from "@/hooks/queries/tv";
import { useT } from "@/i18n";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { settingDescription, settingLabel } from "@/lib/settingsText";
import { LIVE_BUFFER, liveBufferChoices, liveBufferLabel } from "@/lib/tv/liveBuffer";

import { OnScreenLogosSetting } from "./OnScreenLogosSetting";

const KEY = SETTING_KEYS.TV_LIVE_BUFFER_SECONDS;
const SERVER_DEFAULT = "server";

/**
 * How channels play for a profile that has Live TV. The extra buffer live
 * channels start with is applied by the server when a channel is opened, and
 * is shown to a profile that has live channels on a server that knows it.
 */
export function LiveTVPlaybackSettings() {
  const t = useT();
  const serverDefault = useLiveBufferDefault();
  const { available } = useLiveTVAvailable();
  const capabilities = useSettingsCapabilities();
  const hasLogos = settingsCapabilitiesSupportKey(
    capabilities.data,
    SETTING_KEYS.TV_ON_SCREEN_LOGOS,
  );
  if (!available || (serverDefault === undefined && !hasLogos)) return null;
  return (
    <SettingsGroup title={t("web.tv.title")}>
      {serverDefault !== undefined ? <LiveBufferRow serverDefault={serverDefault} /> : null}
      {hasLogos ? <OnScreenLogosSetting /> : null}
    </SettingsGroup>
  );
}

function LiveBufferRow({ serverDefault }: { serverDefault: number }) {
  const t = useT();
  const { data: effective } = useEffectiveSettings({ keys: [KEY] });
  const { save, reset, isSaving } = useProfileDefaultWriter(effective);
  const setting = effective?.[KEY];
  const own = setting && setting.source !== "default" ? Number(setting.value) : undefined;
  return (
    <SettingRow
      label={settingLabel(LIVE_BUFFER)}
      description={settingDescription(LIVE_BUFFER)}
      control={(id) => (
        <Select
          value={setting ? (own === undefined ? SERVER_DEFAULT : String(own)) : undefined}
          disabled={!setting || isSaving}
          onValueChange={(next) =>
            (next === SERVER_DEFAULT ? reset(KEY) : save(KEY, Number(next))).catch(() =>
              toast.error(t("web.settings.playback.saveFailed")),
            )
          }
        >
          <SelectTrigger id={id} className="w-full sm:w-[220px]">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value={SERVER_DEFAULT}>
              {t("settings.liveBuffer.serverDefault", { value: liveBufferLabel(serverDefault) })}
            </SelectItem>
            {liveBufferChoices(own).map((seconds) => (
              <SelectItem key={seconds} value={String(seconds)}>
                {liveBufferLabel(seconds)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
    />
  );
}
