import { useCallback, useLayoutEffect, useMemo, useRef, useState } from "react";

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
  layerWidth,
  onMediaError,
}: {
  badge: ResolvedBadge;
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  availableWidth: number;
  layerWidth: number;
  onMediaError?: (ref: string) => void;
}) {
  const [failedImages, setFailedImages] = useState<ReadonlySet<string>>(() => new Set());
  const iconImage = badge.image && !failedImages.has(badge.image) ? badge.image : null;
  const key = [
    badge.def.id,
    badge.sourceMark ?? "",
    badge.score ?? "",
    iconImage ?? "",
    preset.id,
    preset.fontSize,
    preset.paddingInline,
    preset.fontWeight,
    preset.uppercase ? "u" : "n",
    preset.borderWidth ?? "",
    preset.borderLeftWidth ?? "",
    preset.sourceChips ? "c" : "t",
    scalingMode,
  ].join("|");
  const [scaleState, setScaleState] = useState<{
    key: string;
    scale: number;
    hidden: boolean;
  }>({ key, scale: 1, hidden: false });
  const [measureVersion, setMeasureVersion] = useState(0);
  const badgeRef = useRef<HTMLSpanElement>(null);
  const sourceRef = useRef<HTMLSpanElement>(null);
  const scoreRef = useRef<HTMLSpanElement>(null);
  // Natural unscaled widest line captured once at scale === 1 per key so
  // integer scrollWidth rounding can never oscillate scale across renders.
  const naturalLineRef = useRef<{
    key: string;
    chromeX: number;
    sourceWidth: number;
    scoreWidth: number;
    layerWidth: number;
    rootFontPx: number;
  } | null>(null);

  const activeScale = scaleState.key === key ? scaleState.scale : 1;
  const activeHidden = scaleState.key === key ? scaleState.hidden : false;
  const chipColor = badge.accentColor ?? "#ffffff";
  const length = (pixels: number, legacyVariable: string) =>
    overlayLength(pixels, scalingMode, legacyVariable);

  const resetNaturalLine = useCallback(() => {
    naturalLineRef.current = null;
    setScaleState({ key, scale: 1, hidden: false });
    setMeasureVersion((v) => v + 1);
  }, [key]);

  const failed = useCallback(
    (ref: string) => {
      setFailedImages((current) => new Set(current).add(ref));
      naturalLineRef.current = null;
      setMeasureVersion((v) => v + 1);
      onMediaError?.(ref);
    },
    [onMediaError],
  );

  const measure = useCallback(() => {
    const rootFontPx =
      typeof document !== "undefined"
        ? Number.parseFloat(getComputedStyle(document.documentElement).fontSize) || 16
        : 16;
    const liveLayerWidth =
      badgeRef.current?.closest<HTMLElement>("[data-card-overlays]")?.getBoundingClientRect()
        .width ?? 0;
    const currentLayerWidth = liveLayerWidth > 0 ? liveLayerWidth : layerWidth;

    if (naturalLineRef.current?.key !== key) {
      const el = badgeRef.current;
      if (!el || activeScale !== 1) return;
      const computed = getComputedStyle(el);
      const chromeX =
        (Number.parseFloat(computed.paddingLeft) || 0) +
        (Number.parseFloat(computed.paddingRight) || 0) +
        (Number.parseFloat(computed.borderLeftWidth) || 0) +
        (Number.parseFloat(computed.borderRightWidth) || 0);
      const sourceWidth = Math.max(
        sourceRef.current?.scrollWidth ?? 0,
        sourceRef.current?.getBoundingClientRect().width ?? 0,
      );
      const scoreWidth = Math.max(
        scoreRef.current?.scrollWidth ?? 0,
        scoreRef.current?.getBoundingClientRect().width ?? 0,
      );
      if (sourceWidth <= 0 && scoreWidth <= 0) return;
      naturalLineRef.current = {
        key,
        chromeX,
        sourceWidth,
        scoreWidth,
        layerWidth: currentLayerWidth > 0 ? currentLayerWidth : POSTER_REFERENCE_WIDTH,
        rootFontPx,
      };
    }

    const base = naturalLineRef.current;
    const cardScaleRatio =
      scalingMode === "fixed" || base.layerWidth <= 0 || currentLayerWidth <= 0
        ? 1
        : currentLayerWidth / base.layerWidth;
    const baseTextFactor = Math.min(Math.max(base.rootFontPx / 16, 1), 1.35);
    const currentTextFactor = Math.min(Math.max(rootFontPx / 16, 1), 1.35);
    const textScaleRatio = cardScaleRatio * (currentTextFactor / baseTextFactor);
    const scaledChromeX = base.chromeX * cardScaleRatio;
    const scaledSource = base.sourceWidth * (iconImage ? cardScaleRatio : textScaleRatio);
    const scaledScore = base.scoreWidth * textScaleRatio;
    const widest = Math.max(scaledSource, scaledScore);

    const next = stackedRatingScale(availableWidth, scaledChromeX, widest);
    setScaleState((prev) => {
      if (next === null) {
        return prev.key === key && prev.hidden ? prev : { key, scale: prev.scale, hidden: true };
      }
      if (prev.key === key && !prev.hidden && Math.abs(prev.scale - next) < 0.01) {
        return prev;
      }
      return { key, scale: next, hidden: false };
    });
  }, [activeScale, availableWidth, iconImage, key, layerWidth, scalingMode]);

  useLayoutEffect(() => {
    let cancelled = false;
    queueMicrotask(() => {
      if (!cancelled) measure();
    });
    return () => {
      cancelled = true;
    };
  }, [measure, measureVersion]);

  useLayoutEffect(() => {
    const fonts = typeof document !== "undefined" ? document.fonts : undefined;
    if (!fonts?.ready || fonts.status === "loaded") return;
    let cancelled = false;
    void fonts.ready.then(() => {
      if (!cancelled) resetNaturalLine();
    });
    return () => {
      cancelled = true;
    };
  }, [resetNaturalLine]);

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
            onLoad={resetNaturalLine}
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
  const [failedImages, setFailedImages] = useState<ReadonlySet<string>>(() => new Set());
  const [measureVersion, setMeasureVersion] = useState(0);

  const effectiveBadge = useMemo<ResolvedBadge>(() => {
    const valueImage =
      badge.valueImage && !failedImages.has(badge.valueImage) ? badge.valueImage : null;
    const image = badge.image && !failedImages.has(badge.image) ? badge.image : null;
    if (valueImage === badge.valueImage && image === badge.image) {
      return badge;
    }
    return { ...badge, valueImage, image };
  }, [badge, failedImages]);

  const labelText = labelOverride ?? effectiveBadge.label;
  const hasWordmark =
    showIcon &&
    !effectiveBadge.image &&
    effectiveBadge.iconId !== null &&
    effectiveBadge.iconId in WORDMARK_TEXT;
  const canSplitFormat =
    allowFormatSplit && !labelOverride && effectiveBadge.formatLines.length > 1;
  const hasSourceChip =
    !effectiveBadge.image && preset.sourceChips && effectiveBadge.sourceMark !== null;
  const canStackRating =
    !labelOverride &&
    effectiveBadge.score !== null &&
    (effectiveBadge.sourceMark !== null || effectiveBadge.image !== null);
  const badgeKey = [
    effectiveBadge.def.id,
    labelText,
    effectiveBadge.iconId ?? "",
    effectiveBadge.image ?? "",
    effectiveBadge.valueImage ?? "",
    effectiveBadge.sourceMark ?? "",
    effectiveBadge.score ?? "",
    showIcon ? "1" : "0",
    preset.id,
    preset.fontSize,
    preset.paddingInline,
    preset.iconGap,
    preset.fontWeight,
    preset.uppercase ? "u" : "n",
    preset.borderWidth ?? "",
    preset.borderLeftWidth ?? "",
    scalingMode,
  ].join("|");

  const activeFit = fitState?.key === badgeKey ? fitState : null;
  const decision = activeFit?.decision ?? null;

  const computeAndApply = useCallback(() => {
    if (availableWidth === null || (!labelOverride && effectiveBadge.valueImage)) return;

    if (availableWidth <= 0) {
      setFitState((prev) =>
        prev && prev.key === badgeKey && prev.decision.kind === "hidden"
          ? prev
          : {
              key: badgeKey,
              decision: { kind: "hidden" },
              condensedTextNaturalPx: null,
              condensedMediaNaturalPx: null,
              condensedRoomPx: null,
            },
      );
      return;
    }

    const rootFontPx =
      typeof document !== "undefined"
        ? Number.parseFloat(getComputedStyle(document.documentElement).fontSize) || 16
        : 16;

    // Capture exact DOM measurements while rendered in unscaled single-line mode.
    const isUnscaledSingle =
      decision === null ||
      (decision.kind === "single" && decision.scaleX === 1 && !decision.truncate);
    const liveLayerWidth =
      badgeRef.current?.closest<HTMLElement>("[data-card-overlays]")?.getBoundingClientRect()
        .width ?? 0;
    const currentLayerWidth = liveLayerWidth > 0 ? liveLayerWidth : layerWidth;

    if (baselineRef.current?.key !== badgeKey) {
      if (!isUnscaledSingle) {
        setFitState(null);
        return;
      }
      const el = badgeRef.current;
      if (!el) return;
      const elRectWidth = el.getBoundingClientRect().width;
      const mediaWidth = mediaRef.current?.getBoundingClientRect().width ?? 0;
      const textRectWidth = textRef.current?.getBoundingClientRect().width ?? 0;
      const textWidth = Math.max(textRef.current?.scrollWidth ?? 0, textRectWidth);
      // Skip hidden/unlaid-out (0x0) containers so zero widths never poison future fits.
      if (elRectWidth <= 0 && mediaWidth <= 0 && textWidth <= 0) return;
      const computed = getComputedStyle(el);
      const borderX =
        (Number.parseFloat(computed.borderLeftWidth) || 0) +
        (Number.parseFloat(computed.borderRightWidth) || 0);
      const effectiveLayerWidth =
        currentLayerWidth > 0 ? currentLayerWidth : POSTER_REFERENCE_WIDTH;
      const scale = scalingMode === "fixed" ? 1 : effectiveLayerWidth / POSTER_REFERENCE_WIDTH;
      const normalPadX = preset.paddingInline * 2 * scale;
      const compactPadX =
        Math.min(TOP_BADGE_COMPACT_PADDING_INLINE, preset.paddingInline) * 2 * scale;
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
      scalingMode === "fixed" || base.layerWidth <= 0 || currentLayerWidth <= 0
        ? 1
        : currentLayerWidth / base.layerWidth;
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
    badgeKey,
    canSplitFormat,
    canStackRating,
    decision,
    effectiveBadge.valueImage,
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
    if (!fonts?.ready || fonts.status === "loaded") return;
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

  const handleMediaError = useCallback((ref: string) => {
    setFailedImages((current) => (current.has(ref) ? current : new Set(current).add(ref)));
    baselineRef.current = null;
    setFitState(null);
    setMeasureVersion((v) => v + 1);
  }, []);

  if (availableWidth === null || (!labelOverride && effectiveBadge.valueImage)) {
    return (
      <Badge
        badge={effectiveBadge}
        preset={preset}
        scalingMode={scalingMode}
        labelOverride={labelOverride}
        showIcon={showIcon}
        onMediaLoad={handleMediaLoad}
        onMediaError={handleMediaError}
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
        {effectiveBadge.formatLines.map((line, index) => (
          <TopFittedBadge
            key={`${effectiveBadge.def.id}:${index}`}
            badge={effectiveBadge}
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
        badge={effectiveBadge}
        preset={preset}
        scalingMode={scalingMode}
        availableWidth={availableWidth}
        layerWidth={layerWidth}
        onMediaError={handleMediaError}
      />
    );
  }

  const single = decision?.kind === "single" ? decision : null;

  return (
    <Badge
      badge={effectiveBadge}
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
      onMediaError={handleMediaError}
    />
  );
}
