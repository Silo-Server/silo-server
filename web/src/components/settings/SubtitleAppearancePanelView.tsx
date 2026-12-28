import { useId, useRef, type ReactNode } from "react";
import { RotateCcw, X } from "lucide-react";
import { Dialog as DialogPrimitive } from "radix-ui";
import { usePercentDraft } from "@/hooks/usePercentDraft";
import { useT } from "@/i18n";
import {
  BACKGROUND_STYLE_OPTIONS,
  BG_COLOR_PALETTE,
  FONT_COLOR_PALETTE,
  FONT_FAMILY_OPTIONS,
  FONT_SIZE_OPTIONS,
  POSITION_OPTIONS,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import {
  DEFAULT_SUBTITLE_BRIGHTNESS,
  subtitleBrightnessFilter,
  type SubtitleBrightness,
  type SubtitleDynamicRange,
} from "@/lib/subtitleBrightness";
import {
  isMoved,
  subtitlePlaceText,
  UNMOVED,
  type DrawnSubtitle,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";
import {
  SubtitlePlaceReset,
  SubtitlePlaceStepper,
} from "@/components/settings/SubtitlePositionControls";
import { SubtitlePreviewText } from "@/components/settings/SubtitlePreviewText";
import { usePreviewedSubtitle } from "@/hooks/usePreviewedSubtitle";
import { isImeComposing } from "@/lib/imeComposition";

const STEP_BUTTON =
  "inline-flex h-9 min-w-9 items-center justify-center rounded-full bg-white/[0.06] text-white/75 transition-colors hover:bg-white/10 hover:text-white focus-visible:ring-2 focus-visible:ring-white/70 focus-visible:outline-none ";

export interface SubtitleAppearancePanelViewProps {
  /** Whether the panel is open. */
  open: boolean;
  /** Current appearance value. Parent owns parsing and serialization. */
  value: SubtitleAppearance;
  /**
   * Apply a partial patch to the current value. The parent decides how to
   * persist (auto-save in the player; mutation-bound in admin), and is
   * expected to feed the next value back via `value` (optimistic OK).
   */
  onChange: (patch: Partial<SubtitleAppearance>) => void;
  /** Where the text was moved to on the device. A preset picked takes it back. */
  place?: SubtitlePlace;
  /** Moves the text; without it only the presets show. */
  onPlaceChange?: (place: SubtitlePlace) => void;
  /** Why the subtitles on screen can't be moved. */
  moveBlockedReason?: string;
  /** Where the player draws its text. Elsewhere steps start from the preview's. */
  drawn?: DrawnSubtitle;
  brightnessSupported?: boolean;
  brightness?: SubtitleBrightness;
  brightnessDisabled?: boolean;
  activeDynamicRange?: SubtitleDynamicRange;
  onBrightnessChange?: (patch: Partial<SubtitleBrightness>) => void;
  /** Close affordance (Escape key + backdrop press + chrome × button). */
  onClose: () => void;
  /** Whether to render the footer reset action. */
  canReset?: boolean;
  resetDisabled?: boolean;
  loadFeedback?: ReactNode;
  /** Reset action — clears the override / restores the fallback style. */
  onReset?: () => void;
  /** Reset button label. Defaults to "Use fallback style". */
  resetLabel?: string;
  /**
   * Small contextual eyebrow above the title — "Captions" in player,
   * something like "admin · Apple TV 4K" in admin. Defaults to "Captions".
   */
  eyebrow?: string;
  /** Footer status message on the right. Defaults to auto-save copy. */
  status?: string;
}

/**
 * Pure view of the subtitle appearance panel — preview, sectioned form,
 * and chrome — with no data-fetching of its own. Both the in-player panel
 * and the admin override dialog wrap this with their own hook layer so the
 * UI is identical wherever subtitles are tuned.
 */
export function SubtitleAppearancePanelView({
  open,
  value,
  onChange,
  place = UNMOVED,
  onPlaceChange,
  moveBlockedReason,
  drawn: drawnInPlayer,
  brightnessSupported,
  brightness = DEFAULT_SUBTITLE_BRIGHTNESS,
  brightnessDisabled,
  activeDynamicRange,
  onBrightnessChange,
  onClose,
  canReset = true,
  resetDisabled,
  loadFeedback,
  onReset,
  resetLabel: resetLabelProp,
  eyebrow: eyebrowProp,
  status: statusProp,
}: SubtitleAppearancePanelViewProps) {
  const t = useT();
  const resetLabel = resetLabelProp ?? t("web.settings.subtitlePanel.resetDefault");
  const eyebrow = eyebrowProp ?? t("web.settings.subtitlePanel.eyebrowDefault");
  const status = statusProp ?? t("web.settings.subtitlePanel.statusDefault");
  const rangeLabels = {
    sdr: t("web.settings.subtitlePanel.brightnessSdr"),
    hdr: t("web.settings.subtitlePanel.brightnessHdr"),
    dolbyVision: t("web.settings.subtitlePanel.brightnessDolbyVision"),
  };
  const previewed = usePreviewedSubtitle(value.position);
  const drawn = drawnInPlayer ?? previewed.drawn;
  const moveLabelId = useId();

  // Escape, a press outside the panel, and the × button all close through
  // here. Blur first: the panel unmounts on close, and React does not
  // dispatch blur for a removed input, so a typed opacity would be lost.
  const close = () => {
    if (document.activeElement instanceof HTMLElement) document.activeElement.blur();
    onClose();
  };

  // Radix returns focus only to a Dialog.Trigger, and the panel opens from
  // plain buttons, so remember what had focus on open and go back there.
  const openerRef = useRef<HTMLElement | null>(null);

  // Radix Dialog traps focus in the panel and hides the page behind it from
  // assistive tech. Inside a
  // fullscreen player only the fullscreen element is painted, so the panel
  // portals there.
  return (
    <DialogPrimitive.Root open={open} onOpenChange={(next) => !next && close()}>
      <DialogPrimitive.Portal container={document.fullscreenElement ?? document.body}>
        {/* Backdrop — dims whatever's behind the panel. A press that starts on
            it closes the panel; a text selection dragged out of the panel
            does not. */}
        <DialogPrimitive.Overlay
          data-page-dim="70"
          className="player-subtitle-panel fixed inset-0 z-[70] flex items-center justify-center bg-black/70 p-4 backdrop-blur-sm"
        >
          <DialogPrimitive.Content
            aria-describedby={undefined}
            onOpenAutoFocus={() => {
              openerRef.current =
                document.activeElement instanceof HTMLElement ? document.activeElement : null;
            }}
            onCloseAutoFocus={(e) => {
              e.preventDefault();
              openerRef.current?.focus();
            }}
            className="relative w-full max-w-[640px] overflow-hidden rounded-2xl border border-white/10 bg-[#111114]/95 text-white shadow-2xl ring-1 ring-black/40 backdrop-blur-xl outline-none"
          >
            {/* Header */}
            <div className="flex items-center justify-between border-b border-white/[0.08] px-5 py-3.5">
              <div className="flex flex-col">
                <div className="text-xs font-semibold tracking-[0.22em] text-white/65 uppercase">
                  {eyebrow}
                </div>
                <DialogPrimitive.Title className="text-[1.0625rem] font-semibold tracking-tight text-white">
                  {t("web.settings.subtitlePanel.title")}
                </DialogPrimitive.Title>
              </div>
              <button
                type="button"
                onClick={close}
                aria-label={t("web.settings.subtitlePanel.close")}
                className="flex h-9 w-9 items-center justify-center rounded-full text-white/70 transition-colors hover:bg-white/10 hover:text-white focus-visible:ring-2 focus-visible:ring-white/70 focus-visible:outline-none"
              >
                <X className="h-[18px] w-[18px]" />
              </button>
            </div>

            {/* Live preview */}
            <div className="relative mx-auto mt-5 aspect-video h-[min(12rem,24vh)] max-w-[calc(100%-2.5rem)] overflow-hidden rounded-lg border border-white/[0.06] bg-[linear-gradient(135deg,#1f2937_0%,#0b0f1a_60%,#1e293b_100%)]">
              <div
                aria-hidden="true"
                className="pointer-events-none absolute inset-0 opacity-[0.12] mix-blend-overlay"
                style={{
                  backgroundImage: "radial-gradient(rgba(255,255,255,0.7) 1px, transparent 1px)",
                  backgroundSize: "3px 3px",
                }}
              />
              <SubtitlePreviewText
                settings={value}
                place={place}
                onMeasure={previewed.setMeasured}
                filter={
                  brightnessSupported
                    ? subtitleBrightnessFilter(brightness[activeDynamicRange ?? "sdr"])
                    : undefined
                }
                lines={[
                  t("web.settings.subtitlePanel.previewLine1"),
                  t("web.settings.subtitlePanel.previewLine2"),
                ]}
              />
            </div>

            {/* Scrollable body */}
            <div className="overlay-scroll max-h-[52vh] space-y-6 overflow-y-auto px-5 py-5">
              {loadFeedback}
              {brightnessSupported && onBrightnessChange && (
                <>
                  <Section label={t("web.settings.subtitlePanel.brightness")}>
                    {activeDynamicRange && (
                      <span className="inline-block rounded-full bg-white/10 px-2.5 py-1 text-xs text-white">
                        {t("web.settings.subtitlePanel.brightnessActiveRange", {
                          range: rangeLabels[activeDynamicRange],
                        })}
                      </span>
                    )}
                    <p className="text-[0.8125rem] text-white/65">
                      {t("web.settings.subtitlePanel.brightnessDescription")}
                    </p>
                    {(["sdr", "hdr", "dolbyVision"] as const).map((range) => (
                      <Row key={range} label={rangeLabels[range]}>
                        <PercentField
                          ariaLabel={rangeLabels[range]}
                          min={10}
                          value={brightness[range]}
                          disabled={brightnessDisabled}
                          onChange={(next) => onBrightnessChange({ [range]: next })}
                        />
                      </Row>
                    ))}
                  </Section>
                  <Divider />
                </>
              )}
              {/* Text */}
              <Section label={t("web.settings.subtitlePanel.text")}>
                <Row label={t("web.settings.subtitlePanel.size")}>
                  <PillGroup
                    options={FONT_SIZE_OPTIONS}
                    value={value.fontSize}
                    onChange={(v) => onChange({ fontSize: v })}
                  />
                </Row>
                <Row label={t("web.settings.subtitlePanel.font")}>
                  <PillGroup
                    options={FONT_FAMILY_OPTIONS}
                    value={value.fontFamily}
                    onChange={(v) => onChange({ fontFamily: v })}
                  />
                </Row>
                <Row label={t("web.settings.subtitlePanel.color")}>
                  <ColorSwatchRow
                    colors={FONT_COLOR_PALETTE}
                    value={value.fontColor}
                    onChange={(v) => onChange({ fontColor: v })}
                  />
                </Row>
                <Row label={t("web.settings.subtitlePanel.opacity")}>
                  <PercentField
                    value={value.textOpacity}
                    onChange={(v) => onChange({ textOpacity: v })}
                    ariaLabel={t("web.settings.subtitlePanel.textOpacity")}
                  />
                </Row>
                <Row label={t("web.settings.subtitlePanel.outline")}>
                  <ToggleSwitch
                    checked={value.textOutline}
                    onChange={(v) => onChange({ textOutline: v })}
                    label={t("web.settings.subtitlePanel.textOutline")}
                  />
                </Row>
              </Section>

              <Divider />

              {/* Background */}
              <Section label={t("web.settings.subtitlePanel.background")}>
                <Row label={t("web.settings.subtitlePanel.style")}>
                  <PillGroup
                    options={BACKGROUND_STYLE_OPTIONS}
                    value={value.backgroundStyle}
                    onChange={(v) => onChange({ backgroundStyle: v })}
                  />
                </Row>
                {value.backgroundStyle === "box" && (
                  <>
                    <Row label={t("web.settings.subtitlePanel.opacity")}>
                      <PercentField
                        min={0}
                        value={value.backgroundOpacity}
                        onChange={(v) => onChange({ backgroundOpacity: v })}
                        ariaLabel={t("web.settings.subtitlePanel.backgroundOpacity")}
                      />
                    </Row>
                    <Row label={t("web.settings.subtitlePanel.color")}>
                      <ColorSwatchRow
                        colors={BG_COLOR_PALETTE}
                        value={value.backgroundColor}
                        onChange={(v) => onChange({ backgroundColor: v })}
                      />
                    </Row>
                  </>
                )}
              </Section>

              <Divider />

              {/* Position */}
              <Section label={t("web.settings.subtitlePanel.position")}>
                <Row label={t("web.settings.subtitlePanel.vertical")}>
                  <PillGroup
                    options={POSITION_OPTIONS}
                    value={isMoved(place) ? null : value.position}
                    onChange={(v) => onChange({ position: v })}
                  />
                </Row>
                {onPlaceChange && (
                  <>
                    {(["height", "horizontal"] as const).map((axis) => (
                      <Row
                        key={axis}
                        label={t(`web.subtitles.move.${axis}`)}
                        labelId={`${moveLabelId}-${axis}`}
                      >
                        <SubtitlePlaceStepper
                          axis={axis}
                          place={place}
                          drawn={drawn}
                          onChange={onPlaceChange}
                          disabled={Boolean(moveBlockedReason)}
                          labelId={`${moveLabelId}-${axis}`}
                          buttonClassName={STEP_BUTTON}
                        />
                      </Row>
                    ))}
                    <Row label={subtitlePlaceText(t, place, value.position)}>
                      <SubtitlePlaceReset
                        place={place}
                        onChange={onPlaceChange}
                        className={`${STEP_BUTTON} px-3 text-[0.8125rem]`}
                      />
                    </Row>
                    <p className="text-[0.8125rem] text-white/65">
                      {moveBlockedReason ?? t("web.subtitles.move.deviceNote")}
                    </p>
                  </>
                )}
              </Section>
            </div>

            {/* Footer */}
            <div className="flex items-center justify-between gap-3 border-t border-white/[0.08] bg-black/30 px-5 py-3">
              {canReset && onReset ? (
                <button
                  type="button"
                  onClick={onReset}
                  disabled={resetDisabled}
                  className="inline-flex items-center gap-1.5 rounded-full px-3 py-1.5 text-[0.8125rem] text-white/70 transition-colors hover:bg-white/10 hover:text-white focus-visible:ring-2 focus-visible:ring-white/70 focus-visible:outline-none disabled:pointer-events-none disabled:text-white/55"
                >
                  <RotateCcw className="h-3.5 w-3.5" />
                  {resetLabel}
                </button>
              ) : (
                <span aria-hidden="true" />
              )}
              <div className="text-xs tracking-wide text-white/65 uppercase">{status}</div>
            </div>
          </DialogPrimitive.Content>
        </DialogPrimitive.Overlay>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  );
}

/* ─────────────────────────────────────────────────────────────────────
   Internal form primitives — bespoke for the dark glass aesthetic.
   Kept local (rather than reaching for shadcn) so the panel matches the
   immersive, always-black chrome wherever it's hosted.
   ───────────────────────────────────────────────────────────────────── */

function Section({ label, children }: { label: string; children: ReactNode }) {
  return (
    <section className="space-y-3">
      <div className="text-xs font-semibold tracking-[0.2em] text-white/65 uppercase">{label}</div>
      <div className="space-y-3">{children}</div>
    </section>
  );
}

function Row({
  label,
  labelId,
  children,
}: {
  label: string;
  labelId?: string;
  children: ReactNode;
}) {
  return (
    <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:gap-4">
      <div id={labelId} className="text-[0.8125rem] text-white/80 sm:w-24 sm:shrink-0">
        {label}
      </div>
      <div className="min-w-0 flex-1">{children}</div>
    </div>
  );
}

function Divider() {
  return <div className="h-px w-full bg-white/[0.06]" />;
}

interface PillOption<T extends string> {
  value: T;
  label: string;
}

function PillGroup<T extends string>({
  options,
  value,
  onChange,
}: {
  options: readonly PillOption<T>[];
  /** Null when none of the options is the current one. */
  value: T | null;
  onChange: (v: T) => void;
}) {
  return (
    <div role="radiogroup" className="flex flex-wrap gap-1.5">
      {options.map((option) => {
        const active = option.value === value;
        return (
          <button
            key={option.value}
            type="button"
            role="radio"
            aria-checked={active}
            onClick={() => onChange(option.value)}
            className={`inline-flex items-center rounded-full px-3 py-1 text-[0.8125rem] font-medium transition-colors focus-visible:ring-2 focus-visible:ring-white/70 focus-visible:outline-none ${
              active
                ? "bg-white text-black"
                : "bg-white/[0.06] text-white/75 hover:bg-white/10 hover:text-white"
            }`}
          >
            {option.label}
          </button>
        );
      })}
    </div>
  );
}

function ColorSwatchRow({
  colors,
  value,
  onChange,
}: {
  colors: readonly { hex: string; label: string }[];
  value: string;
  onChange: (hex: string) => void;
}) {
  return (
    <div role="radiogroup" className="flex flex-wrap gap-2">
      {colors.map((color) => {
        const active = color.hex.toLowerCase() === value.toLowerCase();
        return (
          <button
            key={color.hex}
            type="button"
            role="radio"
            aria-checked={active}
            aria-label={color.label}
            title={color.label}
            onClick={() => onChange(color.hex)}
            className={`relative h-7 w-7 rounded-full transition-transform focus-visible:ring-2 focus-visible:ring-white/70 focus-visible:outline-none ${
              active ? "scale-110" : "hover:scale-105"
            }`}
            style={{
              backgroundColor: color.hex,
              boxShadow: active
                ? "0 0 0 2px rgb(255 255 255 / 0.9), 0 0 0 4px rgb(0 0 0 / 0.6)"
                : "inset 0 0 0 1px rgb(255 255 255 / 0.18)",
            }}
          />
        );
      })}
    </div>
  );
}

/** A typed percentage value, for controls where dragging a slider is more
 * fiddly than just typing the number — opacity wants precision at the low
 * end where a few percent is the difference between legible and not. */
const PERCENT_SIGN = "%";

function PercentField({
  value,
  onChange,
  min = 1,
  disabled,
  ariaLabel,
}: {
  value: number;
  onChange: (v: number) => void;
  min?: number;
  disabled?: boolean;
  ariaLabel?: string;
}) {
  const { draft, setDraft, commit } = usePercentDraft(value, min, onChange);

  return (
    <div className="flex items-center gap-1.5">
      <input
        type="number"
        inputMode="numeric"
        min={min}
        max={100}
        disabled={disabled}
        value={draft}
        aria-label={ariaLabel}
        onChange={(e) => setDraft(e.target.value)}
        onBlur={(e) => commit(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && !isImeComposing(e)) e.currentTarget.blur();
        }}
        className="w-14 [appearance:textfield] rounded-md border border-white/15 bg-white/[0.06] px-2 py-1 text-end text-[0.8125rem] text-white outline-none focus-visible:ring-2 focus-visible:ring-white/70 [&::-webkit-inner-spin-button]:appearance-none [&::-webkit-outer-spin-button]:appearance-none"
      />
      <span className="text-[0.8125rem] text-white/60">{PERCENT_SIGN}</span>
    </div>
  );
}

function ToggleSwitch({
  checked,
  onChange,
  label,
}: {
  checked: boolean;
  onChange: (v: boolean) => void;
  label: string;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      onClick={() => onChange(!checked)}
      className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors focus-visible:ring-2 focus-visible:ring-white/70 focus-visible:outline-none ${
        checked ? "bg-white" : "bg-white/15"
      }`}
    >
      <span
        className={`inline-block h-5 w-5 transform rounded-full shadow-md transition-transform ${
          checked
            ? "translate-x-[22px] bg-black rtl:-translate-x-[22px]"
            : "translate-x-[2px] bg-white rtl:-translate-x-[2px]"
        }`}
      />
    </button>
  );
}
