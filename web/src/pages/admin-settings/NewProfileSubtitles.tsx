import { useState } from "react";
import { AdvancedSection } from "@/components/settings/AdvancedSection";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import {
  SubtitleBackgroundFields,
  SubtitleBehaviorFields,
  SubtitlePositionFields,
  SubtitlePreview,
  SubtitleTextFields,
} from "@/components/settings/SubtitleFields";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { SETTING_DEFINITIONS, SETTING_KEYS } from "@/lib/settingsContract";
import { settingLabel } from "@/lib/settingsText";
import { parseSubtitleAppearance, type SubtitleAppearance } from "@/lib/subtitleAppearance";
import { useSubtitlePositionGate } from "@/hooks/queries/subtitleAppearance";
import { ResetButton } from "../settings/ResetButton";
import { NEW_PROFILE_SUBTITLES_KEY as KEY } from "./playbackSettings.keys";

type Defaults = {
  [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?: string | null;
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
    const mode = parsed[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE];
    const forced = parsed[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES];
    if (language != null && typeof language !== "string") return {};
    if (mode !== undefined && typeof mode !== "string") return {};
    if (forced !== undefined && typeof forced !== "boolean") return {};
    return parsed;
  } catch {
    return {};
  }
}

export function NewProfileSubtitles({ form }: { form: ReturnType<typeof useSettingsForm> }) {
  const t = useT();
  const { canMove, forWrite } = useSubtitlePositionGate();
  const [previewHeight, setPreviewHeight] = useState<number>();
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
  function updateAll(patch: Partial<SubtitleAppearance>) {
    change(styleKey, forWrite({ ...appearance, ...patch }));
  }
  function update<K extends keyof SubtitleAppearance>(key: K, value: SubtitleAppearance[K]) {
    updateAll({ [key]: value });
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
        subtitleMode={values[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE] ?? "auto"}
        showForcedSubtitles={values[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES] ?? true}
        onChange={change}
      />
      <AdvancedSection id={KEY} title={settingLabel(SETTING_DEFINITIONS[styleKey])}>
        <div className="space-y-4">
          <SubtitlePreview settings={settings} onMeasure={setPreviewHeight} />
          <SubtitleTextFields settings={settings} update={update} />
          <SubtitleBackgroundFields settings={settings} update={update} />
          {canMove && (
            <SubtitlePositionFields
              settings={settings}
              measured={previewHeight}
              onChange={updateAll}
            />
          )}
        </div>
      </AdvancedSection>
    </SettingsGroup>
  );
}
