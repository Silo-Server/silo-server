import { AdvancedSection } from "@/components/settings/AdvancedSection";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import {
  SubtitleBackgroundFields,
  SubtitleBehaviorFields,
  SubtitlePreview,
  SubtitleTextFields,
} from "@/components/settings/SubtitleFields";
import { useFallbackSubtitleLanguageSupported } from "@/hooks/useFallbackSubtitleLanguage";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { SETTING_DEFINITIONS, SETTING_KEYS } from "@/lib/settingsContract";
import { settingLabel } from "@/lib/settingsText";
import { parseSubtitleAppearance, type SubtitleAppearance } from "@/lib/subtitleAppearance";
import { ResetButton } from "../settings/ResetButton";
import { NEW_PROFILE_SUBTITLES_KEY as KEY } from "./playbackSettings.keys";

type Defaults = {
  [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?: string | null;
  [SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE]?: string | null;
  [SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]?: string;
  [SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES]?: boolean;
  [SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE]?: Partial<SubtitleAppearance>;
};

// An older server can save this key without validating it. Keep Reset
// available even when the stored value cannot populate the controls.
function readDefaults(raw: string): Defaults {
  try {
    const parsed = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
    const language = parsed[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE];
    const fallback = parsed[SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE];
    const mode = parsed[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE];
    const forced = parsed[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES];
    if (language != null && typeof language !== "string") return {};
    if (fallback != null && typeof fallback !== "string") return {};
    if (mode !== undefined && typeof mode !== "string") return {};
    if (forced !== undefined && typeof forced !== "boolean") return {};
    return parsed;
  } catch {
    return {};
  }
}

export function NewProfileSubtitles({ form }: { form: ReturnType<typeof useSettingsForm> }) {
  const t = useT();
  const fallbackSupported = useFallbackSubtitleLanguageSupported();
  const raw = form.getValue(KEY);
  // Older servers omit this key from the effective settings snapshot.
  if (!raw) return null;
  const values = readDefaults(raw);
  const styleKey = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
  const appearance = values[styleKey];
  const settings = parseSubtitleAppearance(appearance);

  function change(key: string, value: unknown) {
    form.setValue(KEY, JSON.stringify({ ...values, [key]: value }));
  }
  function update<K extends keyof SubtitleAppearance>(key: K, value: SubtitleAppearance[K]) {
    change(styleKey, { ...appearance, [key]: value });
  }

  return (
    <SettingsGroup
      title={t("web.admin.settings.playback.newProfileSubtitles.heading")}
      description={t("web.admin.settings.playback.newProfileSubtitles.description")}
      actions={
        raw !== "{}" && (
          <ResetButton
            label={t("web.settings.resetButton.label")}
            disabled={form.isSaving}
            onClick={() => form.setValue(KEY, "{}")}
          />
        )
      }
    >
      <SubtitleBehaviorFields
        subtitleLanguage={values[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE] ?? ""}
        fallbackLanguage={
          fallbackSupported
            ? (values[SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE] ?? "")
            : undefined
        }
        subtitleMode={values[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE] ?? "auto"}
        showForcedSubtitles={values[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES] ?? true}
        onChange={change}
        onChooseAlwaysOn={(language) =>
          form.setValue(
            KEY,
            JSON.stringify({
              ...values,
              [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]: language,
              [SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]: "always",
            }),
          )
        }
      />
      <AdvancedSection id={KEY} title={settingLabel(SETTING_DEFINITIONS[styleKey])}>
        <div className="space-y-4">
          <SubtitlePreview settings={settings} />
          <SubtitleTextFields settings={settings} update={update} />
          <SubtitleBackgroundFields settings={settings} update={update} />
        </div>
      </AdvancedSection>
    </SettingsGroup>
  );
}
