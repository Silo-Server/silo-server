import { useCallback, useLayoutEffect, useMemo, useRef, useState, type CSSProperties } from "react";

import { useLanguageNamesLoaded } from "@/lib/languageNamesLoader";
import { useUnstartedEpisodeCounts } from "@/hooks/useUnstartedEpisodeCounts";
import {
  OverlayIcon,
  WORDMARK_TEXT,
  applyOverlayStyle,
  badgeFontWeight,
  formatOverlayLines,
  getPreset,
  orderedOverlaysForPosition,
  overlayImageUrl,
  readableTextOn,
} from "@/lib/overlays";
import { cn } from "@/lib/utils";
import type {
  CardOverlayPrefs,
  OverlayData,
  OverlayDef,
  OverlayIconId,
  OverlayItemConfig,
  OverlayPosition,
  OverlayPreset,
  OverlayShadow,
} from "@/lib/overlays";

import { WatchStatusBadge } from "./CardWatchStatus";
import {
  EDGE_GAP,
  EDGE_INSET,
  POSTER_REFERENCE_WIDTH,
  TEXT_SCALE_FACTOR_CSS,
  WATCH_STATUS_GAP,
  applyLegacyWatchStatusScale,
  overlayLength,
  resolveStaticWatchStatus,
  setLegacyLength,
  supportsContainerQueryUnits,
  unstartedEpisodeCount,
  watchStatusCss,
  type CardOverlayVariant,
  type ResolvedWatchStatus,
  type ScalingMode,
  type WatchStatusState,
} from "./overlayScale";
import {
  TOP_BADGE_COMPACT_ICON_GAP,
  TOP_BADGE_COMPACT_PADDING_INLINE,
  selectTopBadgeFit,
  stackedRatingScale,
  type TopBadgeFitDecision,
} from "./topBadgeFit";

// Corner stacks render at most this many badges; anything further down the
// user's order is dropped rather than colliding with the opposite corner.
// Edge rails run along the card's height and hold one more.
const MAX_BADGES_PER_CORNER = 3;
const MAX_BADGES_PER_RAIL = 4;

// An uploaded image that replaces a whole badge is this many times the
// height of the text badge it stands in for, so a logo reads as a logo.
const VALUE_IMAGE_SCALE = 1.6;

const POSTER_VARS = {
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

function valueImageHeight(preset: OverlayPreset): number {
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

function applyLegacyPosterScale(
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

interface CardOverlaysProps {
  /** Null or omitted when badges are off or the card has no overlay metadata. */
  data?: OverlayData | null;
  prefs?: CardOverlayPrefs | null;
  /** Watch status for the top-right corner; renders even when badges are off. */
  userState?: WatchStatusState;
  variant?: CardOverlayVariant;
  /**
   * Set by hosts that draw a watch-progress bar along the bottom of the
   * artwork (ContinueWatchingCard, EpisodeRow, EpisodeCard). The bar
   * occupies the same edge strip as the bottom badge row, so the row rises
   * just clear of it; with no bar the badges stay flush in the corners.
   */
  hasProgressBar?: boolean;
}

interface ResolvedBadge {
  def: OverlayDef;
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

function resolveBadge(
  def: OverlayDef,
  data: OverlayData,
  preset: OverlayPreset,
  config: OverlayItemConfig | undefined,
): ResolvedBadge | null {
  const label = def.getValue(data);
  if (!label) return null;
  const dynamicIcon = def.getIcon ? def.getIcon(data) : null;
  const candidateIcon = dynamicIcon ?? def.iconId ?? null;
  const showIcon =
    def.iconCapable && candidateIcon !== null && (config?.showIcon ?? preset.preferIcon);
  const valueKey = def.getValueKey?.(data) ?? null;
  const score = def.getScore?.(data) ?? null;
  return {
    def,
    label,
    formatLines: formatOverlayLines(def.id, data),
    // The viewer's own accent wins; a data-driven accent (amber for a title
    // that needs attention) comes before the badge's default.
    accentColor: config?.accentColor ?? def.getAccent?.(data) ?? def.defaultAccent,
    iconId: showIcon ? candidateIcon : null,
    image: config?.image ?? null,
    valueImage: (valueKey !== null && config?.valueImages?.[valueKey]) || null,
    valueKey,
    sourceMark: def.sourceMark && score !== null ? def.sourceMark : null,
    score,
  };
}

// A wordmark icon (HDR10, ATMOS, ...) spells its text as the mark itself; when
// the label says the same thing, showing both reads "HDR10 HDR10".
function labelRedundantWithIcon(badge: ResolvedBadge, labelText = badge.label): boolean {
  if (!badge.iconId) return false;
  const mark = WORDMARK_TEXT[badge.iconId];
  return mark !== undefined && mark.toLowerCase() === labelText.trim().toLowerCase();
}

type Rail = "left" | "right";

interface BadgeProps {
  badge: ResolvedBadge;
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  rail?: Rail;
  labelOverride?: string;
  showIcon?: boolean;
  compact?: boolean;
  scaleX?: number;
  fitWordmark?: boolean;
  truncateCondensed?: boolean;
  condensedRoomPx?: number | null;
  condensedTextNaturalPx?: number | null;
  condensedMediaNaturalPx?: number | null;
  badgeRef?: React.Ref<HTMLSpanElement>;
  mediaRef?: React.Ref<HTMLSpanElement>;
  textRef?: React.Ref<HTMLSpanElement>;
  onMediaLoad?: () => void;
}

// An administrator's uploaded image. A deleted image (404) falls back to
// whatever the badge draws without it.
function UploadedImage({
  imageRef,
  alt,
  height,
  onError,
  onLoad,
}: {
  imageRef: string;
  alt: string;
  height: string;
  onError: () => void;
  onLoad?: () => void;
}) {
  return (
    <img
      src={overlayImageUrl(imageRef)}
      alt={alt}
      draggable={false}
      decoding="async"
      onError={onError}
      onLoad={onLoad}
      className="block max-w-full shrink-0 object-contain"
      style={{ height, width: "auto" }}
    />
  );
}

function buildBadgeGeometry(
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

function Badge({
  badge,
  preset,
  scalingMode,
  rail,
  labelOverride,
  showIcon = true,
  compact = false,
  scaleX = 1,
  fitWordmark = false,
  truncateCondensed = false,
  condensedRoomPx = null,
  condensedTextNaturalPx = null,
  condensedMediaNaturalPx = null,
  badgeRef,
  mediaRef,
  textRef,
  onMediaLoad,
}: BadgeProps) {
  const [failedImages, setFailedImages] = useState<ReadonlySet<string>>(() => new Set());
  const failed = (ref: string) => setFailedImages((current) => new Set(current).add(ref));
  const length = (pixels: number, legacyVariable: string) =>
    overlayLength(pixels, scalingMode, legacyVariable);
  const dataAttributes = {
    "data-overlay-badge": "",
    "data-overlay-id": badge.def.id,
    "data-overlay-value": badge.valueKey ?? undefined,
  };

  if (!labelOverride && badge.valueImage && !failedImages.has(badge.valueImage)) {
    return (
      <span ref={badgeRef} {...dataAttributes} className="inline-flex max-w-full items-center">
        <UploadedImage
          imageRef={badge.valueImage}
          alt={badge.label}
          height={length(valueImageHeight(preset), POSTER_VARS.imageHeight)}
          onError={() => failed(badge.valueImage as string)}
          onLoad={onMediaLoad}
        />
      </span>
    );
  }

  const labelText = labelOverride ?? badge.label;
  const geometry = buildBadgeGeometry(badge, preset, scalingMode, { rail, compact });

  const iconImage = showIcon && badge.image && !failedImages.has(badge.image) ? badge.image : null;
  const iconSize = length(preset.iconSize, POSTER_VARS.iconSize);
  // An uploaded image beside a rating stands for its source, so the label
  // drops the mark; the plate preset draws the mark as a chip instead.
  const sourceChip = !iconImage && preset.sourceChips && badge.sourceMark !== null;
  const scoreOnly = (iconImage !== null || sourceChip) && badge.score !== null;
  const text = scoreOnly
    ? badge.score
    : showIcon && labelRedundantWithIcon(badge, labelText)
      ? null
      : labelText;
  const chipColor = badge.accentColor ?? "#ffffff";
  const isCondensed = scaleX < 0.999;

  const chipNode = sourceChip ? (
    <span
      className="inline-block shrink-0 rounded-[0.2em] px-[0.35em] py-[0.15em] leading-none whitespace-nowrap"
      style={{
        background: chipColor,
        color: readableTextOn(chipColor),
        // The chip is its own solid fill, so a text shadow the badge draws
        // for bare artwork stays off it.
        textShadow: "none",
      }}
    >
      {badge.sourceMark}
    </span>
  ) : null;

  const mediaNode = iconImage ? (
    <span ref={mediaRef} className="inline-flex shrink-0 items-center">
      <UploadedImage
        imageRef={iconImage}
        alt=""
        height={iconSize}
        onError={() => failed(iconImage)}
        onLoad={onMediaLoad}
      />
    </span>
  ) : chipNode ? (
    isCondensed && condensedMediaNaturalPx !== null && condensedMediaNaturalPx > 0 ? (
      <span
        className="flex shrink-0 items-center overflow-hidden"
        style={{ width: `${Number((condensedMediaNaturalPx * scaleX).toFixed(2))}px` }}
      >
        <span
          ref={mediaRef}
          className="inline-flex shrink-0 items-center"
          style={{ transform: `scaleX(${scaleX})`, transformOrigin: "left center" }}
        >
          {chipNode}
        </span>
      </span>
    ) : (
      <span ref={mediaRef} className="inline-flex shrink-0 items-center">
        {chipNode}
      </span>
    )
  ) : showIcon && badge.iconId ? (
    <span
      ref={mediaRef}
      className={cn(
        "inline-flex items-center",
        fitWordmark ? "max-w-full min-w-0 shrink" : "shrink-0",
      )}
    >
      <OverlayIcon
        iconId={badge.iconId}
        size={preset.iconSize}
        cssSize={iconSize}
        fitWordmark={fitWordmark}
        className={fitWordmark ? "max-w-full shrink" : "shrink-0"}
      />
    </span>
  ) : null;

  const renderText = () => {
    if (text === null) return null;
    if (isCondensed && truncateCondensed && condensedRoomPx !== null && condensedRoomPx > 0) {
      return (
        <span
          className="block min-w-0 overflow-hidden"
          style={{ width: `${Number(condensedRoomPx.toFixed(2))}px` }}
        >
          <span
            ref={textRef}
            className="block truncate"
            style={{
              width: `${Number((condensedRoomPx / scaleX).toFixed(2))}px`,
              transform: `scaleX(${scaleX})`,
              transformOrigin: "left center",
            }}
          >
            {text}
          </span>
        </span>
      );
    }
    if (isCondensed && condensedTextNaturalPx !== null && condensedTextNaturalPx > 0) {
      return (
        <span
          className="block shrink-0 overflow-hidden"
          style={{ width: `${Number((condensedTextNaturalPx * scaleX).toFixed(2))}px` }}
        >
          <span
            ref={textRef}
            className="block whitespace-nowrap"
            style={{ transform: `scaleX(${scaleX})`, transformOrigin: "left center" }}
          >
            {text}
          </span>
        </span>
      );
    }
    return (
      <span ref={textRef} className={scoreOnly ? "shrink-0 whitespace-nowrap" : "truncate"}>
        {text}
      </span>
    );
  };

  // min-w-0 lets a band's first mark truncate when it is too wide on its own.
  return (
    <span
      ref={badgeRef}
      {...dataAttributes}
      className={`inline-flex max-w-full min-w-0 items-center gap-1 ${preset.badgeClass}`}
      style={{ ...preset.badgeStyle(badge.accentColor), ...geometry }}
    >
      {mediaNode}
      {/* A cut score ("6.") misleads, so a bare score never truncates. */}
      {renderText()}
    </span>
  );
}

// Stacks a rating's source mark (uploaded image, plate chip, or text mark)
// above its bare score inside one compact badge, scaling both proportionally
// down to 0.5x rather than cutting the score.
function StackedRatingBadge({
  badge,
  preset,
  scalingMode,
  availableWidth,
}: {
  badge: ResolvedBadge;
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  availableWidth: number;
}) {
  const [failedImages, setFailedImages] = useState<ReadonlySet<string>>(() => new Set());
  const failed = (ref: string) => setFailedImages((current) => new Set(current).add(ref));
  const key = `${badge.def.id}:${badge.sourceMark ?? ""}:${badge.score ?? ""}:${badge.image ?? ""}:${preset.id}:${preset.fontSize}`;
  const [scaleState, setScaleState] = useState<{
    key: string;
    scale: number;
    hidden: boolean;
  }>({ key, scale: 1, hidden: false });
  const badgeRef = useRef<HTMLSpanElement>(null);
  const sourceRef = useRef<HTMLSpanElement>(null);
  const scoreRef = useRef<HTMLSpanElement>(null);
  // Natural unscaled widest line measured at scale === 1 for the current key.
  const naturalLineRef = useRef<{ key: string; width: number } | null>(null);

  const activeScale = scaleState.key === key ? scaleState.scale : 1;
  const activeHidden = scaleState.key === key ? scaleState.hidden : false;
  const iconImage = badge.image && !failedImages.has(badge.image) ? badge.image : null;
  const chipColor = badge.accentColor ?? "#ffffff";
  const length = (pixels: number, legacyVariable: string) =>
    overlayLength(pixels, scalingMode, legacyVariable);

  const measure = useCallback(() => {
    const el = badgeRef.current;
    if (!el) return;
    const computed = getComputedStyle(el);
    const chromeX =
      (Number.parseFloat(computed.paddingLeft) || 0) +
      (Number.parseFloat(computed.paddingRight) || 0) +
      (Number.parseFloat(computed.borderLeftWidth) || 0) +
      (Number.parseFloat(computed.borderRightWidth) || 0);
    const sourceWidth = sourceRef.current?.scrollWidth ?? 0;
    const scoreWidth = scoreRef.current?.scrollWidth ?? 0;
    const widestCurrent = Math.max(sourceWidth, scoreWidth);
    if (widestCurrent > 0) {
      // Recover unscaled width using the active scale so growing back wide
      // restores scale 1 without needing a probe render.
      const unscaledWidest = activeScale > 0 ? widestCurrent / activeScale : widestCurrent;
      naturalLineRef.current = { key, width: unscaledWidest };
    }
    const baseWidest =
      naturalLineRef.current?.key === key ? naturalLineRef.current.width : widestCurrent;
    const next = stackedRatingScale(availableWidth, chromeX, baseWidest);
    setScaleState((prev) => {
      if (next === null) {
        return prev.key === key && prev.hidden ? prev : { key, scale: prev.scale, hidden: true };
      }
      if (prev.key === key && !prev.hidden && Math.abs(prev.scale - next) < 0.01) {
        return prev;
      }
      return { key, scale: next, hidden: false };
    });
  }, [activeScale, availableWidth, key]);

  useLayoutEffect(() => {
    let cancelled = false;
    queueMicrotask(() => {
      if (!cancelled) measure();
    });
    return () => {
      cancelled = true;
    };
  }, [measure]);

  if (activeHidden) return null;

  const geometry = buildBadgeGeometry(badge, preset, scalingMode, {
    compact: true,
    contentScale: activeScale,
  });
  const baseIconSize = length(preset.iconSize, POSTER_VARS.iconSize);
  const iconSize =
    activeScale === 1 ? baseIconSize : `calc(${baseIconSize} * ${Number(activeScale.toFixed(4))})`;

  return (
    <span
      ref={badgeRef}
      data-overlay-badge=""
      data-overlay-id={badge.def.id}
      data-overlay-value={badge.valueKey ?? undefined}
      data-overlay-stacked-rating=""
      className={`inline-flex max-w-full min-w-0 flex-col items-center ${preset.badgeClass}`}
      style={{ ...preset.badgeStyle(badge.accentColor), ...geometry }}
    >
      {iconImage ? (
        <span ref={sourceRef} className="inline-flex max-w-full shrink-0 items-center">
          <UploadedImage
            imageRef={iconImage}
            alt=""
            height={iconSize}
            onError={() => failed(iconImage)}
            onLoad={measure}
          />
        </span>
      ) : badge.sourceMark ? (
        preset.sourceChips ? (
          <span
            ref={sourceRef}
            className="max-w-full shrink-0 rounded-[0.2em] px-[0.35em] py-[0.15em] leading-none whitespace-nowrap"
            style={{
              background: chipColor,
              color: readableTextOn(chipColor),
              textShadow: "none",
            }}
          >
            {badge.sourceMark}
          </span>
        ) : (
          <span ref={sourceRef} className="max-w-full shrink-0 whitespace-nowrap">
            {badge.sourceMark}
          </span>
        )
      ) : null}
      {badge.score !== null && (
        <span ref={scoreRef} className="shrink-0 whitespace-nowrap">
          {badge.score}
        </span>
      )}
    </span>
  );
}

interface BadgeBaseline {
  key: string;
  borderX: number;
  normalPadX: number;
  compactPadX: number;
  mediaWidth: number;
  textWidth: number;
  normalGapX: number;
  compactGapX: number;
  layerWidth: number;
  rootFontPx: number;
}

interface TopBadgeFitState {
  key: string;
  decision: TopBadgeFitDecision;
  condensedTextNaturalPx: number | null;
  condensedMediaNaturalPx: number | null;
  condensedRoomPx: number | null;
}

// Fits one top-left badge beside the watch-status corner, stepping through
// normal -> compact -> condensed (0.8x) -> split format lines / stacked rating
// -> condensed ellipsis, and hiding if no inner room remains.
function TopFittedBadge({
  badge,
  preset,
  scalingMode,
  availableWidth,
  layerWidth,
  labelOverride,
  showIcon = true,
  allowFormatSplit = true,
}: {
  badge: ResolvedBadge;
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  availableWidth: number | null;
  layerWidth: number;
  labelOverride?: string;
  showIcon?: boolean;
  allowFormatSplit?: boolean;
}) {
  const badgeRef = useRef<HTMLSpanElement>(null);
  const mediaRef = useRef<HTMLSpanElement>(null);
  const textRef = useRef<HTMLSpanElement>(null);
  const baselineRef = useRef<BadgeBaseline | null>(null);
  const [fitState, setFitState] = useState<TopBadgeFitState | null>(null);
  const [measureVersion, setMeasureVersion] = useState(0);

  const labelText = labelOverride ?? badge.label;
  const hasWordmark = showIcon && badge.iconId !== null && badge.iconId in WORDMARK_TEXT;
  const canSplitFormat = allowFormatSplit && !labelOverride && badge.formatLines.length > 1;
  const hasSourceChip = !badge.image && preset.sourceChips && badge.sourceMark !== null;
  const canStackRating =
    !labelOverride && badge.score !== null && (badge.sourceMark !== null || badge.image !== null);
  const badgeKey = [
    badge.def.id,
    labelText,
    badge.iconId ?? "",
    badge.image ?? "",
    badge.valueImage ?? "",
    badge.sourceMark ?? "",
    badge.score ?? "",
    showIcon ? "1" : "0",
    preset.id,
    preset.fontSize,
    preset.paddingInline,
    preset.iconGap,
    preset.fontWeight,
    preset.uppercase ? "u" : "n",
    scalingMode,
  ].join("|");

  const activeFit = fitState?.key === badgeKey ? fitState : null;
  const decision = activeFit?.decision ?? null;

  const computeAndApply = useCallback(() => {
    if (availableWidth === null || (!labelOverride && badge.valueImage)) return;

    const rootFontPx =
      typeof document !== "undefined"
        ? Number.parseFloat(getComputedStyle(document.documentElement).fontSize) || 16
        : 16;

    // Capture exact DOM measurements while rendered in unscaled single-line mode.
    const isUnscaledSingle =
      decision === null ||
      (decision.kind === "single" && decision.scaleX === 1 && !decision.truncate);
    const needsMeasure = baselineRef.current?.key !== badgeKey && isUnscaledSingle;
    if (needsMeasure) {
      const el = badgeRef.current;
      if (!el) return;
      const computed = getComputedStyle(el);
      const borderX =
        (Number.parseFloat(computed.borderLeftWidth) || 0) +
        (Number.parseFloat(computed.borderRightWidth) || 0);
      const effectiveLayerWidth = layerWidth > 0 ? layerWidth : POSTER_REFERENCE_WIDTH;
      const scale = scalingMode === "fixed" ? 1 : effectiveLayerWidth / POSTER_REFERENCE_WIDTH;
      const normalPadX = preset.paddingInline * 2 * scale;
      const compactPadX =
        Math.min(TOP_BADGE_COMPACT_PADDING_INLINE, preset.paddingInline) * 2 * scale;
      const mediaWidth = mediaRef.current?.getBoundingClientRect().width ?? 0;
      const textRectWidth = textRef.current?.getBoundingClientRect().width ?? 0;
      const textWidth = Math.max(textRef.current?.scrollWidth ?? 0, textRectWidth);
      const hasBoth = mediaWidth > 0 && textWidth > 0;
      const normalGapX = hasBoth ? preset.iconGap * scale : 0;
      const compactGapX = hasBoth
        ? Math.min(TOP_BADGE_COMPACT_ICON_GAP, preset.iconGap) * scale
        : 0;
      baselineRef.current = {
        key: badgeKey,
        borderX,
        normalPadX,
        compactPadX,
        mediaWidth,
        textWidth,
        normalGapX,
        compactGapX,
        layerWidth: effectiveLayerWidth,
        rootFontPx,
      };
    }

    const base = baselineRef.current;
    if (!base || base.key !== badgeKey) return;
    const cardScaleRatio =
      scalingMode === "fixed" || base.layerWidth <= 0 || layerWidth <= 0
        ? 1
        : layerWidth / base.layerWidth;
    const baseTextFactor = Math.min(Math.max(base.rootFontPx / 16, 1), 1.35);
    const currentTextFactor = Math.min(Math.max(rootFontPx / 16, 1), 1.35);
    const textScaleRatio = cardScaleRatio * (currentTextFactor / baseTextFactor);

    const scaledBorderX = base.borderX * cardScaleRatio;
    const scaledNormalPadX = base.normalPadX * cardScaleRatio;
    const scaledCompactPadX = base.compactPadX * cardScaleRatio;
    const scaledMediaWidth = base.mediaWidth * (hasSourceChip ? textScaleRatio : cardScaleRatio);
    const scaledTextWidth = base.textWidth * textScaleRatio;
    const scaledNormalGapX = base.normalGapX * cardScaleRatio;
    const scaledCompactGapX = base.compactGapX * cardScaleRatio;

    const next = selectTopBadgeFit({
      availableWidth,
      borderX: scaledBorderX,
      normalPadX: scaledNormalPadX,
      compactPadX: scaledCompactPadX,
      mediaWidth: scaledMediaWidth,
      textWidth: scaledTextWidth,
      normalGapX: scaledNormalGapX,
      compactGapX: scaledCompactGapX,
      hasWordmark,
      hasSourceChip,
      canSplitFormat,
      canStackRating,
    });
    const nextRoomPx =
      next.kind === "single" && next.truncate
        ? Math.max(
            0,
            availableWidth -
              scaledBorderX -
              scaledCompactPadX -
              scaledCompactGapX -
              (hasSourceChip ? 0 : scaledMediaWidth),
          )
        : null;

    setFitState((prev) => {
      if (
        prev &&
        prev.key === badgeKey &&
        prev.decision.kind === next.kind &&
        prev.condensedRoomPx === nextRoomPx &&
        prev.condensedTextNaturalPx === scaledTextWidth &&
        prev.condensedMediaNaturalPx === scaledMediaWidth &&
        (prev.decision.kind !== "single" ||
          (next.kind === "single" &&
            prev.decision.compact === next.compact &&
            prev.decision.fitWordmark === next.fitWordmark &&
            prev.decision.truncate === next.truncate &&
            Math.abs(prev.decision.scaleX - next.scaleX) < 0.01))
      ) {
        return prev;
      }
      return {
        key: badgeKey,
        decision: next,
        condensedTextNaturalPx: scaledTextWidth,
        condensedMediaNaturalPx: scaledMediaWidth,
        condensedRoomPx: nextRoomPx,
      };
    });
  }, [
    availableWidth,
    badge.valueImage,
    badgeKey,
    canSplitFormat,
    canStackRating,
    decision,
    hasSourceChip,
    hasWordmark,
    labelOverride,
    layerWidth,
    preset.iconGap,
    preset.paddingInline,
    scalingMode,
  ]);

  useLayoutEffect(() => {
    let cancelled = false;
    queueMicrotask(() => {
      if (!cancelled) computeAndApply();
    });
    return () => {
      cancelled = true;
    };
  }, [computeAndApply, measureVersion]);

  // Re-measure once web fonts finish loading if glyphs changed width.
  useLayoutEffect(() => {
    const fonts = typeof document !== "undefined" ? document.fonts : undefined;
    if (!fonts?.ready) return;
    let cancelled = false;
    void fonts.ready.then(() => {
      if (!cancelled) {
        baselineRef.current = null;
        setFitState(null);
        setMeasureVersion((v) => v + 1);
      }
    });
    return () => {
      cancelled = true;
    };
  }, [badgeKey]);

  const handleMediaLoad = useCallback(() => {
    baselineRef.current = null;
    setFitState(null);
    setMeasureVersion((v) => v + 1);
  }, []);

  if (availableWidth === null || (!labelOverride && badge.valueImage)) {
    return (
      <Badge
        badge={badge}
        preset={preset}
        scalingMode={scalingMode}
        labelOverride={labelOverride}
        showIcon={showIcon}
        onMediaLoad={handleMediaLoad}
      />
    );
  }

  if (decision?.kind === "hidden") {
    return null;
  }

  if (decision?.kind === "split") {
    return (
      <div
        className="flex max-w-full min-w-0 flex-col items-start"
        style={{ gap: overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap) }}
      >
        {badge.formatLines.map((line, index) => (
          <TopFittedBadge
            key={`${badge.def.id}:${index}`}
            badge={badge}
            preset={preset}
            scalingMode={scalingMode}
            availableWidth={availableWidth}
            layerWidth={layerWidth}
            labelOverride={line}
            showIcon={index === 0}
            allowFormatSplit={false}
          />
        ))}
      </div>
    );
  }

  if (decision?.kind === "stackRating") {
    return (
      <StackedRatingBadge
        badge={badge}
        preset={preset}
        scalingMode={scalingMode}
        availableWidth={availableWidth}
      />
    );
  }

  const single = decision?.kind === "single" ? decision : null;

  return (
    <Badge
      badge={badge}
      preset={preset}
      scalingMode={scalingMode}
      labelOverride={labelOverride}
      showIcon={showIcon}
      compact={single?.compact ?? false}
      scaleX={single?.scaleX ?? 1}
      fitWordmark={single?.fitWordmark ?? false}
      truncateCondensed={single?.truncate ?? false}
      condensedRoomPx={activeFit?.condensedRoomPx ?? null}
      condensedTextNaturalPx={activeFit?.condensedTextNaturalPx ?? null}
      condensedMediaNaturalPx={activeFit?.condensedMediaNaturalPx ?? null}
      badgeRef={badgeRef}
      mediaRef={mediaRef}
      textRef={textRef}
      onMediaLoad={handleMediaLoad}
    />
  );
}

function BadgeStack({
  badges,
  align,
  preset,
  scalingMode,
  rail,
}: {
  badges: ResolvedBadge[];
  align: "start" | "end";
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  rail?: Rail;
}) {
  return (
    <div
      className={`flex min-w-0 flex-col ${align === "start" ? "items-start" : "items-end"} ${preset.gapClass}`}
      style={{ gap: overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap) }}
    >
      {badges.map((badge) => (
        <Badge
          key={badge.def.id}
          badge={badge}
          preset={preset}
          scalingMode={scalingMode}
          rail={rail}
        />
      ))}
    </div>
  );
}

function TopCornerRow({
  badges,
  preset,
  scalingMode,
  status,
  variant,
  statusScalingMode,
  edgeInset,
  edgeGap,
  layerWidth,
}: {
  badges: ResolvedBadge[];
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  status: ResolvedWatchStatus | null;
  variant: CardOverlayVariant;
  statusScalingMode: ScalingMode;
  edgeInset: string;
  edgeGap: string;
  layerWidth: number;
}) {
  const slotRef = useRef<HTMLDivElement>(null);
  const [slotWidth, setSlotWidth] = useState<number | null>(null);
  const wsCss = watchStatusCss(variant, statusScalingMode);

  useLayoutEffect(() => {
    if (!status) return;
    const slot = slotRef.current;
    if (!slot) return;
    let cancelled = false;
    const update = () => {
      if (cancelled) return;
      const padLeft = Number.parseFloat(getComputedStyle(slot).paddingLeft) || 0;
      const width = Math.max(0, slot.getBoundingClientRect().width - padLeft);
      setSlotWidth((prev) => (prev !== null && Math.abs(prev - width) < 0.5 ? prev : width));
    };
    queueMicrotask(update);
    if (typeof ResizeObserver === "undefined") {
      return () => {
        cancelled = true;
      };
    }
    const observer = new ResizeObserver(update);
    observer.observe(slot);
    return () => {
      cancelled = true;
      observer.disconnect();
    };
  }, [status, variant, scalingMode]);

  return (
    <div
      data-overlay-edge="top"
      className="pointer-events-none absolute inset-x-0 top-0 z-10 flex items-start"
      style={{
        columnGap: status ? `${WATCH_STATUS_GAP}px` : edgeGap,
        paddingRight: status ? 0 : edgeInset,
      }}
    >
      <div
        ref={slotRef}
        className="flex min-w-0 flex-1 flex-col items-start"
        style={{
          paddingTop: edgeInset,
          paddingLeft: edgeInset,
          gap: overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap),
        }}
      >
        {badges.map((badge) =>
          status ? (
            <TopFittedBadge
              key={badge.def.id}
              badge={badge}
              preset={preset}
              scalingMode={scalingMode}
              availableWidth={slotWidth}
              layerWidth={layerWidth}
            />
          ) : (
            <Badge key={badge.def.id} badge={badge} preset={preset} scalingMode={scalingMode} />
          ),
        )}
      </div>
      {status ? (
        <div className="shrink-0" style={{ paddingTop: wsCss.inset, paddingRight: wsCss.inset }}>
          <WatchStatusBadge status={status} variant={variant} scalingMode={statusScalingMode} />
        </div>
      ) : null}
    </div>
  );
}

// The two bottom corners, drawn one row per level from the bottom up, so each
// badge shares its width only with the badge beside it. Side-by-side columns
// would each be as wide as their widest badge, and a long badge in one corner
// would cut the other corner's badges short even where the pair at each
// height fits. A pair too wide for the card wraps, the right badge onto a line
// of its own, so only a badge wider than the card on its own is cut short.
function BottomRows({
  left,
  right,
  preset,
  scalingMode,
  gap,
}: {
  left: ResolvedBadge[];
  right: ResolvedBadge[];
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  gap: string;
}) {
  const levels = Math.max(left.length, right.length);
  // Index 0 is the top row, so the shorter corner lines up with the bottom.
  const at = (badges: ResolvedBadge[], level: number) => badges[badges.length - levels + level];
  const stackGap = overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap);
  return (
    <div className={`flex flex-col ${preset.gapClass}`} style={{ gap: stackGap }}>
      {Array.from({ length: levels }, (_, level) => {
        const start = at(left, level);
        const end = at(right, level);
        return (
          <div
            key={level}
            className="flex min-w-0 flex-wrap items-end"
            style={{ columnGap: gap, rowGap: stackGap }}
          >
            {start ? <Badge badge={start} preset={preset} scalingMode={scalingMode} /> : null}
            {end ? (
              <span className="ml-auto flex min-w-0 justify-end">
                <Badge badge={end} preset={preset} scalingMode={scalingMode} />
              </span>
            ) : null}
          </div>
        );
      })}
    </div>
  );
}

// The band layout draws an edge's badges as one row of marks with thin
// dividers between them. The row shows the marks that fit whole, in the
// viewer's order, and drops the rest, as a corner drops badges past its cap:
// a cut mark ("AT…") says nothing. Only a first mark too wide on its own
// truncates.
function BandMarks({
  badges,
  preset,
  scalingMode,
}: {
  badges: ResolvedBadge[];
  preset: OverlayPreset;
  scalingMode: ScalingMode;
}) {
  const rowRef = useRef<HTMLDivElement>(null);
  const gap = overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap);
  const marksKey = badges.map((badge) => `${badge.def.id}:${badge.label}`).join("|");

  useLayoutEffect(() => {
    const row = rowRef.current;
    const units = Array.from(row?.children ?? []) as HTMLElement[];
    const [first] = units;
    if (!row || !first || units.length < 2) return;
    const fit = () => {
      // Measure every mark at its full width.
      for (const unit of units) unit.style.display = "";
      first.style.flexShrink = "0";
      // Half a pixel absorbs subpixel rounding of the measured edges.
      const limit = row.getBoundingClientRect().right + 0.5;
      const firstDropped = units.findIndex(
        (unit, index) => index > 0 && unit.getBoundingClientRect().right > limit,
      );
      if (firstDropped === -1) return;
      for (const unit of units.slice(firstDropped)) unit.style.display = "none";
      // The first mark may shrink, and truncate, once it is alone.
      if (firstDropped === 1) first.style.flexShrink = "";
    };
    fit();
    if (typeof ResizeObserver === "undefined") return;
    // The marks resize too, when the badge font or an uploaded image loads.
    const observer = new ResizeObserver(fit);
    observer.observe(row);
    for (const unit of units) observer.observe(unit);
    return () => observer.disconnect();
  }, [marksKey, preset, scalingMode]);

  return (
    <div ref={rowRef} className="flex min-w-0 items-center" style={{ gap }}>
      {badges.map((badge, index) => (
        <span
          key={badge.def.id}
          className={cn("flex items-center", index === 0 ? "min-w-0" : "shrink-0")}
          style={{ gap }}
        >
          {index > 0 && (
            <span
              aria-hidden="true"
              className="h-[0.9em] w-px shrink-0 bg-white/40"
              style={{
                fontSize: overlayLength(preset.fontSize, scalingMode, POSTER_VARS.fontSize),
              }}
            />
          )}
          <Badge badge={badge} preset={preset} scalingMode={scalingMode} />
        </span>
      ))}
    </div>
  );
}

// Only unstarted series/seasons subscribe to ui.card_unstarted_episode_counts,
// so movies, episodes, and started shows pay no settings hook overhead.
function CardOverlaysWithUnstartedCount({
  unstartedCount,
  ...props
}: Omit<CardOverlaysProps, "userState"> & { unstartedCount: number }) {
  const show = useUnstartedEpisodeCounts();
  return (
    <CardOverlaysLayer
      {...props}
      status={show ? { kind: "remaining", count: unstartedCount } : null}
    />
  );
}

// Each card edge renders as ONE flex row holding the corner stacks on that
// edge. Sharing a row lets flexbox divide the card width between opposing
// corners (min-w-0 + truncate), so wide badges shrink instead of overlapping.
// The top row shares the top edge between top-left badges and the watch-status
// indicator (WatchStatusBadge) in the top-right corner, using the status
// mark's actual width rather than a fixed reservation.
// Badges placed on an edge rail stack vertically, centred on that side.
//
// Stacking contract with the card quick actions (watched/favorite bottom-left,
// more-menu bottom-right; web/src/components/MediaItemMenu.tsx): this whole
// layer paints at z-10 inside the artwork box, the action wrappers paint at
// z-20 as siblings of the artwork link in the same stacking context, so the
// actions always cover overlay badges. That is by design — badges sit flush in
// the corners and the actions (hover-revealed on fine pointers, persistent on
// coarse ones) render on top of them. The layer is pointer-events-none end to
// end, so a badge can never swallow a click aimed at an action underneath it.
export default function CardOverlays({
  data,
  prefs,
  userState,
  variant = "poster",
  hasProgressBar = false,
}: CardOverlaysProps) {
  const staticStatus = resolveStaticWatchStatus(userState, variant);
  if (staticStatus === null) {
    const unstarted = unstartedEpisodeCount(userState, variant);
    if (unstarted !== null) {
      return (
        <CardOverlaysWithUnstartedCount
          data={data}
          prefs={prefs}
          variant={variant}
          hasProgressBar={hasProgressBar}
          unstartedCount={unstarted}
        />
      );
    }
  }
  return (
    <CardOverlaysLayer
      data={data}
      prefs={prefs}
      variant={variant}
      hasProgressBar={hasProgressBar}
      status={staticStatus}
    />
  );
}

function CardOverlaysLayer({
  data,
  prefs,
  variant = "poster",
  hasProgressBar = false,
  status,
}: Omit<CardOverlaysProps, "userState"> & { status: ResolvedWatchStatus | null }) {
  // The language badge resolves names from lazily loaded data and stays empty
  // until it arrives; this re-renders the card when it does. Cards without the
  // badge skip the re-render.
  useLanguageNamesLoaded(Boolean(data && prefs?.items.original_language?.enabled === true));
  const preset = useMemo(
    () => (prefs ? applyOverlayStyle(getPreset(prefs.preset), prefs.style) : null),
    [prefs],
  );
  const resolve = (pos: OverlayPosition, limit: number): ResolvedBadge[] => {
    if (!data || !prefs || !preset) return [];
    return orderedOverlaysForPosition(prefs, pos)
      .map((def) => resolveBadge(def, data, preset, prefs.items[def.id]))
      .filter((badge): badge is ResolvedBadge => badge !== null)
      .slice(0, limit);
  };

  const topLeft = resolve("top-left", MAX_BADGES_PER_CORNER);
  const bottomLeft = resolve("bottom-left", MAX_BADGES_PER_CORNER);
  const bottomRight = resolve("bottom-right", MAX_BADGES_PER_CORNER);
  const leftRail = resolve("left-edge", MAX_BADGES_PER_RAIL);
  const rightRail = resolve("right-edge", MAX_BADGES_PER_RAIL);
  const hasAnyBadges =
    topLeft.length > 0 ||
    bottomLeft.length > 0 ||
    bottomRight.length > 0 ||
    leftRail.length > 0 ||
    rightRail.length > 0;

  const wide = variant === "wide";
  const hasContainerUnits = supportsContainerQueryUnits();
  const scalingMode: ScalingMode = wide ? "fixed" : hasContainerUnits ? "container" : "legacy";
  const statusScalingMode: ScalingMode = hasContainerUnits ? "container" : "legacy";
  const layerRef = useRef<HTMLDivElement>(null);
  const [layerWidth, setLayerWidth] = useState(POSTER_REFERENCE_WIDTH);

  useLayoutEffect(() => {
    const layer = layerRef.current;
    if (!layer || (!hasAnyBadges && !status)) return;
    const roundedPoster =
      preset !== null && scalingMode !== "fixed" && preset.borderRadius !== "full";
    const needsLegacyBadges = preset !== null && scalingMode === "legacy";
    const needsLegacyStatus = status !== null && statusScalingMode === "legacy";
    const needsTopMeasure = topLeft.length > 0 && status !== null && preset?.layout !== "band";

    if (!needsLegacyBadges && !roundedPoster && !needsLegacyStatus && !needsTopMeasure) {
      return;
    }

    let baseBorderRadius = preset && preset.borderRadius !== "full" ? preset.borderRadius : 0;
    if (roundedPoster && preset) {
      layer.style.removeProperty(POSTER_VARS.borderRadius);
      const badge = layer.querySelector<HTMLElement>("span[data-overlay-badge][class*='rounded']");
      if (badge) {
        // A rail tab squares one side, so the larger top corner is the radius.
        const computed = getComputedStyle(badge);
        const measured = [computed.borderTopLeftRadius, computed.borderTopRightRadius]
          .map((value) => Number.parseFloat(value ?? ""))
          .filter(Number.isFinite);
        if (measured.length > 0) baseBorderRadius = Math.max(...measured);
      }
    }

    let cancelled = false;
    const update = (width: number, height: number) => {
      if (cancelled) return;
      if (needsTopMeasure && width > 0) {
        setLayerWidth((prev) => (Math.abs(prev - width) < 0.5 ? prev : width));
      }
      if (needsLegacyBadges && preset) {
        applyLegacyPosterScale(layer, width, preset, baseBorderRadius);
      } else if (roundedPoster) {
        setLegacyLength(
          layer,
          POSTER_VARS.borderRadius,
          baseBorderRadius,
          width / POSTER_REFERENCE_WIDTH,
        );
      }
      if (needsLegacyStatus) {
        applyLegacyWatchStatusScale(layer, width, height, variant);
      }
    };
    const rect = layer.getBoundingClientRect();
    queueMicrotask(() => update(rect.width, rect.height));
    if (typeof ResizeObserver === "undefined") {
      return () => {
        cancelled = true;
      };
    }
    const observer = new ResizeObserver((entries) => {
      const entry = entries[0];
      if (entry) update(entry.contentRect.width, entry.contentRect.height);
    });
    observer.observe(layer);
    return () => {
      cancelled = true;
      observer.disconnect();
    };
  }, [hasAnyBadges, preset, scalingMode, status, statusScalingMode, topLeft.length, variant]);

  if (!hasAnyBadges && !status) {
    return null;
  }

  const band = preset?.layout === "band";
  const edgeInset = overlayLength(EDGE_INSET, scalingMode, POSTER_VARS.edgeInset);
  const edgeGap = overlayLength(EDGE_GAP, scalingMode, POSTER_VARS.edgeGap);
  const wsCss = watchStatusCss(variant, statusScalingMode);
  // A filled badge on a rail sits flush against the edge as a tab; a
  // transparent one (minimal, band) keeps the corner inset.
  const flushRails = !band && preset?.id !== "minimal";
  const railInset = flushRails ? 0 : edgeInset;

  const bandScrim = (edge: "top" | "bottom"): CSSProperties => ({
    background: `linear-gradient(to ${edge === "top" ? "bottom" : "top"}, rgb(0 0 0 / 0.85), rgb(0 0 0 / 0.6) 55%, transparent)`,
  });

  return (
    // Positions are on the artwork, which doesn't mirror: the layer lays out left to
    // right in every language (its rows are flex rows, and the overflow check
    // measures right edges). container-type: size lets watch status scale with
    // width, height, or the shorter side (cqi, cqh, cqmin).
    <div
      ref={layerRef}
      dir="ltr"
      data-card-overlays={variant}
      className="@container/card-overlays pointer-events-none absolute inset-0 z-10"
      style={{ containerType: "size" }}
    >
      {topLeft.length === 0 && status ? (
        <div
          data-overlay-edge="top"
          className="pointer-events-none absolute inset-x-0 top-0 z-10 flex items-start justify-end"
        >
          <div className="shrink-0" style={{ paddingTop: wsCss.inset, paddingRight: wsCss.inset }}>
            <WatchStatusBadge status={status} variant={variant} scalingMode={statusScalingMode} />
          </div>
        </div>
      ) : null}
      {topLeft.length > 0 &&
        preset &&
        (band ? (
          <div
            data-overlay-edge="top"
            className="pointer-events-none absolute inset-x-0 top-0 z-10 flex items-start"
            style={{
              ...bandScrim("top"),
              paddingLeft: edgeInset,
              paddingRight: status ? 0 : edgeInset,
              paddingBottom: `calc(${edgeInset} * 3)`,
              columnGap: edgeGap,
            }}
          >
            <div className="min-w-0 flex-1" style={{ paddingTop: edgeInset }}>
              <BandMarks badges={topLeft} preset={preset} scalingMode={scalingMode} />
            </div>
            {status ? (
              <div
                className="shrink-0"
                style={{ paddingTop: wsCss.inset, paddingRight: wsCss.inset }}
              >
                <WatchStatusBadge
                  status={status}
                  variant={variant}
                  scalingMode={statusScalingMode}
                />
              </div>
            ) : null}
          </div>
        ) : (
          <TopCornerRow
            badges={topLeft}
            preset={preset}
            scalingMode={scalingMode}
            status={status}
            variant={variant}
            statusScalingMode={statusScalingMode}
            edgeInset={edgeInset}
            edgeGap={edgeGap}
            layerWidth={layerWidth}
          />
        ))}
      {leftRail.length > 0 && preset && (
        <div
          data-overlay-edge="left"
          className="pointer-events-none absolute top-1/2 z-10 flex max-w-[60%] -translate-y-1/2"
          style={{ left: railInset }}
        >
          <BadgeStack
            badges={leftRail}
            align="start"
            preset={preset}
            scalingMode={scalingMode}
            rail={flushRails ? "left" : undefined}
          />
        </div>
      )}
      {rightRail.length > 0 && preset && (
        <div
          data-overlay-edge="right"
          className="pointer-events-none absolute top-1/2 z-10 flex max-w-[60%] -translate-y-1/2 justify-end"
          style={{ right: railInset }}
        >
          <BadgeStack
            badges={rightRail}
            align="end"
            preset={preset}
            scalingMode={scalingMode}
            rail={flushRails ? "right" : undefined}
          />
        </div>
      )}
      {(bottomLeft.length > 0 || bottomRight.length > 0) &&
        preset &&
        (band ? (
          /* One centred strip for the whole bottom edge, left corner first. */
          <div
            data-overlay-edge="bottom"
            className="pointer-events-none absolute inset-x-0 bottom-0 z-10 flex justify-center"
            style={{
              ...bandScrim("bottom"),
              paddingTop: `calc(${edgeInset} * 3)`,
              paddingInline: edgeInset,
              // The progress bar's top edge sits at a fixed 0.5rem + 3px
              // (WatchProgressBar) while edgeInset shrinks with the card, so
              // small cards need the fixed floor to keep the marks clear of it.
              paddingBottom: hasProgressBar
                ? `max(calc(${edgeInset} * 2), calc(0.5rem + 6px))`
                : edgeInset,
            }}
          >
            <BandMarks
              badges={[...bottomLeft, ...bottomRight]}
              preset={preset}
              scalingMode={scalingMode}
            />
          </div>
        ) : (
          /* Bottom badges anchor flush in the corners with the same inset as
             the top row; card actions cover them by design (see above). The
             single exception is a watch-progress bar, which lives in this same
             edge strip and would be cut in half by a flush badge, so hosts
             that draw one lift the row by one edge step. */
          <div
            data-overlay-edge="bottom"
            className={cn(
              "pointer-events-none absolute inset-x-2 bottom-2 z-10",
              hasProgressBar && "mb-2",
            )}
            style={{ right: edgeInset, bottom: edgeInset, left: edgeInset }}
          >
            <BottomRows
              left={bottomLeft}
              right={bottomRight}
              preset={preset}
              scalingMode={scalingMode}
              gap={edgeGap}
            />
          </div>
        ))}
    </div>
  );
}
