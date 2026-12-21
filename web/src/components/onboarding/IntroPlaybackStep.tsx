import { useId } from "react";
import { Link } from "react-router";
import type { OnboardingStep } from "@/api/v2/onboarding";
import { LanguageSelect } from "@/components/settings/LanguageSelect";
import { SelectItem } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useT, type MessageKey } from "@/i18n";
import { languagePickerValue, namedLanguageOptionsFor } from "@/lib/languageOptions";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { settingUnsetLabel } from "@/lib/settingsText";
import { cn } from "@/lib/utils";
import { toggledValue, type HowYouWatchKey } from "./howYouWatch";

type SettingSpec = NonNullable<OnboardingStep["settings"]>[number];

/** The unset language, as the pickers below spell it. */
const UNSET = "none";

const SUBTITLE_LABELS: Record<string, MessageKey> = {
  auto: "web.onboarding.sheet.subtitles.auto",
  always: "web.onboarding.sheet.subtitles.always",
  off: "web.onboarding.sheet.subtitles.off",
};

const SKIP_LABELS: Partial<Record<HowYouWatchKey, MessageKey>> = {
  [SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE]: "web.onboarding.sheet.skipIntros",
  [SETTING_KEYS.PLAYBACK_AUTO_SKIP_RECAP]: "web.onboarding.sheet.skipRecaps",
};

interface IntroPlaybackStepProps {
  /** The sheet's How you watch specs; any other key is ignored. */
  specs: readonly SettingSpec[];
  /** The current choice per key; "" is an unset language. */
  values: Partial<Record<HowYouWatchKey, string>>;
  /** The values the sheet opened with, so a toggle turned back off restores its own. */
  initial: Partial<Record<HowYouWatchKey, string>>;
  onChange: (key: HowYouWatchKey, value: string) => void;
  disabled: boolean;
}

/**
 * Step 1 of the introduction, How you watch: the audio language, when
 * subtitles show and in which language, and, where the server has markers,
 * skipping intros and recaps. Quality is never asked here.
 */
export function IntroPlaybackStep({
  specs,
  values,
  initial,
  onChange,
  disabled,
}: IntroPlaybackStepProps) {
  const t = useT();
  const spec = (key: HowYouWatchKey) => specs.find((s) => s.key === key);
  const audio = spec(SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE);
  const mode = spec(SETTING_KEYS.PLAYBACK_SUBTITLE_MODE);
  const subtitleLanguage = spec(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE);
  const skips = [SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE, SETTING_KEYS.PLAYBACK_AUTO_SKIP_RECAP]
    .map((key) => spec(key))
    .filter((s): s is SettingSpec => s !== undefined);
  const subtitles = values[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE] ?? "";

  return (
    <>
      <p className="text-muted-foreground mt-2.5 text-sm leading-relaxed">
        {t("web.onboarding.sheet.intro")}
      </p>
      <h3 className="mt-5 text-sm font-semibold">{t("web.onboarding.sheet.howYouWatch")}</h3>

      {audio ? (
        <LanguageField
          settingKey={SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE}
          label={t("web.onboarding.sheet.audioLanguageLabel")}
          spec={audio}
          value={values[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE] ?? ""}
          onChange={(value) => onChange(SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE, value)}
          disabled={disabled}
        />
      ) : null}

      {mode ? (
        <fieldset className="mt-4" disabled={disabled}>
          <legend className="mb-2 text-sm font-medium">
            {t("web.onboarding.sheet.subtitlesLabel")}
          </legend>
          <div className="grid gap-1.5" role="radiogroup">
            {(mode.options ?? []).map((option) => {
              const label = SUBTITLE_LABELS[option.value];
              const selected = subtitles === option.value;
              return (
                <button
                  key={option.value}
                  type="button"
                  role="radio"
                  aria-checked={selected}
                  onClick={() => onChange(SETTING_KEYS.PLAYBACK_SUBTITLE_MODE, option.value)}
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
          {mode.device_override ? <DeviceOverrideNote /> : null}
        </fieldset>
      ) : null}

      {subtitleLanguage && subtitles !== "off" ? (
        <LanguageField
          settingKey={SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE}
          label={t("web.onboarding.sheet.subtitleLanguageLabel")}
          spec={subtitleLanguage}
          value={values[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE] ?? ""}
          onChange={(value) => onChange(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, value)}
          disabled={disabled}
        />
      ) : null}

      {skips.length > 0 ? (
        <fieldset className="mt-4" disabled={disabled}>
          <legend className="mb-2 text-sm font-medium">
            {t("web.onboarding.sheet.skipLabel")}
          </legend>
          <div className="grid gap-2">
            {skips.map((skip) => {
              const key = skip.key as HowYouWatchKey;
              const label = SKIP_LABELS[key];
              return (
                <SkipSwitch
                  key={key}
                  label={label ? t(label) : (skip.label ?? key)}
                  checked={values[key] === skip.options?.[1]?.value}
                  onCheckedChange={(on) =>
                    onChange(key, toggledValue(skip, on, initial[key] ?? ""))
                  }
                  disabled={disabled}
                  deviceOverride={skip.device_override === true}
                />
              );
            })}
          </div>
        </fieldset>
      ) : null}
    </>
  );
}

/** A language picker with its unset choice first ("Original language", "None"). */
function LanguageField({
  settingKey,
  label,
  spec,
  value,
  onChange,
  disabled,
}: {
  settingKey: SettingKey;
  label: string;
  spec: SettingSpec;
  value: string;
  onChange: (value: string) => void;
  disabled: boolean;
}) {
  const id = useId();
  const picked = languagePickerValue(settingKey, value || null);
  const unsetLabel = settingUnsetLabel(SETTING_DEFINITIONS[settingKey]);
  return (
    <div className="mt-4">
      <label htmlFor={id} className="mb-2 block text-sm font-medium">
        {label}
      </label>
      <LanguageSelect
        id={id}
        value={picked ?? UNSET}
        options={namedLanguageOptionsFor(settingKey, picked)}
        disabled={disabled}
        placeholder={unsetLabel}
        className="w-full"
        onValueChange={(next) => onChange(next === UNSET ? "" : next)}
      >
        <SelectItem value={UNSET}>{unsetLabel}</SelectItem>
      </LanguageSelect>
      {spec.device_override ? <DeviceOverrideNote /> : null}
    </div>
  );
}

function SkipSwitch({
  label,
  checked,
  onCheckedChange,
  disabled,
  deviceOverride,
}: {
  label: string;
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
  disabled: boolean;
  deviceOverride: boolean;
}) {
  const id = useId();
  return (
    <div>
      <div className="flex items-center justify-between gap-3">
        <label htmlFor={id} className="text-sm">
          {label}
        </label>
        <Switch id={id} checked={checked} onCheckedChange={onCheckedChange} disabled={disabled} />
      </div>
      {deviceOverride ? <DeviceOverrideNote /> : null}
    </div>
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
