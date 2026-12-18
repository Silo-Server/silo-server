import { useCallback, useLayoutEffect, useRef, useState } from "react";

import { WORDMARK_TEXT, readableTextOn } from "@/lib/overlays";
import type { OverlayPreset } from "@/lib/overlays";

import { Badge, UploadedImage } from "./OverlayBadge";
import { POSTER_VARS, buildBadgeGeometry, type ResolvedBadge } from "./overlayBadgeGeometry";
import { POSTER_REFERENCE_WIDTH, overlayLength, type ScalingMode } from "./overlayScale";
import {
  TOP_BADGE_COMPACT_ICON_GAP,
  TOP_BADGE_COMPACT_PADDING_INLINE,
  selectTopBadgeFit,
  stackedRatingScale,
  type TopBadgeFitDecision,
} from "./topBadgeFit";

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
export function TopFittedBadge({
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
