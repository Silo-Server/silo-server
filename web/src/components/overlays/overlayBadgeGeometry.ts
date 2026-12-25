import type { CSSProperties } from "react";

import { WORDMARK_TEXT, badgeFontWeight, formatOverlayLines } from "@/lib/overlays";
import type {
  OverlayData,
  OverlayIconId,
  OverlayItemConfig,
  OverlayPreset,
  OverlayShadow,
  RenderableOverlay,
} from "@/lib/overlays";

import { TEXT_SCALE_FACTOR_CSS, overlayLength, type ScalingMode } from "./overlayScale";
import { TOP_BADGE_COMPACT_ICON_GAP, TOP_BADGE_COMPACT_PADDING_INLINE } from "./topBadgeFit";

// An uploaded image that replaces a whole badge is this many times the
// height of the text badge it stands in for, so a logo reads as a logo.
const VALUE_IMAGE_SCALE = 1.6;

// Set by CardOverlays from the drawn badge's own radius and the card's width.
export const BORDER_RADIUS_VAR = "--card-overlay-border-radius";

export type Rail = "left" | "right";

export interface ResolvedBadge {
  def: RenderableOverlay["def"];
  label: string;
  formatLines: string[];
  accentColor: string | undefined;
  iconId: OverlayIconId | null;
  // Uploaded image refs: one in the icon's place, or one for the whole badge.
  image: string | null;
  valueImage: string | null;
  valueKey: string | null;
  // The rating's source mark and bare score, when the badge has both.
  sourceMark: string | null;
  score: string | null;
}

export function valueImageHeight(preset: OverlayPreset): number {
  return (preset.fontSize + preset.paddingBlock * 2) * VALUE_IMAGE_SCALE;
}

function shadowValue(shadow: OverlayShadow, mode: ScalingMode, withSpread = false): string {
  const lengths = [shadow.x, shadow.y, shadow.blur];
  if (withSpread) lengths.push(shadow.spread ?? 0);
  return [...lengths.map((pixels) => overlayLength(pixels, mode)), shadow.color].join(" ");
}

// imageOnly draws a custom overlay's default image in place of the whole
// badge, the way a value image replaces it, rather than beside a label.
export function resolveBadge(
  def: RenderableOverlay["def"],
  data: OverlayData,
  preset: OverlayPreset,
  config: OverlayItemConfig | undefined,
  imageOnly = false,
): ResolvedBadge | null {
  const label = def.getValue(data);
  if (!label) return null;
  const dynamicIcon = def.getIcon ? def.getIcon(data) : null;
  const candidateIcon = dynamicIcon ?? def.iconId ?? null;
  const showIcon =
    def.iconCapable && candidateIcon !== null && (config?.showIcon ?? preset.preferIcon);
  const valueKey = def.getValueKey?.(data) ?? null;
  const score = def.getScore?.(data) ?? null;
  const valueImage =
    (valueKey !== null && config?.valueImages?.[valueKey]) ||
    (imageOnly ? (config?.image ?? null) : null);
  return {
    def,
    label,
    formatLines: formatOverlayLines(def.id, data),
    // The viewer's own accent wins; a data-driven accent (amber for a title
    // that needs attention) comes before the badge's default.
    accentColor: config?.accentColor ?? def.getAccent?.(data) ?? def.defaultAccent,
    iconId: showIcon ? candidateIcon : null,
    image: imageOnly ? null : (config?.image ?? null),
    valueImage,
    valueKey,
    sourceMark: def.sourceMark && score !== null ? def.sourceMark : null,
    score,
  };
}

// A wordmark icon (HDR10, ATMOS, ...) spells its text as the mark itself; when
// the label says the same thing, showing both reads "HDR10 HDR10".
export function labelRedundantWithIcon(badge: ResolvedBadge, labelText = badge.label): boolean {
  if (!badge.iconId) return false;
  const mark = WORDMARK_TEXT[badge.iconId];
  return mark !== undefined && mark.toLowerCase() === labelText.trim().toLowerCase();
}

export function buildBadgeGeometry(
  badge: ResolvedBadge,
  preset: OverlayPreset,
  scalingMode: ScalingMode,
  options: { rail?: Rail; compact?: boolean; contentScale?: number },
): CSSProperties {
  const { rail, compact = false, contentScale = 1 } = options;
  const length = (pixels: number) => overlayLength(pixels, scalingMode);
  const padInlinePx = compact
    ? Math.min(TOP_BADGE_COMPACT_PADDING_INLINE, preset.paddingInline)
    : preset.paddingInline;
  const iconGapPx = compact ? Math.min(TOP_BADGE_COMPACT_ICON_GAP, preset.iconGap) : preset.iconGap;

  // A preset that follows the theme's corners names the theme's radius token;
  // any other radius, such as a style's shape, is drawn as declared.
  const baseRadius = preset.borderRadiusVariable
    ? `var(${preset.borderRadiusVariable}, ${preset.borderRadius}px)`
    : `${preset.borderRadius}px`;
  const radius =
    preset.borderRadius === "full"
      ? "9999px"
      : scalingMode === "fixed"
        ? baseRadius
        : `var(${BORDER_RADIUS_VAR}, ${baseRadius})`;

  const baseFont = length(preset.fontSize);
  const scaledFont =
    contentScale === 1
      ? `calc(${baseFont} * ${TEXT_SCALE_FACTOR_CSS})`
      : `calc(${baseFont} * ${TEXT_SCALE_FACTOR_CSS} * ${Number(contentScale.toFixed(4))})`;

  const geometry: CSSProperties = {
    columnGap: length(iconGapPx),
    rowGap: length(iconGapPx),
    paddingInline: length(padInlinePx),
    paddingBlock: length(preset.paddingBlock),
    // The inline size beats the preset's rem class, so it carries the
    // text size itself: browser default and in-app scale (#1796), capped at
    // 1.35x so large text doesn't cover small posters.
    fontSize: scaledFont,
    fontWeight: badgeFontWeight(preset.fontWeight),
    textTransform: preset.uppercase ? "uppercase" : "none",
  };
  if (rail) {
    // A badge on an edge rail is a tab: flush against the card edge, square
    // on that side, rounded on the side facing the artwork. Longhands only,
    // so React never mixes them with the borderRadius shorthand.
    const outer = rail === "left" ? "Left" : "Right";
    const inner = rail === "left" ? "Right" : "Left";
    geometry[`borderTop${inner}Radius`] = radius;
    geometry[`borderBottom${inner}Radius`] = radius;
    geometry[`borderTop${outer}Radius`] = 0;
    geometry[`borderBottom${outer}Radius`] = 0;
  } else {
    geometry.borderRadius = radius;
  }
  if (preset.borderWidth !== undefined) {
    geometry.borderWidth = length(preset.borderWidth);
    if (rail === "left") geometry.borderLeftWidth = 0;
    if (rail === "right") geometry.borderRightWidth = 0;
  }
  if (preset.borderLeftWidth !== undefined && badge.accentColor !== undefined && rail !== "left") {
    geometry.borderLeftWidth = length(preset.borderLeftWidth);
  }
  if (preset.textShadow) {
    geometry.textShadow = shadowValue(preset.textShadow, scalingMode);
  }
  if (preset.boxShadow) {
    geometry.boxShadow = shadowValue(preset.boxShadow, scalingMode, true);
  }
  return geometry;
}
