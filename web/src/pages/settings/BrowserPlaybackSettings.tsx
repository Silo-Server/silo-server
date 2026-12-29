import { useState } from "react";
import { SettingRow } from "@/components/settings/SettingRow";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useT } from "@/i18n";
import { formatFileSize } from "@/lib/mediaFormat";
import {
  DISK_BUFFER_CHOICES,
  diskBufferLimitBytes,
  diskBufferSupported,
  setDiskBufferLimitBytes,
} from "@/player/diskBuffer/settings";
import { isBrowserDecodingEnabled, setBrowserDecodingEnabled } from "@/player/engine/settings";

/**
 * Stored in this browser only: whether it can decode a file depends on the
 * browser and the GPU, and room for a disk buffer on the computer, not on the
 * profile.
 */
export function BrowserPlaybackSettings() {
  const t = useT();
  const [enabled, setEnabled] = useState(isBrowserDecodingEnabled);
  return (
    <SettingsGroup
      title={t("web.settings.playback.browser.title")}
      description={t("web.settings.playback.browser.description")}
    >
      <SettingRow
        label={t("web.settings.playback.browser.decodeLabel")}
        description={t("web.settings.playback.browser.decodeDescription")}
        control={(id) => (
          <Switch
            id={id}
            checked={enabled}
            onCheckedChange={(checked) => {
              setBrowserDecodingEnabled(checked);
              setEnabled(checked);
            }}
          />
        )}
      />
      {diskBufferSupported() && <DiskBufferRow />}
    </SettingsGroup>
  );
}

function DiskBufferRow() {
  const t = useT();
  const [limit, setLimit] = useState(diskBufferLimitBytes);
  return (
    <SettingRow
      label={t("web.settings.playback.browser.diskBufferLabel")}
      description={t("web.settings.playback.browser.diskBufferDescription")}
      control={(id) => (
        <Select
          value={String(limit)}
          onValueChange={(value) => {
            setDiskBufferLimitBytes(Number(value));
            setLimit(Number(value));
          }}
        >
          <SelectTrigger id={id} className="w-full sm:w-[220px]">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {DISK_BUFFER_CHOICES.map((bytes) => (
              <SelectItem key={bytes} value={String(bytes)}>
                {bytes === 0
                  ? t("web.settings.playback.browser.diskBufferOff")
                  : formatFileSize(bytes, { trimZeroDecimal: true })}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      )}
    />
  );
}
