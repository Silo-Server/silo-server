import type { CSSProperties } from "react";
import type { MessageKey, t as translate } from "@/i18n";
import { storedObject } from "@/lib/storedObject";
import { POSITION_OPTIONS, type SubtitleAppearance } from "@/lib/subtitleAppearance";

export const SUBTITLE_MAX_X = 20;
/** Room kept free at each side of a moved line, in percent of the frame's width. */
const SIDE_MARGIN = 3;
/** A drag this close to the centre line lands on it. */
const CENTRE_SNAP = 2;

export type SubtitlePreset = SubtitleAppearance["position"];

/**
 * Where text was moved to on one device: player.subtitle_place. Without a
 * height the preset decides it, and without either the text was not moved.
 */
export interface SubtitlePlace {
  /** Shift of the text's centre in percent of the frame's width, -20 to 20. */
  positionX?: number;
  /** Height in the frame, from 0 (lowest) to 100 (highest). */
  positionY?: number;
}

export type SubtitleMoveDirection = "up" | "down" | "left" | "right";

export const UNMOVED: SubtitlePlace = {};

const clamp = (value: number, min: number, max: number) => Math.min(max, Math.max(min, value));

function integerIn(value: unknown, min: number, max: number): number | undefined {
  return typeof value === "number" && Number.isInteger(value) && value >= min && value <= max
    ? value
    : undefined;
}

/** The place a stored value names. A coordinate that is missing or unusable is left out. */
export function parseSubtitlePlace(value: unknown): SubtitlePlace {
  const stored = storedObject(value);
  return placeOf(
    integerIn(stored.positionX, -SUBTITLE_MAX_X, SUBTITLE_MAX_X),
    integerIn(stored.positionY, 0, 100),
  );
}

/** Only what is set, so a place can be stored as it is. */
function placeOf(x: number | undefined, y: number | undefined): SubtitlePlace {
  return { ...(x ? { positionX: x } : {}), ...(y === undefined ? {} : { positionY: y }) };
}

export function isMoved(place: SubtitlePlace): boolean {
  return Boolean(place.positionX) || place.positionY !== undefined;
}

export function isSamePlace(a: SubtitlePlace, b: SubtitlePlace): boolean {
  return (a.positionX ?? 0) === (b.positionX ?? 0) && a.positionY === b.positionY;
}

/** A side shift and, when given, a height, kept within their limits. */
export function subtitlePlaceAt(x: number, y?: number): SubtitlePlace {
  return placeOf(
    clamp(Math.round(x), -SUBTITLE_MAX_X, SUBTITLE_MAX_X),
    y === undefined ? undefined : clamp(Math.round(y), 0, 100),
  );
}

/** Where the text on screen is drawn right now. */
export interface DrawnSubtitle {
  /** Its height on the 0-100 scale. Below 0 or above 100 is outside the frame. */
  height: number;
  /** Whether the frame leaves it room to go up and down. */
  travels: boolean;
}

/** For setting state after each layout: the same place measured again is no change. */
export const keepSameDrawn = (now: DrawnSubtitle) => (last: DrawnSubtitle | undefined) =>
  last?.height === now.height && last.travels === now.travels ? last : now;

/**
 * About where each preset sits for a two-line subtitle, for a control used
 * before anything is drawn to measure.
 */
const PRESET_HEIGHT: Record<SubtitlePreset, number> = { bottom: 8, "lower-third": 14, top: 92 };

export function drawnSubtitleAt(preset: SubtitlePreset): DrawnSubtitle {
  return { height: PRESET_HEIGHT[preset], travels: true };
}

/** The height to show: the chosen one, else where the text is drawn. */
export function subtitleHeight(place: SubtitlePlace, drawn: DrawnSubtitle): number {
  return place.positionY ?? clamp(drawn.height, 0, 100);
}

/**
 * One step in a direction, or null when the text can go no further that way.
 * A sideways step leaves an unset height unset. Text drawn outside the frame
 * steps onto its nearest edge.
 */
export function nudgeSubtitlePlace(
  place: SubtitlePlace,
  direction: SubtitleMoveDirection,
  drawn: DrawnSubtitle,
): SubtitlePlace | null {
  const x = place.positionX ?? 0;
  if (direction === "left" || direction === "right") {
    const next = x + (direction === "left" ? -1 : 1);
    return Math.abs(next) > SUBTITLE_MAX_X ? null : subtitlePlaceAt(next, place.positionY);
  }
  if (!drawn.travels) return null;
  const y = place.positionY ?? drawn.height;
  if (direction === "up") return y >= 100 ? null : subtitlePlaceAt(x, y < 0 ? 0 : y + 1);
  return y <= 0 ? null : subtitlePlaceAt(x, y > 100 ? 100 : y - 1);
}

export interface Rect {
  left: number;
  top: number;
  width: number;
  height: number;
}

/** The player's area in px, and how much of each side is not safe to draw on. */
export interface SubtitlePane {
  width: number;
  height: number;
  safe: Record<"top" | "right" | "bottom" | "left", number>;
}

export const NO_SAFE_AREA: SubtitlePane["safe"] = { top: 0, right: 0, bottom: 0, left: 0 };

/**
 * What a place is measured in: the largest centred 16:9 rectangle in the
 * player, less what the device's safe area takes. The film's shape and zoom
 * play no part, so one value looks alike on every screen.
 */
export function subtitleFrame({ width, height, safe }: SubtitlePane): Rect {
  const fitWidth = Math.min(width, (height * 16) / 9);
  const fitHeight = Math.min(height, (width * 9) / 16);
  const left = Math.max(safe.left, (width - fitWidth) / 2);
  const top = Math.max(safe.top, (height - fitHeight) / 2);
  return {
    left,
    top,
    width: Math.max(0, width - Math.max(safe.right, (width - fitWidth) / 2) - left),
    height: Math.max(0, height - Math.max(safe.bottom, (height - fitHeight) / 2) - top),
  };
}

/**
 * The top and height text moves within. Text taller than the frame gets just
 * the room it needs, as much above as below where the safe area allows.
 */
export function subtitleBounds(pane: SubtitlePane, stackHeight: number) {
  const frame = subtitleFrame(pane);
  if (stackHeight <= frame.height) return { top: frame.top, height: frame.height };
  const safeHeight = pane.height - pane.safe.top - pane.safe.bottom;
  const height = Math.min(stackHeight, safeHeight);
  const top = frame.top - (height - frame.height) / 2;
  return {
    top: clamp(top, pane.safe.top, pane.height - pane.safe.bottom - height),
    height,
  };
}

/** Where a block of text is, from its top edge and height: the drawing rule backwards. */
export function drawnSubtitle(pane: SubtitlePane, top: number, stackHeight: number): DrawnSubtitle {
  const bounds = subtitleBounds(pane, stackHeight);
  const travel = bounds.height - stackHeight;
  if (travel < 1) return { height: 0, travels: false };
  const height = (1 - (top - bounds.top) / travel) * 100;
  // Rounded away from the frame, so text just outside it still counts as outside.
  if (height < 0) return { height: Math.floor(height), travels: true };
  if (height > 100) return { height: Math.ceil(height), travels: true };
  return { height: Math.round(height), travels: true };
}

/** The side shift that puts the text's centre at `centre` px of the player. */
export function subtitleShiftFromCentre(frame: Rect, centre: number) {
  if (frame.width <= 0) return 0;
  const x = Math.round(((centre - frame.left) / frame.width) * 100 - 50);
  return Math.abs(x) <= CENTRE_SNAP ? 0 : clamp(x, -SUBTITLE_MAX_X, SUBTITLE_MAX_X);
}

/** How wide lines may be in px before they wrap. */
export function subtitleLineWidth(frame: Rect, x: number): number {
  return (frame.width * 2 * (50 - Math.abs(x) - SIDE_MARGIN)) / 100;
}

/**
 * Centred on its anchor with `translate`, apart from the `transform` that lifts
 * it: the player animates that one, and only up and down.
 */
function shiftedStyle(frame: Rect, x: number, safeHeight: number): CSSProperties {
  return {
    translate: "-50% 0",
    left: `${frame.left + (frame.width * (50 + x)) / 100}px`,
    right: "auto",
    width: "max-content",
    maxWidth: `${subtitleLineWidth(frame, x)}px`,
    maxHeight: `${safeHeight}px`,
    overflow: "hidden",
  };
}

/** Style of the block that holds every line on screen. */
export function subtitleBlockStyle(
  place: SubtitlePlace,
  /** The preset, for text without a chosen height. */
  positionStyle: CSSProperties,
  pane: SubtitlePane,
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
  const { height, safe } = pane;
  const x = place.positionX ?? 0;
  const frame = subtitleFrame(pane);
  const safeHeight = height - safe.top - safe.bottom;

  if (place.positionY !== undefined) {
    // In the transform 100% is the block's own height, so nothing here waits
    // for it to be measured. `room` is what the frame leaves free above and
    // below the block; a block with none grows past the frame evenly.
    const room = `max(0px, ${frame.height}px - 100%)`;
    const above = (100 - place.positionY) / 100;
    const grown = `clamp(${safe.top - frame.top}px, min(0px, (${frame.height}px - 100%) / 2), ${height - safe.bottom - frame.top}px - 100%)`;
    const covered = insetPx - (height - frame.top - frame.height);
    const lift =
      insetPx > 0
        ? ` - clamp(0px, ${covered}px - ${place.positionY / 100} * ${room}, ${above} * ${room})`
        : "";
    return {
      ...shiftedStyle(frame, x, safeHeight),
      top: `${frame.top}px`,
      bottom: "auto",
      transform: `translateY(calc(${above} * ${room} + ${grown}${lift}))`,
    };
  }

  // Only the bottom-anchored presets can meet the control bar.
  const anchor = String(positionStyle.bottom ?? "auto");
  const bottomPx = anchor.endsWith("%")
    ? (parseFloat(anchor) / 100) * height
    : parseFloat(anchor) || 0;
  const liftPx = anchor === "auto" ? 0 : Math.max(0, insetPx - bottomPx);
  const transform = `translateY(-${liftPx}px)`;
  if (x === 0) {
    return hug
      ? {
          translate: "-50% 0",
          left: "50%",
          right: "auto",
          width: "max-content",
          maxWidth: "100%",
          ...positionStyle,
          transform,
        }
      : { left: 0, right: 0, ...positionStyle, transform };
  }
  // Shifted lines wrap more, so a block too tall for its place is pushed back
  // onto the picture, from the top when it is taller than that.
  const top = String(positionStyle.top ?? "0px");
  const topPx = top.endsWith("%") ? (parseFloat(top) / 100) * height : parseFloat(top) || 0;
  const pushed =
    anchor === "auto"
      ? `min(0px, max(${safe.top - topPx}px, ${height - safe.bottom - topPx}px - 100%))`
      : `max(-${liftPx}px, 100% - ${height - safe.top - bottomPx}px)`;
  return {
    ...shiftedStyle(frame, x, safeHeight),
    ...positionStyle,
    transform: `translateY(${pushed})`,
  };
}

export const SUBTITLE_MOVE_LABELS: Record<SubtitleMoveDirection, MessageKey> = {
  up: "web.subtitles.move.up",
  down: "web.subtitles.move.down",
  left: "web.subtitles.move.left",
  right: "web.subtitles.move.right",
};

/** "Height 27, right 12" or "Left 4", for text that was moved. */
export function movedPlaceText(
  t: typeof translate,
  { positionX: x = 0, positionY: height }: SubtitlePlace,
): string {
  const steps = Math.abs(x);
  if (height === undefined) {
    return t(x < 0 ? "web.subtitles.move.valueOnlyLeft" : "web.subtitles.move.valueOnlyRight", {
      steps,
    });
  }
  if (x === 0) return t("web.subtitles.move.valueHeight", { height });
  return t(x < 0 ? "web.subtitles.move.valueLeft" : "web.subtitles.move.valueRight", {
    height,
    steps,
  });
}

/** The moved place, or the preset's own name for text that was not moved. */
export function subtitlePlaceText(
  t: typeof translate,
  place: SubtitlePlace,
  preset: SubtitlePreset,
): string {
  if (isMoved(place)) return movedPlaceText(t, place);
  return POSITION_OPTIONS.find((option) => option.value === preset)?.label ?? "";
}
