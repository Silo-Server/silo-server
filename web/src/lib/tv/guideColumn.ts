import { useSyncExternalStore } from "react";

import { storage } from "@/utils/storage";

/**
 * The Full Guide's channel column at desktop width: how wide it is, how wide
 * it may be made, and where the choice is kept (this browser). At phone
 * width the column has the width its layout was made for, and no handle.
 */
// The usual width has room for a tile, a five-figure number and some twenty letters of a name.
export const GUIDE_COLUMN = { default: 304, min: 168, max: 480, step: 16 } as const;
/** The lanes keep at least this much of the grid, whatever width was chosen on a wider screen. */
export const GUIDE_MIN_LANES = 240;

/**
 * The custom property every part of the grid is laid out from. A drag sets
 * it on the grid's frame, so the column follows the pointer without one row
 * being drawn again; the width is kept in state only where the drag ends.
 */
export const GUIDE_COLUMN_VAR = "--guide-channel-width";

/** A CSS length: `px` in from the channel column's right edge. */
export const fromColumn = (px = 0): string =>
  px === 0 ? `var(${GUIDE_COLUMN_VAR})` : `calc(var(${GUIDE_COLUMN_VAR}) + ${px}px)`;

/** A width inside the column's limits; what is no number is the usual width. */
export const clampGuideColumn = (px: number, max: number = GUIDE_COLUMN.max): number =>
  Number.isFinite(px)
    ? Math.round(Math.min(max, Math.max(GUIDE_COLUMN.min, px)))
    : GUIDE_COLUMN.default;

// The width the viewer chose, and how wide the grid is on screen now.
let chosen: number | null = null;
let room: number | null = null;
const listeners = new Set<() => void>();
const tell = () => {
  for (const listener of listeners) listener();
};

function read(): number {
  if (chosen === null) {
    const stored = storage.get(storage.KEYS.TV_GUIDE_CHANNEL_WIDTH) ?? "";
    // Whole digits only: "200px" is not a width this page wrote.
    chosen = /^\d+$/.test(stored.trim()) ? clampGuideColumn(Number(stored)) : GUIDE_COLUMN.default;
  }
  return chosen;
}

/**
 * The widest the column may be on this screen: its own limit, or less where
 * the grid is narrow, so the lanes always have room and the handle stays in
 * reach. A grid that has not been measured has the column's own limit.
 */
export function guideColumnMax(): number {
  if (room === null || room <= 0) return GUIDE_COLUMN.max;
  return Math.max(GUIDE_COLUMN.min, Math.min(GUIDE_COLUMN.max, Math.floor(room - GUIDE_MIN_LANES)));
}

/** The width drawn: the one chosen, held to what this screen has room for. The choice itself is kept. */
const effective = () => Math.min(read(), guideColumnMax());

/** Sets the column's width and remembers it; `null` goes back to the usual width and forgets. */
export function setGuideColumnWidth(px: number | null) {
  chosen = px === null ? GUIDE_COLUMN.default : clampGuideColumn(px);
  // A browser that keeps nothing still has the width for this visit.
  if (px === null) storage.remove(storage.KEYS.TV_GUIDE_CHANNEL_WIDTH);
  else storage.set(storage.KEYS.TV_GUIDE_CHANNEL_WIDTH, String(chosen));
  tell();
}

/** The grid was measured: it is `px` wide on screen. */
export function setGuideColumnRoom(px: number) {
  if (px === room) return;
  room = px;
  tell();
}

const subscribe = (listener: () => void) => {
  listeners.add(listener);
  return () => listeners.delete(listener);
};

/** The channel column's width: the viewer's at desktop width, the layout's own at phone width. */
export function useGuideColumnWidth(wide: boolean, phoneWidth: number): number {
  const width = useSyncExternalStore(subscribe, effective, () => GUIDE_COLUMN.default);
  return wide ? width : phoneWidth;
}

export function useGuideColumnMax(): number {
  return useSyncExternalStore(subscribe, guideColumnMax, () => GUIDE_COLUMN.max);
}

/** Forgets what was read and measured, for a test that starts over. */
export function resetGuideColumnForTests() {
  chosen = null;
  room = null;
}
