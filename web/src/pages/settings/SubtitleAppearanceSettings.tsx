import { useId, useState } from "react";
import { captureProfileRequestContext, StaleApiRequestContextError } from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { SubtitleSettingsLoadError } from "@/components/settings/SubtitleSettingsLoadError";
import { PageHeader } from "@/components/page/PageHeader";
import { SubtitleBrightnessFields } from "@/components/settings/SubtitleBrightnessFields";
import { useSubtitleBrightnessSetting } from "@/hooks/queries/subtitleBrightness";
import {
  type SubtitleBrightness,
  type SubtitleDynamicRange,
  subtitleBrightnessFilter,
} from "@/lib/subtitleBrightness";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import { LanguageSelect } from "@/components/settings/LanguageSelect";
import { MetadataLanguageSetting } from "@/components/settings/MetadataLanguageSetting";
import { Button } from "@/components/ui/button";
import { SelectItem } from "@/components/ui/select";
import {
  SettingRow,
  SubtitleBehaviorFields,
  SubtitleTextFields,
  SubtitleBackgroundFields,
  SubtitlePositionFields,
} from "@/components/settings/SubtitleFields";
import {
  SubtitlePreviewText,
  SubtitleScreenMeasure,
} from "@/components/settings/SubtitlePreviewText";
import { usePreviewedSubtitle } from "@/hooks/usePreviewedSubtitle";
import {
  SubtitleStillMovedError,
  useSubtitleAppearanceSetting,
  type SubtitleChange,
} from "@/hooks/queries/subtitleAppearance";
import { isMoved, isSamePlace, UNMOVED } from "@/lib/subtitlePosition";
import { useSubtitleSyncSetting } from "@/hooks/queries/subtitleSync";
import { useEffectiveSettings } from "@/hooks/queries/settingValues";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import { useOptionalAuth } from "@/hooks/useAuth";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { useT } from "@/i18n";
import { settingUnsetLabel } from "@/lib/settingsText";
import { languagePickerValue, namedLanguageOptionsFor } from "@/lib/languageOptions";
import {
  normalizeMetadataLanguageOverrides,
  type MetadataLanguageOverrides,
} from "@/lib/metadataLanguagePreferences";
import {
  parseSubtitleAppearance,
  storedSubtitleAppearance,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import { toast } from "sonner";

import { ResetButton } from "./ResetButton";
import { SubtitleOffsetControl } from "./SubtitleOffsetControl";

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

export default function SubtitleAppearanceSettings() {
  useOptionalAuth();
  return <ProfileSubtitleAppearanceSettings key={adminAuthorityScope()} />;
}

function ProfileSubtitleAppearanceSettings() {
  const t = useT();
  const authority = captureProfileRequestContext();
  const {
    appearance: effectiveSettings,
    stored: storedStyle,
    place: savedPlace,
    isCustomized,
    isReady: appearanceReady,
    loadFailure: appearanceLoadFailure,
    canMove,
    placeUnread,
    save: saveAppearance,
    reset: resetAppearance,
  } = useSubtitleAppearanceSetting();
  const brightnessSetting = useSubtitleBrightnessSetting();
  const canReset = appearanceReady && brightnessSetting.canReset;
  const loadFailure = appearanceLoadFailure ?? brightnessSetting.loadFailure;
  const previewRangeName = useId();
  const [previewRange, setPreviewRange] = useState<SubtitleDynamicRange>("sdr");
  const [brightnessPatch, setBrightnessPatch] = useState<Partial<SubtitleBrightness>>({});
  const hasBrightnessChanges =
    brightnessSetting.isSupported && Object.keys(brightnessPatch).length > 0;
  const brightness = { ...brightnessSetting.brightness, ...brightnessPatch };
  const [pending, setPending] = useState(false);
  const saving = pending || brightnessSetting.isSaving;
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
  // A stored x-silo-original shows as the "Original language" row it equals.
  const audioLanguage = languagePickerValue(
    SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
    read<string | null>(SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE),
  );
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
  const subtitleMode =
    (profileValues?.[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]?.value as string | undefined) ?? "auto";
  const originalLanguageLabel = settingUnsetLabel(
    SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE],
  );
  const showForcedSubtitles =
    (profileValues?.[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES]?.value as boolean | undefined) ??
    true;

  // Unsaved edits, over the stored values as they are: a stored font only
  // another client has is not the one shown in its place.
  const [edits, setEdits] = useState<SubtitleChange>({});
  const stored = {
    ...effectiveSettings,
    ...storedSubtitleAppearance(storedStyle),
    place: savedPlace,
  };
  const { place, ...style } = { ...stored, ...edits };
  const settings = parseSubtitleAppearance(style);
  const { drawn, setMeasured } = usePreviewedSubtitle(settings.position);

  const appearanceChange: SubtitleChange = Object.fromEntries(
    Object.entries(edits).filter(([key, value]) =>
      key === "place"
        ? !isSamePlace(place, savedPlace)
        : value !== stored[key as keyof SubtitleAppearance],
    ),
  );
  // A preset and the move it takes back are saved as one: also when it is the
  // preset the text was moved from, and when that move could not be read.
  if (edits.position && (appearanceChange.position || appearanceChange.place || placeUnread)) {
    appearanceChange.position = edits.position;
    if (edits.place) appearanceChange.place = edits.place;
  }
  const hasAppearanceChanges = Object.keys(appearanceChange).length > 0;

  const edit = (patch: SubtitleChange) => setEdits((previous) => ({ ...previous, ...patch }));

  function update<K extends keyof SubtitleAppearance>(key: K, value: SubtitleAppearance[K]) {
    edit({ [key]: value, ...(key === "position" ? { place: UNMOVED } : {}) });
  }

  function discardLocalChanges() {
    setBrightnessPatch({});
    setEdits({});
  }

  async function handleSave() {
    setPending(true);
    try {
      if (hasAppearanceChanges) {
        await saveAppearance(appearanceChange);
        // An edit made while this was saving stays.
        setEdits((now) =>
          Object.fromEntries(
            Object.entries(now).filter(
              ([key, value]) => value !== edits[key as keyof SubtitleChange],
            ),
          ),
        );
      }
      if (hasBrightnessChanges) {
        await brightnessSetting.save(brightnessPatch, authority);
        setBrightnessPatch({});
      }
      toast.success(t("web.settings.subtitleAppearance.saved"));
    } catch (error) {
      if (error instanceof StaleApiRequestContextError) return;
      toast.error(
        t(
          error instanceof SubtitleStillMovedError
            ? "web.subtitles.move.clearFailed"
            : "web.settings.subtitleAppearance.saveFailed",
        ),
      );
    } finally {
      setPending(false);
    }
  }

  // Clears the profile's look (and this browser's own copy), so the built-in
  // one applies on every device again. Any unsaved edits go with it.
  async function handleResetAppearance() {
    if (!canReset) return;
    setPending(true);
    try {
      if (isCustomized) await resetAppearance();
      if (brightnessSetting.isSupported && brightnessSetting.isCustomized) {
        await brightnessSetting.reset(authority);
      }
      discardLocalChanges();
      toast.success(t("web.settings.subtitleAppearance.resetDone"));
    } catch (error) {
      if (!(error instanceof StaleApiRequestContextError)) {
        toast.error(t("web.settings.subtitleAppearance.resetFailed"));
      }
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

  const previewLines = [
    t("web.settings.subtitleAppearance.preview.sampleLine1"),
    t("web.settings.subtitleAppearance.preview.sampleLine2"),
  ];
  const hasUnsavedChanges = hasAppearanceChanges || hasBrightnessChanges;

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
                placeholder={originalLanguageLabel}
                className="w-full"
                onValueChange={(value) =>
                  // The contract spells "Original language" as null, where
                  // the legacy profile column spelled it as the empty string.
                  saveLanguage(
                    SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
                    value === "none" ? null : value,
                  )
                }
              >
                <SelectItem value="none">{originalLanguageLabel}</SelectItem>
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
        <SubtitleBehaviorFields
          subtitleLanguage={subtitleLanguage}
          subtitleMode={subtitleMode}
          showForcedSubtitles={showForcedSubtitles}
          suggestedLanguages={
            profileValues?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?.suggested_values
          }
          disabled={profilePending}
          onChange={saveBehavior}
        />
      </SettingsGroup>

      <SettingsGroup
        title={t("web.settings.subtitleAppearance.preview.title")}
        description={t("web.settings.subtitleAppearance.preview.description")}
        actions={
          isCustomized || brightnessSetting.isCustomized ? (
            <ResetButton
              label={t("web.settings.subtitleAppearance.preview.reset")}
              disabled={saving || !canReset}
              onClick={() => void handleResetAppearance()}
            />
          ) : null
        }
      >
        {loadFailure && <SubtitleSettingsLoadError failure={loadFailure} />}
        <div
          className="surface-panel-subtle relative overflow-hidden rounded-[1.3rem]"
          style={{ aspectRatio: "16 / 9", background: "linear-gradient(135deg, #0f0f1a, #1a1a3e)" }}
        >
          <SubtitlePreviewText
            settings={settings}
            place={place}
            presetInPlayer={drawn.height}
            lines={previewLines}
            filter={
              brightnessSetting.isSupported
                ? subtitleBrightnessFilter(brightness[previewRange])
                : undefined
            }
          />
          <SubtitleScreenMeasure
            settings={settings}
            place={place}
            onMeasure={setMeasured}
            lines={previewLines}
          />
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
          {brightnessSetting.isDeviceOverride && (
            <p className="text-muted-foreground text-[0.8125rem] leading-relaxed">
              {t("settings.subtitles.brightnessScopeDeviceOnly")}
            </p>
          )}
        </SettingsGroup>
      )}

      <SettingsGroup
        title={t("web.settings.subtitleAppearance.text.title")}
        description={t("web.settings.subtitleAppearance.text.description")}
      >
        <SubtitleTextFields
          settings={{ ...settings, fontFamily: style.fontFamily }}
          update={update}
        />
      </SettingsGroup>

      <SettingsGroup
        title={t("web.settings.subtitleAppearance.background.title")}
        description={t("web.settings.subtitleAppearance.background.description")}
      >
        <SubtitleBackgroundFields
          settings={settings}
          update={update}
          moved={isMoved(place)}
          placeUnread={placeUnread}
        />
        {canMove && (
          <SubtitlePositionFields
            position={settings.position}
            place={place}
            drawn={drawn}
            onChange={(next) => edit({ place: next })}
          />
        )}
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
