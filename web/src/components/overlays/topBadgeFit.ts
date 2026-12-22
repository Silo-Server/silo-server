// Width-fitting decisions for top-left badges sharing the top edge with a
// watch-status indicator (check or episode count). Mirrors Apple's
// OverlayBadgeView (CardOverlays.swift) and Android's OverlayBadge.kt:
//
// 1. Normal preset padding and icon gap
// 2. Compact padding (<= 3 at reference width) and icon gap (<= 2)
// 3. Horizontally condensed glyphs down to 0.8x
// 4. Split combined format badges onto separate stacked pills, or stack a
//    rating's source above its complete score (scaling proportionally down to
//    0.5x rather than truncating the score)
// 5. Fallback: condensed with tail ellipsis, or hidden if no inner room remains

export const TOP_BADGE_COMPACT_PADDING_INLINE = 3;
export const TOP_BADGE_COMPACT_ICON_GAP = 2;
export const TOP_BADGE_MIN_CONDENSE_SCALE = 0.8;
export const TOP_BADGE_MIN_RATING_SCALE = 0.5;

const FIT_EPSILON = 0.5;

export interface TopBadgeFitInput {
  availableWidth: number;
  borderX: number;
  normalPadX: number;
  compactPadX: number;
  mediaWidth: number;
  textWidth: number;
  normalGapX: number;
  compactGapX: number;
  hasWordmark: boolean;
  hasSourceChip: boolean;
  canSplitFormat: boolean;
  canStackRating: boolean;
}

export type TopBadgeFitDecision =
  | {
      kind: "single";
      compact: boolean;
      scaleX: number;
      fitWordmark: boolean;
      truncate: boolean;
    }
  | { kind: "split" }
  | { kind: "stackRating" }
  | { kind: "hidden" };

export function selectTopBadgeFit(input: TopBadgeFitInput): TopBadgeFitDecision {
  const {
    availableWidth,
    borderX,
    normalPadX,
    compactPadX,
    mediaWidth,
    textWidth,
    normalGapX,
    compactGapX,
    hasWordmark,
    hasSourceChip,
    canSplitFormat,
    canStackRating,
  } = input;

  if (availableWidth <= 0) {
    return { kind: "hidden" };
  }

  const limit = availableWidth + FIT_EPSILON;
  const normalWidth = borderX + normalPadX + mediaWidth + normalGapX + textWidth;
  if (normalWidth <= limit) {
    return {
      kind: "single",
      compact: false,
      scaleX: 1,
      fitWordmark: false,
      truncate: false,
    };
  }

  const compactWidth = borderX + compactPadX + mediaWidth + compactGapX + textWidth;
  if (compactWidth <= limit) {
    return {
      kind: "single",
      compact: true,
      scaleX: 1,
      fitWordmark: false,
      truncate: false,
    };
  }

  const compactInnerRoom = availableWidth - borderX - compactPadX;
  if (hasWordmark && textWidth === 0) {
    if (compactInnerRoom <= 0) {
      return { kind: "hidden" };
    }
    return {
      kind: "single",
      compact: true,
      scaleX: 1,
      fitWordmark: true,
      truncate: false,
    };
  }

  // Only glyphs condense; icons and uploaded images keep their aspect ratio.
  // In the plate preset, both the source chip text and the score condense.
  // Keep 1px of breathing room so subpixel rounding never clips the last glyph.
  const fixedCompactWidth = borderX + compactPadX + compactGapX + (hasSourceChip ? 0 : mediaWidth);
  const scalableWidth = textWidth + (hasSourceChip ? mediaWidth : 0);
  const condenseBudget = availableWidth - 1;
  if (
    scalableWidth > 0 &&
    condenseBudget > fixedCompactWidth &&
    fixedCompactWidth + scalableWidth * TOP_BADGE_MIN_CONDENSE_SCALE <= condenseBudget
  ) {
    const needed = (condenseBudget - fixedCompactWidth) / scalableWidth;
    const scaleX = Math.max(TOP_BADGE_MIN_CONDENSE_SCALE, Math.min(1, needed));
    return {
      kind: "single",
      compact: true,
      scaleX,
      fitWordmark: false,
      truncate: false,
    };
  }

  if (canSplitFormat) {
    return { kind: "split" };
  }

  if (canStackRating) {
    if (compactInnerRoom <= 0) {
      return { kind: "hidden" };
    }
    return { kind: "stackRating" };
  }

  const fallbackTextRoom = compactInnerRoom - compactGapX - (hasSourceChip ? 0 : mediaWidth);
  if (compactInnerRoom <= 0 || textWidth <= 0 || fallbackTextRoom <= 0) {
    return { kind: "hidden" };
  }

  return {
    kind: "single",
    compact: true,
    scaleX: TOP_BADGE_MIN_CONDENSE_SCALE,
    fitWordmark: hasWordmark,
    truncate: true,
  };
}

/**
 * Proportional font/content scale for a stacked rating badge (source over score),
 * keeping both complete down to TOP_BADGE_MIN_RATING_SCALE (0.5x).
 * Returns null when no inner horizontal space remains or even 0.5x overflows.
 */
export function stackedRatingScale(
  availableWidth: number,
  compactChromeX: number,
  widestLineWidth: number,
): number | null {
  const inner = availableWidth - compactChromeX;
  if (inner <= 0) return null;
  if (widestLineWidth <= inner + FIT_EPSILON) return 1;
  const scale = inner / widestLineWidth;
  return scale < TOP_BADGE_MIN_RATING_SCALE ? null : scale;
}
