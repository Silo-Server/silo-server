import type { TVChannel } from "@/api/v2/tv";

/** Channels read each side of the playing one: a few presses of channel up or down, with no request. */
export const NEIGHBOURS_EACH_SIDE = 5;
/** A press this close to an end of the stretch held reads the next stretch, before it is needed. */
const NEAR_EDGE = 2;

/** A stretch of the lineup around a channel, and where it is in the whole. */
export interface LineupWindow {
  items: TVChannel[];
  /** Where the first channel held is in the lineup, from 0. */
  offset: number;
  /** How many channels the lineup holds. */
  total: number;
}

/** The part of a key that marks a stretch of the lineup, after the lineup's own root. */
export const LINEUP_WINDOW = "around";

export const reachesStart = (held: LineupWindow) => held.offset === 0;
export const reachesEnd = (held: LineupWindow) => held.offset + held.items.length >= held.total;

/** Where a channel is in the stretch held, and what the stretch can say of its neighbours. */
export interface LineupPlace {
  /** Its place in the stretch; -1 when the stretch does not hold it. */
  index: number;
  /** The channel after it, when the stretch holds one. */
  after?: TVChannel;
  /** The channel before it, when the stretch holds one. */
  before?: TVChannel;
  /** It is the lineup's last channel, or next to it: channel up will want the first. */
  wantsFirst: boolean;
  /** It is the lineup's first channel, or next to it: channel down will want the last. */
  wantsLast: boolean;
  /** It is close to an end of the stretch that is not an end of the lineup: time to read on. */
  nearOpenEdge: boolean;
}

export function placeIn(held: LineupWindow | undefined, channelId: string): LineupPlace {
  const index = held ? held.items.findIndex((channel) => channel.id === channelId) : -1;
  if (!held || index < 0)
    return { index: -1, wantsFirst: false, wantsLast: false, nearOpenEdge: false };
  const fromEnd = held.items.length - 1 - index;
  return {
    index,
    after: held.items[index + 1],
    before: held.items[index - 1],
    wantsFirst: reachesEnd(held) && fromEnd < NEAR_EDGE && !reachesStart(held),
    wantsLast: reachesStart(held) && index < NEAR_EDGE && !reachesEnd(held),
    nearOpenEdge:
      (index < NEAR_EDGE && !reachesStart(held)) || (fromEnd < NEAR_EDGE && !reachesEnd(held)),
  };
}
