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

import {
  EDGE_GAP,
  EDGE_INSET,
  POSTER_REFERENCE_WIDTH,
  TEXT_SCALE_FACTOR_CSS,
  overlayLength,
  setLegacyLength,
  type ScalingMode,
} from "./overlayScale";
import { TOP_BADGE_COMPACT_ICON_GAP, TOP_BADGE_COMPACT_PADDING_INLINE } from "./topBadgeFit";

// An uploaded image that replaces a whole badge is this many times the
// height of the text badge it stands in for, so a logo reads as a logo.
const VALUE_IMAGE_SCALE = 1.6;

export const POSTER_VARS = {
  edgeInset: "--card-overlay-edge-inset",
  edgeGap: "--card-overlay-edge-gap",
  stackGap: "--card-overlay-stack-gap",
  fontSize: "--card-overlay-font-size",
  paddingInline: "--card-overlay-padding-inline",
  compactPaddingInline: "--card-overlay-compact-padding-inline",
  paddingBlock: "--card-overlay-padding-block",
  borderRadius: "--card-overlay-border-radius",
  borderWidth: "--card-overlay-border-width",
  borderLeftWidth: "--card-overlay-border-left-width",
  iconSize: "--card-overlay-icon-size",
  iconGap: "--card-overlay-icon-gap",
  compactIconGap: "--card-overlay-compact-icon-gap",
  imageHeight: "--card-overlay-image-height",
  textShadowX: "--card-overlay-text-shadow-x",
  textShadowY: "--card-overlay-text-shadow-y",
  textShadowBlur: "--card-overlay-text-shadow-blur",
  boxShadowX: "--card-overlay-box-shadow-x",
  boxShadowY: "--card-overlay-box-shadow-y",
  boxShadowBlur: "--card-overlay-box-shadow-blur",
  boxShadowSpread: "--card-overlay-box-shadow-spread",
} as const;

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

function shadowValue(
  shadow: OverlayShadow,
  mode: ScalingMode,
  variables: { x: string; y: string; blur: string; spread?: string },
): string {
  const lengths = [
    overlayLength(shadow.x, mode, variables.x),
    overlayLength(shadow.y, mode, variables.y),
    overlayLength(shadow.blur, mode, variables.blur),
  ];
  if (variables.spread) {
    lengths.push(overlayLength(shadow.spread ?? 0, mode, variables.spread));
  }
  return [...lengths, shadow.color].join(" ");
}

export function applyLegacyPosterScale(
  element: HTMLElement,
  width: number,
  preset: OverlayPreset,
  borderRadius: number,
) {
  if (width <= 0) return;
  const scale = width / POSTER_REFERENCE_WIDTH;

  setLegacyLength(element, POSTER_VARS.edgeInset, EDGE_INSET, scale);
  setLegacyLength(element, POSTER_VARS.edgeGap, EDGE_GAP, scale);
  setLegacyLength(element, POSTER_VARS.stackGap, preset.stackGap, scale);
  setLegacyLength(element, POSTER_VARS.fontSize, preset.fontSize, scale);
  setLegacyLength(element, POSTER_VARS.paddingInline, preset.paddingInline, scale);
  setLegacyLength(
    element,
    POSTER_VARS.compactPaddingInline,
    Math.min(TOP_BADGE_COMPACT_PADDING_INLINE, preset.paddingInline),
    scale,
  );
  setLegacyLength(element, POSTER_VARS.paddingBlock, preset.paddingBlock, scale);
  setLegacyLength(element, POSTER_VARS.iconSize, preset.iconSize, scale);
  setLegacyLength(element, POSTER_VARS.iconGap, preset.iconGap, scale);
  setLegacyLength(
    element,
    POSTER_VARS.compactIconGap,
    Math.min(TOP_BADGE_COMPACT_ICON_GAP, preset.iconGap),
    scale,
  );
  setLegacyLength(element, POSTER_VARS.imageHeight, valueImageHeight(preset), scale);
  if (preset.borderRadius !== "full") {
    setLegacyLength(element, POSTER_VARS.borderRadius, borderRadius, scale);
  }
  if (preset.borderWidth !== undefined) {
    setLegacyLength(element, POSTER_VARS.borderWidth, preset.borderWidth, scale);
  }
  if (preset.borderLeftWidth !== undefined) {
    setLegacyLength(element, POSTER_VARS.borderLeftWidth, preset.borderLeftWidth, scale);
  }
  if (preset.textShadow) {
    setLegacyLength(element, POSTER_VARS.textShadowX, preset.textShadow.x, scale);
    setLegacyLength(element, POSTER_VARS.textShadowY, preset.textShadow.y, scale);
    setLegacyLength(element, POSTER_VARS.textShadowBlur, preset.textShadow.blur, scale);
  }
  if (preset.boxShadow) {
    setLegacyLength(element, POSTER_VARS.boxShadowX, preset.boxShadow.x, scale);
    setLegacyLength(element, POSTER_VARS.boxShadowY, preset.boxShadow.y, scale);
    setLegacyLength(element, POSTER_VARS.boxShadowBlur, preset.boxShadow.blur, scale);
    setLegacyLength(element, POSTER_VARS.boxShadowSpread, preset.boxShadow.spread ?? 0, scale);
  }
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
  const length = (pixels: number, legacyVariable: string) =>
    overlayLength(pixels, scalingMode, legacyVariable);
  const padInlinePx = compact
    ? Math.min(TOP_BADGE_COMPACT_PADDING_INLINE, preset.paddingInline)
    : preset.paddingInline;
  const padInlineVar = compact ? POSTER_VARS.compactPaddingInline : POSTER_VARS.paddingInline;
  const iconGapPx = compact ? Math.min(TOP_BADGE_COMPACT_ICON_GAP, preset.iconGap) : preset.iconGap;
  const iconGapVar = compact ? POSTER_VARS.compactIconGap : POSTER_VARS.iconGap;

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
        : `var(${POSTER_VARS.borderRadius}, ${baseRadius})`;

  const baseFont = length(preset.fontSize, POSTER_VARS.fontSize);
  const scaledFont =
    contentScale === 1
      ? `calc(${baseFont} * ${TEXT_SCALE_FACTOR_CSS})`
      : `calc(${baseFont} * ${TEXT_SCALE_FACTOR_CSS} * ${Number(contentScale.toFixed(4))})`;

  const geometry: CSSProperties = {
    columnGap: length(iconGapPx, iconGapVar),
    rowGap: length(iconGapPx, iconGapVar),
    paddingInline: length(padInlinePx, padInlineVar),
    paddingBlock: length(preset.paddingBlock, POSTER_VARS.paddingBlock),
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
    geometry.borderWidth = length(preset.borderWidth, POSTER_VARS.borderWidth);
    if (rail === "left") geometry.borderLeftWidth = 0;
    if (rail === "right") geometry.borderRightWidth = 0;
  }
  if (preset.borderLeftWidth !== undefined && badge.accentColor !== undefined && rail !== "left") {
    geometry.borderLeftWidth = length(preset.borderLeftWidth, POSTER_VARS.borderLeftWidth);
  }
  if (preset.textShadow) {
    geometry.textShadow = shadowValue(preset.textShadow, scalingMode, {
      x: POSTER_VARS.textShadowX,
      y: POSTER_VARS.textShadowY,
      blur: POSTER_VARS.textShadowBlur,
    });
  }
  if (preset.boxShadow) {
    geometry.boxShadow = shadowValue(preset.boxShadow, scalingMode, {
      x: POSTER_VARS.boxShadowX,
      y: POSTER_VARS.boxShadowY,
      blur: POSTER_VARS.boxShadowBlur,
      spread: POSTER_VARS.boxShadowSpread,
    });
  }
  return geometry;
}
