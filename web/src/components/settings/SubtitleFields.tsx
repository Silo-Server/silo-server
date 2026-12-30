import { useId, type ReactNode } from "react";
import { namedLanguageOptionsFor } from "@/lib/languageOptions";
import { PercentInput } from "@/components/settings/PercentInput";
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
import { settingLabel, settingUnsetLabel } from "@/lib/settingsText";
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
import { subtitlePlaceText, type DrawnSubtitle, type SubtitlePlace } from "@/lib/subtitlePosition";
import {
  SubtitlePlaceReset,
  SubtitlePlaceStepper,
} from "@/components/settings/SubtitlePositionControls";
import { buttonVariants } from "@/components/ui/button";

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
  labelForControl?: boolean;
  children: (props: { id: string; labelId: string; descriptionId: string }) => ReactNode;
}

export function SettingRow({
  label,
  description,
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

export function SubtitleBehaviorFields({
  subtitleLanguage,
  subtitleMode,
  showForcedSubtitles,
  suggestedLanguages,
  disabled,
  onChange,
}: {
  subtitleLanguage: string;
  subtitleMode: string;
  showForcedSubtitles: boolean;
  suggestedLanguages?: readonly string[];
  disabled?: boolean;
  onChange: (key: SettingKey, value: string | boolean | null) => void;
}) {
  const t = useT();
  const subtitleLanguageOptions = namedLanguageOptionsFor(
    SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
    subtitleLanguage,
    suggestedLanguages,
  );
  const subtitleModes = optionsFor(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]);
  const noSubtitleLanguage = settingUnsetLabel(
    SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE],
  );
  return (
    <>
      {" "}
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
              disabled={disabled}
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
      <SettingRow
        label={t("web.settings.subtitleAppearance.subtitles.behaviorLabel")}
        description={t("web.settings.subtitleAppearance.subtitles.behaviorDescription")}
      >
        {({ id, descriptionId }) => (
          <Select
            value={subtitleMode}
            onValueChange={(value) => onChange(SETTING_KEYS.PLAYBACK_SUBTITLE_MODE, value)}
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

export function SubtitlePreview({ settings }: { settings: SubtitleAppearance }) {
  const t = useT();
  const { containerStyle, cueStyle } = computeSubtitleStyles(settings);
  return (
    <div
      className="surface-panel-subtle relative overflow-hidden rounded-[1.3rem]"
      style={{ aspectRatio: "16 / 9", background: "linear-gradient(135deg, #0f0f1a, #1a1a3e)" }}
    >
      <div
        className="absolute inset-x-0 z-10 flex flex-col items-center gap-1"
        style={containerStyle}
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
  // A stored font only another client has is listed under its own name, so
  // every font here can be picked over it.
  const fonts = FONT_FAMILY_OPTIONS.some((option) => option.value === settings.fontFamily)
    ? FONT_FAMILY_OPTIONS
    : [{ value: settings.fontFamily, label: settings.fontFamily }, ...FONT_FAMILY_OPTIONS];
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
              {fonts.map((option) => (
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

export function SubtitleBackgroundFields({
  settings,
  update,
  moved = false,
  placeUnread = false,
}: StyleProps & {
  /** The text was moved on this device, so no preset is the current one. */
  moved?: boolean;
  /** It may have been moved, so the preset shown can be picked again. */
  placeUnread?: boolean;
}) {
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
            value={moved || placeUnread ? "" : settings.position}
            onValueChange={(value) => update("position", value as SubtitleAppearance["position"])}
          >
            <SelectTrigger id={id} aria-describedby={descriptionId} className="w-full sm:w-48">
              <SelectValue
                placeholder={
                  moved
                    ? t("web.subtitles.move.moved")
                    : POSITION_OPTIONS.find(({ value }) => value === settings.position)?.label
                }
              />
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

const STEP_BUTTON = buttonVariants({ variant: "outline", size: "icon-sm" });

/** Moves subtitles off their preset on one device. */
export function SubtitlePositionFields({
  position,
  place,
  drawn,
  onChange,
}: {
  position: SubtitleAppearance["position"];
  place: SubtitlePlace;
  /** Where the text is drawn in a player on this screen held sideways. */
  drawn: DrawnSubtitle;
  onChange: (place: SubtitlePlace) => void;
}) {
  const t = useT();
  return (
    <>
      {(["height", "horizontal"] as const).map((axis) => (
        <SettingRow key={axis} label={t(`web.subtitles.move.${axis}`)} labelForControl={false}>
          {({ labelId }) => (
            <SubtitlePlaceStepper
              axis={axis}
              place={place}
              drawn={drawn}
              onChange={onChange}
              labelId={labelId}
              buttonClassName={STEP_BUTTON}
            />
          )}
        </SettingRow>
      ))}
      <SettingRow
        label={t("web.subtitles.move.title")}
        description={t("web.subtitles.move.deviceNote")}
        labelForControl={false}
      >
        {() => (
          <div className="flex flex-wrap items-center gap-3">
            <span className="text-muted-foreground text-sm">
              {subtitlePlaceText(t, place, position)}
            </span>
            <SubtitlePlaceReset
              place={place}
              onChange={onChange}
              className={buttonVariants({ variant: "outline", size: "sm" })}
            />
          </div>
        )}
      </SettingRow>
    </>
  );
}
