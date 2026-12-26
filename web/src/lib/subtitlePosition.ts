import type { CSSProperties } from "react";
import type { MessageKey, useT } from "@/i18n";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";

/** Settings manifest revision from which positionX and positionY are accepted. */
const SUBTITLE_MOVE_REVISION = 40;

export const SUBTITLE_MAX_X = 20;
/** Room kept free at each side of a moved line, in percent of the player's width. */
const SIDE_MARGIN = 3;
/** A drag this close to the centre line lands on it. */
const CENTRE_SNAP = 2;

/** The part of the appearance that says where text goes. */
export type SubtitlePlace = Pick<SubtitleAppearance, "position" | "positionX" | "positionY">;

export type SubtitleMoveDirection = "up" | "down" | "left" | "right";

/**
 * Back to the normal place. The undefined members matter: merged over a stored
 * appearance, they remove its coordinates.
 */
export const DEFAULT_SUBTITLE_PLACE: SubtitlePlace = {
  position: "bottom",
  positionX: undefined,
  positionY: undefined,
};

/**
 * About how high each legacy place sits on the 0-100 scale, for a two-line
 * subtitle. Used where nothing is drawn to measure.
 */
const LEGACY_HEIGHT: Record<SubtitleAppearance["position"], number> = {
  bottom: 8,
  "lower-third": 14,
  top: 92,
};

const clamp = (value: number, min: number, max: number) => Math.min(max, Math.max(min, value));

export function subtitlePlaceOf(appearance: SubtitleAppearance): SubtitlePlace {
  const { position, positionX, positionY } = appearance;
  return { position, positionX, positionY };
}

export function isDefaultSubtitlePlace(place: SubtitlePlace): boolean {
  return place.position === "bottom" && !place.positionX && place.positionY === undefined;
}

/**
 * `place` moved to a side shift and, when given, a height. Its `position`
 * stays: older apps go on drawing the text where it was.
 */
export function moveSubtitlePlace(place: SubtitlePlace, x: number, y?: number): SubtitlePlace {
  return {
    position: place.position,
    positionX: clamp(Math.round(x), -SUBTITLE_MAX_X, SUBTITLE_MAX_X) || undefined,
    positionY: y === undefined ? place.positionY : clamp(Math.round(y), 0, 100),
  };
}

/** The height to show and step from: the chosen one, else the legacy place's. */
export function subtitleHeight(place: SubtitlePlace, measured?: number): number {
  return place.positionY ?? measured ?? LEGACY_HEIGHT[place.position];
}

/**
 * One step in a direction. A sideways step leaves an unset height unset.
 * `measured` is where a text without a chosen height is drawn right now.
 */
export function nudgeSubtitlePlace(
  place: SubtitlePlace,
  direction: SubtitleMoveDirection,
  measured?: number,
): SubtitlePlace {
  const x = place.positionX ?? 0;
  if (direction === "left" || direction === "right") {
    const next = clamp(x + (direction === "left" ? -1 : 1), -SUBTITLE_MAX_X, SUBTITLE_MAX_X);
    return { ...place, positionX: next || undefined };
  }
  return moveSubtitlePlace(
    place,
    x,
    subtitleHeight(place, measured) + (direction === "up" ? 1 : -1),
  );
}

export function canNudgeSubtitlePlace(
  place: SubtitlePlace,
  direction: SubtitleMoveDirection,
  measured?: number,
): boolean {
  const x = place.positionX ?? 0;
  if (direction === "left") return x > -SUBTITLE_MAX_X;
  if (direction === "right") return x < SUBTITLE_MAX_X;
  const y = subtitleHeight(place, measured);
  return direction === "up" ? y < 100 : y > 0;
}

/** The height of a text block from where its top edge is: the drawing rule backwards. */
export function subtitleHeightFromTop(top: number, stackHeight: number, safeHeight: number) {
  const travel = safeHeight - stackHeight;
  if (travel <= 0) return 0;
  return clamp(Math.round((1 - top / travel) * 100), 0, 100);
}

/** The side shift that puts the text's centre at `centre` px of `safeWidth`. */
export function subtitleShiftFromCentre(centre: number, safeWidth: number) {
  if (safeWidth <= 0) return 0;
  const x = Math.round((centre / safeWidth) * 100 - 50);
  return Math.abs(x) <= CENTRE_SNAP ? 0 : clamp(x, -SUBTITLE_MAX_X, SUBTITLE_MAX_X);
}

/** How wide lines may be, in percent of the player's width, before they wrap. */
export function subtitleLineWidth(x: number): number {
  return 2 * (50 - Math.abs(x) - SIDE_MARGIN);
}

const safeInset = (side: "top" | "right" | "bottom" | "left") =>
  `var(--subtitle-safe-${side}, 0px)`;

/** The area text is laid out in. Its children measure it in container units. */
export const SUBTITLE_PANE_STYLE: CSSProperties = {
  containerType: "size",
  paddingTop: safeInset("top"),
  paddingRight: safeInset("right"),
  paddingBottom: safeInset("bottom"),
  paddingLeft: safeInset("left"),
};

/**
 * The player's area: less the device's safe area, which it carries as padding
 * so its size can be read back. A preview has no part in the safe area.
 */
export const SUBTITLE_PLAYER_PANE_STYLE = {
  ...SUBTITLE_PANE_STYLE,
  "--subtitle-safe-top": "env(safe-area-inset-top, 0px)",
  "--subtitle-safe-right": "env(safe-area-inset-right, 0px)",
  "--subtitle-safe-bottom": "env(safe-area-inset-bottom, 0px)",
  "--subtitle-safe-left": "env(safe-area-inset-left, 0px)",
} as CSSProperties;

function shiftedLineStyle(x: number, maxWidth: number): CSSProperties {
  return {
    left: `calc(${safeInset("left")} + ${50 + x}cqw)`,
    right: "auto",
    width: "max-content",
    maxWidth: `${maxWidth}cqw`,
  };
}

/**
 * Style of the whole text block at a chosen height. The block moves over the
 * height left free by its own, so 0 and 100 both keep every line on screen.
 */
function movedStyle(x: number, y: number, insetPx: number): CSSProperties {
  const rest = 100 - y;
  const lift =
    insetPx > 0
      ? ` - clamp(0px, ${insetPx}px - ${safeInset("bottom")} - ${y}cqh + ${y}%, ${rest}cqh - ${rest}%)`
      : "";
  return {
    ...shiftedLineStyle(x, subtitleLineWidth(x)),
    top: `calc(${safeInset("top")} + ${rest}cqh)`,
    bottom: "auto",
    maxHeight: "100cqh",
    overflow: "hidden",
    transform: `translate(-50%, calc(-${rest}%${lift}))`,
  };
}

/** Style of the text block at a legacy place, shifted sideways when asked. */
function legacyStyle(
  positionStyle: CSSProperties,
  x: number,
  insetPx: number,
  hug: boolean,
): CSSProperties {
  // Only the bottom-anchored places can meet the control bar.
  const bottom = String(positionStyle.bottom ?? "");
  const bottomPx = bottom.endsWith("px") ? parseFloat(bottom) || 0 : 0;
  const liftPx = bottom === "auto" ? 0 : Math.max(0, insetPx - bottomPx);
  if (x === 0 && !hug) {
    return { left: 0, right: 0, ...positionStyle, transform: `translateY(-${liftPx}px)` };
  }
  if (x === 0) {
    return {
      ...shiftedLineStyle(0, 100),
      ...positionStyle,
      transform: `translate(-50%, -${liftPx}px)`,
    };
  }
  // Shifted lines wrap more, so a block too tall for its place is pushed back
  // onto the picture, from the top when it is taller than that.
  const toCqh = (length: CSSProperties["top"]) => String(length ?? "0px").replace("%", "cqh");
  const down =
    positionStyle.top === undefined
      ? `max(-${liftPx}px, 100% + ${toCqh(positionStyle.bottom)} - 100cqh - ${safeInset("bottom")})`
      : `min(0px, ${safeInset("top")} + 100cqh - ${toCqh(positionStyle.top)} - 100%)`;
  return {
    ...shiftedLineStyle(x, subtitleLineWidth(x)),
    ...positionStyle,
    maxHeight: "100cqh",
    overflow: "hidden",
    transform: `translate(-50%, ${down})`,
  };
}

/** Style of the block that holds every line on screen. */
export function subtitleBlockStyle(
  place: SubtitlePlace,
  /** The preset place, for text without a chosen height. */
  positionStyle: CSSProperties,
  {
    insetPx = 0,
    hug = false,
  }: {
    /**
     * How far up from the player's bottom the controls reach: text they would
     * cover is lifted clear of them.
     */
    insetPx?: number;
    /** Hug the text even without a shift, for an outline or a drag. */
    hug?: boolean;
  } = {},
): CSSProperties {
  const x = place.positionX ?? 0;
  return place.positionY === undefined
    ? legacyStyle(positionStyle, x, insetPx, hug)
    : movedStyle(x, place.positionY, insetPx);
}

/** Drops the free position, for a server that would refuse it. */
export function withoutFreePosition<T extends Partial<SubtitlePlace>>(appearance: T): T {
  const next = { ...appearance };
  delete next.positionX;
  delete next.positionY;
  return next;
}

/** Whether the server's contract accepts a free position. */
export function acceptsFreePosition(revision: number | undefined): boolean {
  return typeof revision === "number" && revision >= SUBTITLE_MOVE_REVISION;
}

/** What a server at `revision` accepts of an appearance. */
export function subtitleAppearanceForWrite<T extends Partial<SubtitlePlace>>(
  appearance: T,
  revision: number | undefined,
): T {
  return acceptsFreePosition(revision) ? appearance : withoutFreePosition(appearance);
}

export const SUBTITLE_MOVE_LABELS: Record<SubtitleMoveDirection, MessageKey> = {
  up: "web.subtitles.move.up",
  down: "web.subtitles.move.down",
  left: "web.subtitles.move.left",
  right: "web.subtitles.move.right",
};

/** "Height 27, right 12", or "Normal place" when nothing was moved. */
export function subtitlePlaceText(
  t: ReturnType<typeof useT>,
  place: SubtitlePlace,
  measured?: number,
): string {
  if (isDefaultSubtitlePlace(place)) return t("web.subtitles.move.defaultPlace");
  const height = subtitleHeight(place, measured);
  const x = place.positionX ?? 0;
  if (x === 0) return t("web.subtitles.move.valueHeight", { height });
  return t(x < 0 ? "web.subtitles.move.valueLeft" : "web.subtitles.move.valueRight", {
    height,
    steps: Math.abs(x),
  });
}
