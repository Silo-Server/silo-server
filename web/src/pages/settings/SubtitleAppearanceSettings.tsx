import { useId, useState, type ReactNode } from "react";
import { Minus, Plus } from "lucide-react";
import { PageHeader } from "@/components/page/PageHeader";
import { PercentInput } from "@/components/settings/PercentInput";
import { SubtitleBrightnessFields } from "@/components/settings/SubtitleBrightnessFields";
import { useSubtitleBrightnessSetting } from "@/hooks/queries/subtitleBrightness";
import {
  type SubtitleBrightness,
  type SubtitleDynamicRange,
  subtitleBrightnessFilter,
} from "@/lib/subtitleBrightness";
import { ProfileDefaultOverrideClearError } from "@/hooks/queries/profileDefaults";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import { LanguageSelect } from "@/components/settings/LanguageSelect";
import { MetadataLanguageSetting } from "@/components/settings/MetadataLanguageSetting";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useSubtitleAppearanceSetting } from "@/hooks/queries/subtitleAppearance";
import { SUBTITLE_SYNC_MAX_MS, useSubtitleSyncSetting } from "@/hooks/queries/subtitleSync";
import { useEffectiveSettings } from "@/hooks/queries/settingValues";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { numberText, useT } from "@/i18n";
import { optionsFor } from "@/lib/settingsDisplay";
import { settingLabel, settingUnsetLabel } from "@/lib/settingsText";
import { namedLanguageOptionsFor } from "@/lib/languageOptions";
import {
  normalizeMetadataLanguageOverrides,
  type MetadataLanguageOverrides,
} from "@/lib/metadataLanguagePreferences";
import { SETTING_DEFINITIONS } from "@/lib/settingsContract";
import {
  BACKGROUND_STYLE_OPTIONS,
  BG_COLOR_PALETTE,
  computeSubtitleStyles,
  FONT_COLOR_PALETTE,
  FONT_FAMILY_OPTIONS,
  FONT_SIZE_OPTIONS,
  POSITION_OPTIONS,
} from "@/lib/subtitleAppearance";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";
import { toast } from "sonner";

import { ResetButton } from "./ResetButton";

/* Languages, subtitle behavior and subtitle appearance are profile preferences. */

/** Read in one batch: the language and subtitle rows want every key at once. */
const PROFILE_KEYS: SettingKey[] = [
  SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
  SETTING_KEYS.CATALOG_METADATA_LANGUAGE,
  SETTING_KEYS.CATALOG_METADATA_LANGUAGE_OVERRIDES,
  SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
  SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
  SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES,
];

interface ColorPaletteProps {
  colors: { hex: string; label: string }[];
  selected: string;
  onChange: (hex: string) => void;
  disabled?: boolean;
  labelId?: string;
  descriptionId?: string;
}

function ColorPalette({
  colors,
  selected,
  onChange,
  disabled,
  labelId,
  descriptionId,
}: ColorPaletteProps) {
  return (
    <div
      role="group"
      aria-labelledby={labelId}
      aria-describedby={descriptionId}
      className={`flex flex-wrap gap-2 ${disabled ? "opacity-40" : ""}`}
    >
      {colors.map((color) => (
        <button
          key={color.hex}
          type="button"
          title={color.label}
          aria-label={color.label}
          onClick={() => onChange(color.hex)}
          disabled={disabled}
          // The selected mark sits on the page, past a gap, so it stays
          // visible whatever the swatch's own color is.
          className={`h-7 w-7 rounded-full transition-transform hover:scale-110 ${
            selected === color.hex ? "ring-primary ring-offset-background ring-2 ring-offset-2" : ""
          } ${color.hex === "#000000" ? "inset-ring inset-ring-white/20" : ""}`}
          style={{ backgroundColor: color.hex }}
        />
      ))}
    </div>
  );
}

interface SettingRowProps {
  label: string;
  description?: string;
  labelForControl?: boolean;
  children: (props: { id: string; labelId: string; descriptionId: string }) => ReactNode;
}

function SettingRow({ label, description, labelForControl = true, children }: SettingRowProps) {
  const controlId = useId();
  const labelId = useId();
  const descriptionId = useId();

  return (
    <div className="border-border/50 grid gap-3 border-t pt-4 first:border-t-0 first:pt-0 md:grid-cols-[minmax(0,1fr)_auto] md:items-center">
      <div className="min-w-0 space-y-0.5">
        <Label
          id={labelId}
          htmlFor={labelForControl ? controlId : undefined}
          className="text-sm font-medium"
        >
          {label}
        </Label>
        {description ? (
          <p id={descriptionId} className="text-muted-foreground text-[0.8125rem] leading-relaxed">
            {description}
          </p>
        ) : null}
      </div>
      <div className="flex md:justify-end">
        {children({ id: controlId, labelId, descriptionId })}
      </div>
    </div>
  );
}

export default function SubtitleAppearanceSettings() {
  const t = useT();
  const {
    appearance: effectiveSettings,
    isCustomized,
    save: saveAppearance,
    reset: resetAppearance,
    isSaving,
  } = useSubtitleAppearanceSetting();
  const brightnessSetting = useSubtitleBrightnessSetting();
  const previewRangeName = useId();
  const [previewRange, setPreviewRange] = useState<SubtitleDynamicRange>("sdr");
  const [brightnessPatch, setBrightnessPatch] = useState<Partial<SubtitleBrightness>>({});
  const hasBrightnessChanges =
    brightnessSetting.isSupported && Object.keys(brightnessPatch).length > 0;
  const brightness = { ...brightnessSetting.brightness, ...brightnessPatch };
  const [pending, setPending] = useState(false);
  const saving = pending || isSaving || brightnessSetting.isSaving;
  const subtitleSync = useSubtitleSyncSetting();
  const { data: profileValues } = useEffectiveSettings({ keys: PROFILE_KEYS });
  const {
    save: saveProfileDefault,
    reset: resetProfileDefault,
    isSaving: profilePending,
  } = useProfileDefaultWriter(profileValues);

  // The effective endpoint resolves an unset key to the contract default, so a
  // control can read its value straight off the answer without a local literal.
  const read = <T,>(key: SettingKey) =>
    (profileValues?.[key]?.value ?? SETTING_DEFINITIONS[key].defaultValue) as T;
  const audioLanguage = read<string | null>(SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE);
  const metadataLanguage = read<string | null>(SETTING_KEYS.CATALOG_METADATA_LANGUAGE);
  const audioLanguageOptions = namedLanguageOptionsFor(
    SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
    audioLanguage,
    profileValues?.[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE]?.suggested_values,
  );
  const metadataLanguageOptions = namedLanguageOptionsFor(
    SETTING_KEYS.CATALOG_METADATA_LANGUAGE,
    metadataLanguage,
    profileValues?.[SETTING_KEYS.CATALOG_METADATA_LANGUAGE]?.suggested_values,
  );
  const subtitleLanguage =
    (profileValues?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?.value as
      | string
      | null
      | undefined) ?? "";
  const subtitleLanguageOptions = namedLanguageOptionsFor(
    SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
    subtitleLanguage,
    profileValues?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?.suggested_values,
  );
  const subtitleMode =
    (profileValues?.[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]?.value as string | undefined) ?? "auto";
  /**
   * The behavior modes come from the contract rather than a literal list, so a
   * member added to the manifest appears here without a matching edit.
   */
  const subtitleModes = optionsFor(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]);
  const noAudioLanguage = settingUnsetLabel(
    SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE],
  );
  const noSubtitleLanguage = settingUnsetLabel(
    SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE],
  );
  const showForcedSubtitles =
    (profileValues?.[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES]?.value as boolean | undefined) ??
    true;

  const [draftState, setDraftState] = useState<{
    key: string;
    settings: SubtitleAppearance;
  }>({
    key: JSON.stringify(effectiveSettings),
    settings: effectiveSettings,
  });

  const baselineKey = JSON.stringify(effectiveSettings);
  const settings = draftState.key === baselineKey ? draftState.settings : effectiveSettings;

  function update<K extends keyof SubtitleAppearance>(key: K, value: SubtitleAppearance[K]) {
    setDraftState((prev) => ({
      key: baselineKey,
      settings: {
        ...(prev.key === baselineKey ? prev.settings : effectiveSettings),
        [key]: value,
      },
    }));
  }

  function discardLocalChanges() {
    setBrightnessPatch({});
    setDraftState({
      key: baselineKey,
      settings: effectiveSettings,
    });
  }

  async function handleSave() {
    setPending(true);
    try {
      if (hasAppearanceChanges) await saveAppearance(settings);
      if (hasBrightnessChanges) {
        await brightnessSetting.save(brightnessPatch);
        setBrightnessPatch({});
      }
      toast.success(t("web.settings.subtitleAppearance.saved"));
    } catch (error) {
      if (error instanceof ProfileDefaultOverrideClearError) {
        toast.error(t("web.settings.device.settingResetFailed"));
      } else {
        toast.error(t("web.settings.subtitleAppearance.saveFailed"));
      }
    } finally {
      setPending(false);
    }
  }

  // Clears the profile's look (and this browser's own copy), so the built-in
  // one applies on every device again. Any unsaved edits go with it.
  async function handleResetAppearance() {
    setPending(true);
    try {
      if (isCustomized) await resetAppearance();
      if (brightnessSetting.isSupported && brightnessSetting.isCustomized) {
        await brightnessSetting.reset();
      }
      discardLocalChanges();
      toast.success(t("web.settings.subtitleAppearance.resetDone"));
    } catch {
      toast.error(t("web.settings.subtitleAppearance.resetFailed"));
    } finally {
      setPending(false);
    }
  }

  /**
   * Languages and subtitle behavior write at profile scope: they are the
   * household member's choice, not the screen's. A device override would
   * otherwise keep shadowing the write and snap the control back, so the
   * shared writer clears one when the resolved value came from this device. A
   * library or series override still ranks above the profile row, but those
   * are edited where the content is and stay deliberately untouched here.
   */
  function saveBehavior(key: SettingKey, value: unknown) {
    saveProfileDefault(key, value).catch(() =>
      toast.error(t("web.settings.subtitleAppearance.subtitleSettingSaveFailed")),
    );
  }

  function saveLanguage(key: SettingKey, value: unknown) {
    saveProfileDefault(key, value).catch(() =>
      toast.error(t("web.settings.subtitleAppearance.languageSaveFailed")),
    );
  }

  function saveMetadataOverrides(overrides: MetadataLanguageOverrides) {
    const request =
      Object.keys(overrides).length === 0
        ? resetProfileDefault(SETTING_KEYS.CATALOG_METADATA_LANGUAGE_OVERRIDES)
        : saveProfileDefault(SETTING_KEYS.CATALOG_METADATA_LANGUAGE_OVERRIDES, overrides);
    return request.catch((error) => {
      toast.error(t("web.settings.subtitleAppearance.metadataOverridesSaveFailed"));
      throw error;
    });
  }

  const hasAppearanceChanges = JSON.stringify(settings) !== JSON.stringify(effectiveSettings);
  const hasUnsavedChanges = hasAppearanceChanges || hasBrightnessChanges;
  const usesTextOutline = settings.textOutline || settings.backgroundStyle === "outline";
  const isBoxStyle = settings.backgroundStyle === "box";
  const { containerStyle, cueStyle } = computeSubtitleStyles(settings);

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("web.settings.subtitleAppearance.title")}
        subtitle={t("web.settings.subtitleAppearance.subtitle")}
      />

      <SettingsGroup title={t("web.settings.subtitleAppearance.language.title")}>
        <SettingRow
          label={t("web.settings.subtitleAppearance.language.spokenLabel")}
          description={t("web.settings.subtitleAppearance.language.spokenDescription")}
        >
          {({ id, descriptionId }) => (
            <div className="w-full sm:w-[220px]">
              <LanguageSelect
                id={id}
                aria-describedby={descriptionId}
                value={audioLanguage ?? "none"}
                options={audioLanguageOptions}
                disabled={profilePending}
                placeholder={noAudioLanguage}
                className="w-full"
                onValueChange={(value) =>
                  // The contract spells "no preference" as null, where the
                  // legacy profile column spelled it as the empty string.
                  saveLanguage(
                    SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
                    value === "none" ? null : value,
                  )
                }
              >
                <SelectItem value="none">{noAudioLanguage}</SelectItem>
              </LanguageSelect>
            </div>
          )}
        </SettingRow>

        <MetadataLanguageSetting
          fallback={metadataLanguage}
          overrides={normalizeMetadataLanguageOverrides(
            read<unknown>(SETTING_KEYS.CATALOG_METADATA_LANGUAGE_OVERRIDES),
          )}
          languageOptions={metadataLanguageOptions}
          disabled={profilePending}
          onFallbackChange={(language) =>
            saveLanguage(SETTING_KEYS.CATALOG_METADATA_LANGUAGE, language)
          }
          onOverridesChange={saveMetadataOverrides}
        />
      </SettingsGroup>

      <SettingsGroup
        title={t("web.settings.subtitleAppearance.subtitles.title")}
        description={t("web.settings.subtitleAppearance.subtitles.description")}
      >
        <SettingRow
          label={t("web.settings.subtitleAppearance.subtitles.languageLabel")}
          description={t("web.settings.subtitleAppearance.subtitles.languageDescription")}
        >
          {({ id, descriptionId }) => (
            <div className="w-full sm:w-[220px]">
              <LanguageSelect
                id={id}
                aria-describedby={descriptionId}
                value={subtitleLanguage || "none"}
                options={subtitleLanguageOptions}
                disabled={profilePending}
                placeholder={noSubtitleLanguage}
                className="w-full"
                onValueChange={(value) =>
                  // The contract spells "no preference" as null, not the empty
                  // string the legacy profile column used.
                  saveBehavior(
                    SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
                    value === "none" ? null : value,
                  )
                }
              >
                <SelectItem value="none">{noSubtitleLanguage}</SelectItem>
              </LanguageSelect>
            </div>
          )}
        </SettingRow>

        <SettingRow
          label={t("web.settings.subtitleAppearance.subtitles.behaviorLabel")}
          description={t("web.settings.subtitleAppearance.subtitles.behaviorDescription")}
        >
          {({ id, descriptionId }) => (
            <Select
              value={subtitleMode}
              onValueChange={(value) => saveBehavior(SETTING_KEYS.PLAYBACK_SUBTITLE_MODE, value)}
            >
              <SelectTrigger
                id={id}
                aria-describedby={descriptionId}
                className="w-full sm:w-[220px]"
                disabled={profilePending}
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {subtitleModes.map((mode) => (
                  <SelectItem key={mode.value} value={mode.value}>
                    {mode.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
        </SettingRow>

        <SettingRow
          label={settingLabel(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES])}
          description={t("web.settings.subtitleAppearance.subtitles.forcedDescription")}
        >
          {({ id, descriptionId }) => (
            <Switch
              id={id}
              aria-describedby={descriptionId}
              checked={showForcedSubtitles}
              disabled={profilePending}
              onCheckedChange={(checked) =>
                saveBehavior(SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES, checked)
              }
            />
          )}
        </SettingRow>
      </SettingsGroup>

      <SettingsGroup
        title={t("web.settings.subtitleAppearance.preview.title")}
        description={t("web.settings.subtitleAppearance.preview.description")}
        actions={
          isCustomized || brightnessSetting.isCustomized ? (
            <ResetButton
              label={t("web.settings.subtitleAppearance.preview.reset")}
              disabled={saving}
              onClick={() => void handleResetAppearance()}
            />
          ) : null
        }
      >
        <div
          className="surface-panel-subtle relative overflow-hidden rounded-[1.3rem]"
          style={{ aspectRatio: "16 / 9", background: "linear-gradient(135deg, #0f0f1a, #1a1a3e)" }}
        >
          <div
            className="absolute inset-x-0 z-10 flex flex-col items-center gap-1"
            style={{
              ...containerStyle,
              filter: brightnessSetting.isSupported
                ? subtitleBrightnessFilter(brightness[previewRange])
                : undefined,
            }}
          >
            <span
              className="inline-block rounded px-3 py-1 text-center leading-snug"
              style={{ ...cueStyle, whiteSpace: "pre-line" }}
            >
              {t("web.settings.subtitleAppearance.preview.sampleLine1")}
            </span>
            <span
              className="inline-block rounded px-3 py-1 text-center leading-snug"
              style={{ ...cueStyle, whiteSpace: "pre-line" }}
            >
              {t("web.settings.subtitleAppearance.preview.sampleLine2")}
            </span>
          </div>
        </div>
        {brightnessSetting.isSupported && (
          <fieldset className="flex flex-wrap gap-2">
            <legend className="mb-2 text-sm font-medium">
              {t("web.settings.subtitleAppearance.brightness.previewRange")}
            </legend>
            {(
              [
                ["sdr", t("web.settings.subtitlePanel.brightnessSdr")],
                ["hdr", t("web.settings.subtitlePanel.brightnessHdr")],
                ["dolbyVision", t("web.settings.subtitlePanel.brightnessDolbyVision")],
              ] as const
            ).map(([range, label]) => (
              <label key={range} className="cursor-pointer">
                <input
                  className="peer sr-only"
                  type="radio"
                  name={previewRangeName}
                  checked={previewRange === range}
                  onChange={() => setPreviewRange(range)}
                />
                <span className="border-border peer-checked:bg-accent peer-checked:text-accent-foreground peer-focus-visible:ring-ring block rounded-full border px-3 py-1 text-sm peer-focus-visible:ring-2">
                  {label}
                </span>
              </label>
            ))}
          </fieldset>
        )}
        <div className="flex flex-wrap gap-2">
          <Button onClick={handleSave} disabled={!hasUnsavedChanges || saving}>
            {brightnessSetting.isSupported
              ? t("common.save")
              : t("web.settings.subtitleAppearance.preview.save")}
          </Button>
          <Button
            variant="outline"
            onClick={discardLocalChanges}
            disabled={!hasUnsavedChanges || saving}
          >
            {t("web.settings.subtitleAppearance.preview.discard")}
          </Button>
        </div>
      </SettingsGroup>

      {brightnessSetting.isSupported && (
        <SettingsGroup
          title={t("web.settings.subtitleAppearance.brightness.title")}
          description={t("web.settings.subtitleAppearance.brightness.description")}
        >
          <SubtitleBrightnessFields
            value={brightness}
            disabled={!brightnessSetting.isReady || saving}
            onChange={(range, value) =>
              setBrightnessPatch((previous) => {
                const next = { ...previous };
                if (value === brightnessSetting.brightness[range]) delete next[range];
                else next[range] = value;
                return next;
              })
            }
          />
        </SettingsGroup>
      )}

      <SettingsGroup
        title={t("web.settings.subtitleAppearance.text.title")}
        description={t("web.settings.subtitleAppearance.text.description")}
      >
        <SettingRow label={t("web.settings.subtitleAppearance.text.fontSize")}>
          {({ id, descriptionId }) => (
            <Select
              value={settings.fontSize}
              onValueChange={(value) => update("fontSize", value as SubtitleAppearance["fontSize"])}
            >
              <SelectTrigger id={id} aria-describedby={descriptionId} className="w-full sm:w-48">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {FONT_SIZE_OPTIONS.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
        </SettingRow>

        <SettingRow label={t("web.settings.subtitleAppearance.text.fontFamily")}>
          {({ id, descriptionId }) => (
            <Select
              value={settings.fontFamily}
              onValueChange={(value) =>
                update("fontFamily", value as SubtitleAppearance["fontFamily"])
              }
            >
              <SelectTrigger id={id} aria-describedby={descriptionId} className="w-full sm:w-48">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {FONT_FAMILY_OPTIONS.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
        </SettingRow>

        <SettingRow
          label={t("web.settings.subtitleAppearance.text.fontColor")}
          labelForControl={false}
        >
          {({ labelId, descriptionId }) => (
            <ColorPalette
              colors={FONT_COLOR_PALETTE}
              selected={settings.fontColor}
              onChange={(hex) => update("fontColor", hex)}
              labelId={labelId}
              descriptionId={descriptionId}
            />
          )}
        </SettingRow>

        <SettingRow
          label={t("web.settings.subtitleAppearance.text.opacity")}
          description={t("web.settings.subtitleAppearance.text.opacityDescription")}
        >
          {({ id, descriptionId }) => (
            <PercentInput
              id={id}
              descriptionId={descriptionId}
              value={settings.textOpacity}
              onChange={(v) => update("textOpacity", v)}
            />
          )}
        </SettingRow>

        <SettingRow label={t("web.settings.subtitleAppearance.text.outline")}>
          {({ id, descriptionId }) => (
            <Switch
              id={id}
              aria-describedby={descriptionId}
              checked={settings.textOutline}
              onCheckedChange={(checked) => update("textOutline", checked)}
            />
          )}
        </SettingRow>

        <SettingRow
          label={t("web.settings.subtitleAppearance.text.outlineColor")}
          labelForControl={false}
          description={t("web.settings.subtitleAppearance.text.outlineColorDescription")}
        >
          {({ labelId, descriptionId }) => (
            <ColorPalette
              colors={FONT_COLOR_PALETTE}
              selected={settings.textOutlineColor}
              onChange={(hex) => update("textOutlineColor", hex)}
              disabled={!usesTextOutline}
              labelId={labelId}
              descriptionId={descriptionId}
            />
          )}
        </SettingRow>
      </SettingsGroup>

      <SettingsGroup
        title={t("web.settings.subtitleAppearance.background.title")}
        description={t("web.settings.subtitleAppearance.background.description")}
      >
        <SettingRow label={t("web.settings.subtitleAppearance.background.style")}>
          {({ id, descriptionId }) => (
            <Select
              value={settings.backgroundStyle}
              onValueChange={(value) =>
                update("backgroundStyle", value as SubtitleAppearance["backgroundStyle"])
              }
            >
              <SelectTrigger id={id} aria-describedby={descriptionId} className="w-full sm:w-48">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {BACKGROUND_STYLE_OPTIONS.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
        </SettingRow>

        <SettingRow
          label={t("web.settings.subtitleAppearance.background.opacity")}
          description={t("web.settings.subtitleAppearance.background.opacityDescription")}
        >
          {({ id, descriptionId }) => (
            <PercentInput
              id={id}
              descriptionId={descriptionId}
              min={0}
              disabled={!isBoxStyle}
              value={settings.backgroundOpacity}
              onChange={(v) => update("backgroundOpacity", v)}
            />
          )}
        </SettingRow>

        <SettingRow
          label={t("web.settings.subtitleAppearance.background.color")}
          labelForControl={false}
        >
          {({ labelId, descriptionId }) => (
            <ColorPalette
              colors={BG_COLOR_PALETTE}
              selected={settings.backgroundColor}
              onChange={(hex) => update("backgroundColor", hex)}
              disabled={!isBoxStyle}
              labelId={labelId}
              descriptionId={descriptionId}
            />
          )}
        </SettingRow>

        <SettingRow label={t("web.settings.subtitleAppearance.background.position")}>
          {({ id, descriptionId }) => (
            <Select
              value={settings.position}
              onValueChange={(value) => update("position", value as SubtitleAppearance["position"])}
            >
              <SelectTrigger id={id} aria-describedby={descriptionId} className="w-full sm:w-48">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {POSITION_OPTIONS.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
        </SettingRow>
      </SettingsGroup>

      <SettingsGroup
        title={t("web.settings.subtitleAppearance.timing.title")}
        description={t("web.settings.subtitleAppearance.timing.description")}
      >
        <SettingRow
          label={t("web.settings.subtitleAppearance.timing.offset")}
          labelForControl={false}
          description={t("web.settings.subtitleAppearance.timing.offsetDescription")}
        >
          {({ labelId, descriptionId }) => (
            <SubtitleOffsetControl
              labelId={labelId}
              descriptionId={descriptionId}
              valueMs={subtitleSync.offsetMs}
              disabled={!subtitleSync.isLoaded || subtitleSync.isSaving}
              onChange={(ms) =>
                subtitleSync
                  .save(ms)
                  .catch(() => toast.error(t("web.settings.subtitleAppearance.timing.saveFailed")))
              }
            />
          )}
        </SettingRow>
      </SettingsGroup>
    </div>
  );
}

const SUBTITLE_OFFSET_STEP_MS = 100;

/** The signed offset number ("+100", "−100", "0") the offset message wraps with its unit. */
function formatSubtitleOffset(ms: number): string {
  if (ms === 0) return numberText(0);
  return `${ms > 0 ? "+" : "−"}${numberText(Math.abs(ms))}`;
}

function SubtitleOffsetControl({
  labelId,
  descriptionId,
  valueMs,
  disabled,
  onChange,
}: {
  labelId: string;
  descriptionId: string;
  valueMs: number;
  disabled: boolean;
  onChange: (ms: number) => void;
}) {
  const t = useT();
  return (
    <div
      role="group"
      aria-labelledby={labelId}
      aria-describedby={descriptionId}
      className="flex items-center gap-1"
    >
      <Button
        variant="outline"
        size="icon"
        aria-label={t("web.settings.subtitleAppearance.timing.earlier", {
          ms: SUBTITLE_OFFSET_STEP_MS,
        })}
        disabled={disabled || valueMs <= -SUBTITLE_SYNC_MAX_MS}
        onClick={() => onChange(valueMs - SUBTITLE_OFFSET_STEP_MS)}
      >
        <Minus className="h-4 w-4" />
      </Button>
      <output
        aria-live="polite"
        className="min-w-[5.5rem] text-center font-mono text-sm tabular-nums"
      >
        {t("web.settings.subtitleAppearance.timing.offsetValue", {
          offset: formatSubtitleOffset(valueMs),
        })}
      </output>
      <Button
        variant="outline"
        size="icon"
        aria-label={t("web.settings.subtitleAppearance.timing.later", {
          ms: SUBTITLE_OFFSET_STEP_MS,
        })}
        disabled={disabled || valueMs >= SUBTITLE_SYNC_MAX_MS}
        onClick={() => onChange(valueMs + SUBTITLE_OFFSET_STEP_MS)}
      >
        <Plus className="h-4 w-4" />
      </Button>
      <Button
        variant="ghost"
        size="sm"
        disabled={disabled || valueMs === 0}
        onClick={() => onChange(0)}
      >
        {t("web.settings.subtitleAppearance.timing.reset")}
      </Button>
    </div>
  );
}
