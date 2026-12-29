import { useId } from "react";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useRestartKeys } from "@/hooks/useRestartKeys";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { SETTINGS_CONTROL_WIDTH, SETTINGS_NUMBER_WIDTH, SettingFieldRow } from "./SettingField";
import {
  MIN_RESUME_MINUTES_KEY,
  MIN_RESUME_PERCENT_KEY,
  MIN_RESUME_UNIT_KEY,
  MIN_RESUME_UNIT_MINUTES,
  MIN_RESUME_UNIT_PERCENT,
} from "./playbackSettings.keys";

type SettingsForm = Pick<
  ReturnType<typeof useSettingsForm>,
  "getValue" | "setValue" | "resetValue" | "isDirty"
>;

/**
 * "Show in Continue Watching after": a share of the runtime or a fixed time
 * into playback, never both. Each unit keeps its own saved value, so switching
 * back shows the number that was there before.
 */
export function MinResumeField({ form }: { form: SettingsForm }) {
  const t = useT();
  const restartKeys = useRestartKeys();
  const inputId = useId();
  const descriptionId = useId();
  const minutes = form.getValue(MIN_RESUME_UNIT_KEY) === MIN_RESUME_UNIT_MINUTES;
  const valueKey = minutes ? MIN_RESUME_MINUTES_KEY : MIN_RESUME_PERCENT_KEY;
  const value = form.getValue(valueKey);
  const keys = [MIN_RESUME_UNIT_KEY, valueKey];

  return (
    <SettingFieldRow
      label={t("web.admin.settings.playback.watch.minResume")}
      htmlFor={inputId}
      dirty={keys.some((key) => form.isDirty(key))}
      description={t("web.admin.settings.playback.watch.minResumeDescription")}
      descriptionId={descriptionId}
      restartRequired={keys.some((key) => restartKeys.has(key))}
    >
      <div className="flex w-full flex-wrap items-center justify-end gap-2 sm:w-auto sm:flex-nowrap">
        <Input
          id={inputId}
          type="number"
          min={1}
          max={minutes ? 60 : 99}
          value={value}
          onChange={(e) => form.setValue(valueKey, e.target.value)}
          className={cn("border-muted-foreground/25", SETTINGS_NUMBER_WIDTH)}
          aria-describedby={descriptionId}
        />
        <Select
          value={minutes ? MIN_RESUME_UNIT_MINUTES : MIN_RESUME_UNIT_PERCENT}
          onValueChange={(unit) => {
            // Drop an unsaved number typed under the unit being hidden, so
            // Save never sends a value the admin can no longer see.
            form.resetValue(valueKey);
            form.setValue(MIN_RESUME_UNIT_KEY, unit);
          }}
        >
          <SelectTrigger
            aria-label={t("web.admin.settings.playback.watch.minResumeUnit.label")}
            className={cn("border-muted-foreground/25", SETTINGS_CONTROL_WIDTH)}
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value={MIN_RESUME_UNIT_PERCENT}>
              {t("web.admin.settings.playback.watch.minResumeUnit.percent")}
            </SelectItem>
            <SelectItem value={MIN_RESUME_UNIT_MINUTES}>
              {/* Reads "1 minute" or "5 minutes" after the number box. */}
              {t("web.admin.settings.playback.watch.minResumeUnit.minutes", {
                count: Number(form.getValue(MIN_RESUME_MINUTES_KEY)) || 0,
              })}
            </SelectItem>
          </SelectContent>
        </Select>
      </div>
    </SettingFieldRow>
  );
}
