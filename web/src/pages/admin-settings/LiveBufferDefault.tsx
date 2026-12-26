import { useId } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import { captureProfileRequestContext } from "@/api/client";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useAdminServerSettings, useUpdateServerSetting } from "@/hooks/queries/admin/settings";
import { tvKeys } from "@/hooks/queries/tv";
import { useT } from "@/i18n";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { adminDefaultServerKey, storedAdminDefault } from "@/lib/settingsAdminDefaults";
import { liveBufferChoices, liveBufferLabel } from "@/lib/tv/liveBuffer";
import { SETTINGS_CONTROL_WIDTH, SettingFieldRow } from "./SettingField";

const KEY = SETTING_KEYS.TV_LIVE_BUFFER_SECONDS;
const SERVER_KEY = adminDefaultServerKey(KEY);

/**
 * The extra buffer of everyone who has not chosen their own. It is a general
 * server setting, not one of the page's, so it saves as soon as it changes, as
 * the other server defaults do.
 */
export function LiveBufferDefault() {
  const t = useT();
  const id = useId();
  const queryClient = useQueryClient();
  const settings = useAdminServerSettings();
  const update = useUpdateServerSetting(settings.data);
  const seconds = Number(storedAdminDefault(KEY, settings.data?.[SERVER_KEY]));
  return (
    <SettingFieldRow
      label={t("web.admin.tv.liveBuffer.label")}
      htmlFor={id}
      description={t("web.admin.tv.liveBuffer.help")}
      descriptionId={id + "-description"}
    >
      <Select
        value={settings.data ? String(seconds) : undefined}
        disabled={!settings.data || update.isPending}
        onValueChange={(next) =>
          update.mutate(
            { key: SERVER_KEY, value: next },
            {
              onSuccess: () => {
                toast.success(t("web.home.preferences.adminSaved"));
                void queryClient.invalidateQueries({
                  queryKey: tvKeys.capabilities(captureProfileRequestContext()?.profileId ?? null),
                });
              },
            },
          )
        }
      >
        <SelectTrigger
          id={id}
          className={SETTINGS_CONTROL_WIDTH}
          aria-describedby={id + "-description"}
        >
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {liveBufferChoices(seconds).map((choice) => (
            <SelectItem key={choice} value={String(choice)}>
              {liveBufferLabel(choice)}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </SettingFieldRow>
  );
}
