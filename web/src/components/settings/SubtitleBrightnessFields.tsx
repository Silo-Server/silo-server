import { useId } from "react";
import { PercentInput } from "@/components/settings/PercentInput";
import { useT } from "@/i18n";
import type { SubtitleBrightness, SubtitleDynamicRange } from "@/lib/subtitleBrightness";

interface SubtitleBrightnessFieldsProps {
  value: SubtitleBrightness;
  disabled?: boolean;
  onChange: (range: SubtitleDynamicRange, value: number) => void;
}

export function SubtitleBrightnessFields({
  value,
  disabled,
  onChange,
}: SubtitleBrightnessFieldsProps) {
  const t = useT();
  const id = useId();
  const ranges = [
    [
      "sdr",
      t("web.settings.subtitleAppearance.brightness.sdrLabel"),
      t("web.settings.subtitleAppearance.brightness.sdrDescription"),
    ],
    [
      "hdr",
      t("web.settings.subtitleAppearance.brightness.hdrLabel"),
      t("web.settings.subtitleAppearance.brightness.hdrDescription"),
    ],
    [
      "dolbyVision",
      t("web.settings.subtitleAppearance.brightness.dolbyVisionLabel"),
      t("web.settings.subtitleAppearance.brightness.dolbyVisionDescription"),
    ],
  ] as const;

  return ranges.map(([range, label, description]) => {
    const inputId = `${id}-${range}`;
    const descriptionId = `${inputId}-description`;
    return (
      <div
        key={range}
        className="border-border/50 flex items-center justify-between gap-4 border-t pt-4 first:border-t-0 first:pt-0"
      >
        <div>
          <label htmlFor={inputId} className="text-sm font-medium">
            {label}
          </label>
          <p id={descriptionId} className="text-muted-foreground text-sm">
            {description}
          </p>
        </div>
        <PercentInput
          id={inputId}
          descriptionId={descriptionId}
          min={10}
          value={value[range]}
          disabled={disabled}
          onChange={(next) => onChange(range, next)}
        />
      </div>
    );
  });
}
