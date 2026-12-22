import { StaleApiRequestContextError } from "@/api/client";
import { SettingRow } from "@/components/settings/SettingRow";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import { useEffectiveSettings } from "@/hooks/queries/settingValues";
import { useT } from "@/i18n";
import { bitrateSelectChoices } from "@/lib/bitrateOptions";
import { SETTING_DEFINITIONS, SETTING_KEYS } from "@/lib/settingsContract";
import { optionsFor } from "@/lib/settingsDisplay";
import { settingLabel } from "@/lib/settingsText";
import { normalizeQualityPreferenceV3 } from "@/player/protocol-v3";
import { toast } from "sonner";

// Radix Select cannot represent "" as an item value, so the unset entry needs
// a sentinel that never collides with a stored bitrate.
const NO_BITRATE_LIMIT = "__no_limit__";

/**
 * Quality is the same two settings every other surface edits.
 *
 * The server stores a resolution cap and a bandwidth cap independently, and
 * the device screen already presents them as two controls. Offering the same
 * two rows here means a device override reads as an override of something the
 * user can see, rather than of half a compound preset — and combinations no
 * preset covered ("Auto but capped at 40 Mbps" for a remote box) become
 * expressible instead of rendering as a disabled "custom" entry.
 *
 * A stored "original" is shown as Auto: the contract keeps it as a deprecated
 * value that means the same thing, and no longer offers it.
 */
export function PlaybackQualitySetting() {
  const t = useT();
  const { data: effective } = useEffectiveSettings({
    keys: [SETTING_KEYS.PLAYBACK_PREFERRED_QUALITY, SETTING_KEYS.PLAYBACK_MAX_BITRATE_KBPS],
  });
  const { save, reset, isSaving } = useProfileDefaultWriter(effective);

  const qualityDefinition = SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_PREFERRED_QUALITY];
  const bitrateDefinition = SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_MAX_BITRATE_KBPS];

  const resolution = normalizeQualityPreferenceV3(
    (effective?.[SETTING_KEYS.PLAYBACK_PREFERRED_QUALITY]?.value ??
      qualityDefinition.defaultValue) as string,
  );
  const bitrate = effective?.[SETTING_KEYS.PLAYBACK_MAX_BITRATE_KBPS]?.value as
    | number
    | null
    | undefined;
  const bitrateValue = bitrate == null ? "" : String(bitrate);
  const bitrateChoices = bitrateSelectChoices(
    bitrateDefinition,
    bitrateValue,
    t("web.settings.value.noLimit"),
  );

  return (
    <>
      <SettingRow
        label={settingLabel(qualityDefinition)}
        description={
          resolution === "auto"
            ? t("web.settings.playback.quality.autoDescription")
            : t("web.settings.playback.quality.description")
        }
        control={(id) => (
          <Select
            value={resolution}
            disabled={isSaving}
            onValueChange={(value) =>
              save(SETTING_KEYS.PLAYBACK_PREFERRED_QUALITY, value).catch((error: unknown) => {
                if (!(error instanceof StaleApiRequestContextError)) {
                  toast.error(t("web.settings.playback.quality.saveFailed"));
                }
              })
            }
          >
            <SelectTrigger id={id} className="w-full sm:w-[220px]">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {optionsFor(qualityDefinition).map((option) => (
                <SelectItem key={option.value} value={option.value}>
                  {option.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      />

      <SettingRow
        label={settingLabel(bitrateDefinition)}
        description={t("web.settings.playback.maxBitrate.description")}
        control={(id) => (
          <Select
            value={bitrateValue === "" ? NO_BITRATE_LIMIT : bitrateValue}
            disabled={isSaving}
            onValueChange={(next) => {
              // "No limit" clears the rows rather than storing a sentinel, so
              // "no cap" stays the absence of a value at every layer. The reset
              // clears the device row too — otherwise an override would keep
              // capping playback after this control said it did not.
              const request =
                next === NO_BITRATE_LIMIT
                  ? reset(SETTING_KEYS.PLAYBACK_MAX_BITRATE_KBPS)
                  : save(SETTING_KEYS.PLAYBACK_MAX_BITRATE_KBPS, Number(next));
              request.catch((error: unknown) => {
                if (!(error instanceof StaleApiRequestContextError)) {
                  toast.error(t("web.settings.playback.maxBitrate.saveFailed"));
                }
              });
            }}
          >
            <SelectTrigger id={id} className="w-full sm:w-[220px]">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {bitrateChoices.map((choice) => (
                <SelectItem
                  key={choice.value || NO_BITRATE_LIMIT}
                  value={choice.value === "" ? NO_BITRATE_LIMIT : choice.value}
                >
                  {choice.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      />
    </>
  );
}
