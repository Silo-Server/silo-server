import { GUIDE_COLUMN } from "@/lib/tv/guideColumn";

const MINUTE_MS = 60_000;

/**
 * How the Full Guide's lanes are drawn at a screen width: the channel
 * column's width, how far time runs to a pixel, and how far before now the
 * grid opens. A compact row at phone width has its number, name and star on
 * one line.
 */
export function guideLaneScale(wide: boolean, compact: boolean) {
  const pxPerMinute = wide ? 5 : 4;
  return {
    // At desktop width this is where the column starts; the viewer may change it there.
    channelWidth: wide ? GUIDE_COLUMN.default : compact ? 136 : 104,
    pxPerMs: pxPerMinute / MINUTE_MS,
    // Room for the title of what is on now, less of it on a phone.
    nowLeadMs: (wide ? 30 : 15) * MINUTE_MS,
  };
}

/** Where the grid is asked to scroll to. Each new `seq` is one request. */
export interface GuidePosition {
  /** The instant to put at the lane's left edge; null puts now a little in from it. */
  ms: number | null;
  seq: number;
}
