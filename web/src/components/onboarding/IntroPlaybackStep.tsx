import { Link } from "react-router";
import type { OnboardingStep } from "@/api/v2/onboarding";
import { useEffectiveSettings } from "@/hooks/queries/settingValues";
import { useT, type MessageKey } from "@/i18n";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { cn } from "@/lib/utils";

type SettingSpec = NonNullable<OnboardingStep["settings"]>[number];

const SUBTITLE_LABELS: Record<string, MessageKey> = {
  auto: "web.onboarding.sheet.subtitles.auto",
  always: "web.onboarding.sheet.subtitles.always",
  off: "web.onboarding.sheet.subtitles.off",
};

interface IntroPlaybackStepProps {
  qualitySpec?: SettingSpec;
  subtitleSpec?: SettingSpec;
  quality: string;
  subtitles: string;
  onQuality: (value: string) => void;
  onSubtitles: (value: string) => void;
  disabled: boolean;
}

/** Step 1 of the introduction: the quality limit and the subtitle mode. */
export function IntroPlaybackStep({
  qualitySpec,
  subtitleSpec,
  quality,
  subtitles,
  onQuality,
  onSubtitles,
  disabled,
}: IntroPlaybackStepProps) {
  const t = useT();
  // Without a subtitle language Silo can't tell which track "Always on" or
  // "Only for foreign audio" should show; point to where it is chosen.
  const subtitleLanguage = useEffectiveSettings({
    keys: [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE],
    enabled: subtitleSpec !== undefined,
  });
  const languageValue = subtitleLanguage.data?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?.value;
  const needsSubtitleLanguage =
    subtitleLanguage.isSuccess && (typeof languageValue !== "string" || languageValue === "");
  // The highest quality an administrator's limit allows, if any.
  const qualityOptions = qualitySpec?.options ?? [];
  const maxIndex = qualitySpec?.max
    ? qualityOptions.findIndex((option) => option.value === qualitySpec.max)
    : -1;
  const maxOption = maxIndex >= 0 ? qualityOptions[maxIndex] : undefined;

  return (
    <>
      <p className="text-muted-foreground mt-2.5 text-sm leading-relaxed">
        {t("web.onboarding.sheet.intro")}
      </p>

      {qualitySpec ? (
        <fieldset className="mt-5" disabled={disabled}>
          <legend className="mb-2 text-sm font-medium">
            {t("web.onboarding.sheet.qualityLabel")}
          </legend>
          <div className="bg-secondary inline-flex flex-wrap gap-1 rounded-lg p-1">
            {(qualitySpec.options ?? []).map((option, index) => (
              <ChoiceButton
                key={option.value}
                selected={quality === option.value}
                // Above the profile's limit: shown, but not a choice.
                disabled={option.value !== "auto" && maxIndex >= 0 && index > maxIndex}
                onClick={() => onQuality(option.value)}
              >
                {option.value === "auto" ? t("web.onboarding.sheet.qualityAuto") : option.label}
              </ChoiceButton>
            ))}
          </div>
          {maxOption ? (
            <p className="text-muted-foreground mt-2 text-sm">
              {t("web.onboarding.sheet.qualityMax", { quality: maxOption.label })}
            </p>
          ) : null}
          {qualitySpec.device_override ? <DeviceOverrideNote /> : null}
        </fieldset>
      ) : null}

      {subtitleSpec ? (
        <fieldset className="mt-5" disabled={disabled}>
          <legend className="mb-2 text-sm font-medium">
            {t("web.onboarding.sheet.subtitlesLabel")}
          </legend>
          <div className="grid gap-1.5" role="radiogroup">
            {(subtitleSpec.options ?? []).map((option) => {
              const label = SUBTITLE_LABELS[option.value];
              const selected = subtitles === option.value;
              return (
                <button
                  key={option.value}
                  type="button"
                  role="radio"
                  aria-checked={selected}
                  onClick={() => onSubtitles(option.value)}
                  className={cn(
                    "flex items-center gap-3 rounded-lg px-3 py-2 text-start text-sm transition-colors",
                    selected ? "bg-secondary font-medium" : "hover:bg-secondary/50",
                  )}
                >
                  <span
                    className={cn(
                      "grid size-4 shrink-0 place-items-center rounded-full border",
                      selected ? "border-primary" : "border-border",
                    )}
                    aria-hidden="true"
                  >
                    {selected && <span className="bg-primary size-2 rounded-full" />}
                  </span>
                  {label ? t(label) : option.label}
                </button>
              );
            })}
          </div>
          {needsSubtitleLanguage && subtitles !== "off" ? (
            <p className="text-muted-foreground mt-2 text-sm">
              {t("web.onboarding.sheet.subtitleLanguageHint", {
                link: (chunks) => (
                  <Link to="/settings/subtitle-appearance" className="text-foreground underline">
                    {chunks}
                  </Link>
                ),
              })}
            </p>
          ) : null}
          {subtitleSpec.device_override ? <DeviceOverrideNote /> : null}
        </fieldset>
      ) : null}
    </>
  );
}

/** This device keeps its own value, which the profile-wide choice won't change. */
function DeviceOverrideNote() {
  const t = useT();
  return (
    <p className="text-muted-foreground mt-2 text-sm">
      {t("web.onboarding.sheet.deviceOverride", {
        link: (chunks) => (
          <Link to="/settings/devices" className="text-foreground underline">
            {chunks}
          </Link>
        ),
      })}
    </p>
  );
}

function ChoiceButton({
  selected,
  disabled,
  onClick,
  children,
}: {
  selected: boolean;
  disabled?: boolean;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      aria-pressed={selected}
      disabled={disabled}
      onClick={onClick}
      className={cn(
        "rounded-md px-3.5 py-1.5 text-sm font-medium transition-colors disabled:opacity-50",
        selected
          ? "bg-card text-foreground shadow-sm"
          : "text-muted-foreground hover:text-foreground",
      )}
    >
      {children}
    </button>
  );
}
