import { useState, type Ref } from "react";

import { OverlayIcon, overlayImageUrl, readableTextOn } from "@/lib/overlays";
import type { OverlayPreset } from "@/lib/overlays";
import { cn } from "@/lib/utils";

import {
  POSTER_VARS,
  buildBadgeGeometry,
  labelRedundantWithIcon,
  valueImageHeight,
  type Rail,
  type ResolvedBadge,
} from "./overlayBadgeGeometry";
import { overlayLength, type ScalingMode } from "./overlayScale";

export interface BadgeProps {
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
  badgeRef?: Ref<HTMLSpanElement>;
  mediaRef?: Ref<HTMLSpanElement>;
  textRef?: Ref<HTMLSpanElement>;
  onMediaLoad?: () => void;
  onMediaError?: (ref: string) => void;
}

// An administrator's uploaded image. A deleted image (404) falls back to
// whatever the badge draws without it.
export function UploadedImage({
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

export function Badge({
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
  onMediaError,
}: BadgeProps) {
  const [failedImages, setFailedImages] = useState<ReadonlySet<string>>(() => new Set());
  const failed = (ref: string) => {
    setFailedImages((current) => new Set(current).add(ref));
    onMediaError?.(ref);
  };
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
