import { useId, useState, type ReactNode } from "react";
import { namedLanguageOptionsFor } from "@/lib/languageOptions";
import { PercentInput } from "@/components/settings/PercentInput";
import {
  ChooseSubtitleLanguageDialog,
  ChooseSubtitleLanguageNote,
} from "@/components/settings/ChooseSubtitleLanguageDialog";
import { LanguageSelect } from "@/components/settings/LanguageSelect";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { useT } from "@/i18n";
import { optionsFor } from "@/lib/settingsDisplay";
import { settingDescription, settingLabel, settingUnsetLabel } from "@/lib/settingsText";
import { alwaysOnNeedsLanguage, lacksSubtitleLanguage } from "@/lib/subtitleBehavior";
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
import { isSubtitleSettingUnused } from "@/lib/subtitleSettings";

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
      role="radiogroup"
      aria-labelledby={labelId}
      aria-describedby={descriptionId}
      className={`flex flex-wrap gap-2 ${disabled ? "opacity-40" : ""}`}
    >
      {colors.map((color) => {
        const isSelected = color.hex.toLowerCase() === selected.toLowerCase();
        return (
          <button
            key={color.hex}
            type="button"
            role="radio"
            aria-checked={isSelected}
            data-slot="color-swatch"
            title={color.label}
            aria-label={color.label}
            onClick={() => onChange(color.hex)}
            disabled={disabled}
            // The selected mark sits on the page, past a gap, so it stays
            // visible whatever the swatch's own color is.
            className={`h-7 w-7 rounded-full transition-transform hover:scale-110 ${
              isSelected ? "ring-primary ring-offset-background ring-2 ring-offset-2" : ""
            } ${color.hex === "#000000" ? "inset-ring inset-ring-white/20" : ""}`}
            style={{ backgroundColor: color.hex }}
          />
        );
      })}
    </div>
  );
}

interface SettingRowProps {
  label: string;
  description?: string;
  /** Shown below the description. */
  note?: ReactNode;
  labelForControl?: boolean;
  children: (props: { id: string; labelId: string; descriptionId: string }) => ReactNode;
}

export function SettingRow({
  label,
  description,
  note,
  labelForControl = true,
  children,
}: SettingRowProps) {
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
        {description || note ? (
          <div id={descriptionId} className="space-y-0.5">
            {description ? (
              <p className="text-muted-foreground text-[0.8125rem] leading-relaxed">
                {description}
              </p>
            ) : null}
            {note}
          </div>
        ) : null}
      </div>
      <div className="flex md:justify-end">
        {children({ id: controlId, labelId, descriptionId })}
      </div>
    </div>
  );
}

export function SubtitleBehaviorFields({
  subtitleLanguage,
  languageKnown = true,
  savedLanguage = subtitleLanguage,
  fallbackLanguage,
  subtitleMode,
  showForcedSubtitles,
  suggestedLanguages,
  disabled,
  onChange,
  onChooseAlwaysOn,
}: {
  subtitleLanguage: string;
  /** False when the last read of the language failed or isn't back, so an empty one may not be None. */
  languageKnown?: boolean;
  /** The language Always on would use where it is saved, when that can differ from the one shown. */
  savedLanguage?: unknown;
  /** "" for none; undefined hides the row, for a server without the setting. */
  fallbackLanguage?: string;
  subtitleMode: string;
  showForcedSubtitles: boolean;
  suggestedLanguages?: readonly string[];
  disabled?: boolean;
  onChange: (key: SettingKey, value: string | boolean | null) => void;
  /** Saves Always on and its language together. */
  onChooseAlwaysOn: (language: string) => Promise<unknown> | void;
}) {
  const t = useT();
  const [choosingLanguage, setChoosingLanguage] = useState(false);
  const subtitleLanguageOptions = namedLanguageOptionsFor(
    SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
    subtitleLanguage,
    suggestedLanguages,
  );
  const fallbackDefinition = SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE];
  const noFallbackLanguage = settingUnsetLabel(fallbackDefinition);
  const subtitleModes = optionsFor(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]);
  const noSubtitleLanguage = settingUnsetLabel(
    SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE],
  );
  const isUnused = (key: SettingKey) =>
    isSubtitleSettingUnused(key, { mode: subtitleMode, language: subtitleLanguage });
  return (
    <>
      <SettingRow
        label={t("web.settings.subtitleAppearance.subtitles.behaviorLabel")}
        description={t("web.settings.subtitleAppearance.subtitles.behaviorDescription")}
      >
        {({ id, descriptionId }) => (
          <Select
            value={subtitleMode}
            onValueChange={(value) => {
              if (alwaysOnNeedsLanguage(value, savedLanguage)) setChoosingLanguage(true);
              else onChange(SETTING_KEYS.PLAYBACK_SUBTITLE_MODE, value);
            }}
          >
            <SelectTrigger
              id={id}
              aria-describedby={descriptionId}
              className="w-full sm:w-[220px]"
              disabled={disabled}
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
      <ChooseSubtitleLanguageDialog
        open={choosingLanguage}
        suggestedLanguages={suggestedLanguages}
        onChoose={onChooseAlwaysOn}
        onClose={() => setChoosingLanguage(false)}
      />
      <SettingRow
        label={t("web.settings.subtitleAppearance.subtitles.languageLabel")}
        description={t("web.settings.subtitleAppearance.subtitles.languageDescription")}
        note={
          languageKnown &&
          lacksSubtitleLanguage(subtitleMode, subtitleLanguage) && <ChooseSubtitleLanguageNote />
        }
      >
        {({ id, descriptionId }) => (
          <div className="w-full sm:w-[220px]">
            <LanguageSelect
              id={id}
              aria-describedby={descriptionId}
              value={subtitleLanguage || "none"}
              options={subtitleLanguageOptions}
              disabled={disabled || isUnused(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE)}
              placeholder={noSubtitleLanguage}
              className="w-full"
              onValueChange={(value) =>
                // The contract spells "no preference" as null, not the empty
                // string the legacy profile column used.
                onChange(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, value === "none" ? null : value)
              }
            >
              <SelectItem value="none">{noSubtitleLanguage}</SelectItem>
            </LanguageSelect>
          </div>
        )}
      </SettingRow>
      {fallbackLanguage !== undefined && (
        <SettingRow
          label={settingLabel(fallbackDefinition)}
          description={settingDescription(fallbackDefinition)}
        >
          {({ id, descriptionId }) => (
            <div className="w-full sm:w-[220px]">
              <LanguageSelect
                id={id}
                aria-describedby={descriptionId}
                value={fallbackLanguage || "none"}
                options={namedLanguageOptionsFor(
                  SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE,
                  fallbackLanguage,
                  suggestedLanguages,
                )}
                disabled={disabled || isUnused(SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE)}
                placeholder={noFallbackLanguage}
                className="w-full"
                onValueChange={(value) =>
                  onChange(
                    SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE,
                    value === "none" ? null : value,
                  )
                }
              >
                <SelectItem value="none">{noFallbackLanguage}</SelectItem>
              </LanguageSelect>
            </div>
          )}
        </SettingRow>
      )}
      <SettingRow
        label={settingLabel(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES])}
        description={t("web.settings.subtitleAppearance.subtitles.forcedDescription")}
      >
        {({ id, descriptionId }) => (
          <Switch
            id={id}
            aria-describedby={descriptionId}
            checked={showForcedSubtitles}
            disabled={disabled}
            onCheckedChange={(checked) =>
              onChange(SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES, checked)
            }
          />
        )}
      </SettingRow>
    </>
  );
}

export function SubtitlePreview({
  settings,
  filter,
}: {
  settings: SubtitleAppearance;
  filter?: string;
}) {
  const t = useT();
  const { containerStyle, cueStyle } = computeSubtitleStyles(settings);
  return (
    <div
      className="surface-panel-subtle relative overflow-hidden rounded-[1.3rem]"
      style={{ aspectRatio: "16 / 9", background: "linear-gradient(135deg, #0f0f1a, #1a1a3e)" }}
    >
      <div
        className="absolute inset-x-0 z-10 flex flex-col items-center gap-1"
        style={{
          ...containerStyle,
          filter,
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
  );
}

interface StyleProps {
  settings: SubtitleAppearance;
  update: <K extends keyof SubtitleAppearance>(key: K, value: SubtitleAppearance[K]) => void;
}

export function SubtitleTextFields({ settings, update }: StyleProps) {
  const t = useT();
  const usesTextOutline = settings.textOutline || settings.backgroundStyle === "outline";
  return (
    <>
      {" "}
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
    </>
  );
}

export function SubtitleBackgroundFields({ settings, update }: StyleProps) {
  const t = useT();
  const isBoxStyle = settings.backgroundStyle === "box";
  return (
    <>
      {" "}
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
    </>
  );
}
