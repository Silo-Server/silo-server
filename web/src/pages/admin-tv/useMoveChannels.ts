import { useMemo, useState } from "react";

import type { NumberingPlace, NumberingRequest } from "./ChannelNumbersDialog";

/**
 * Moving channels on the list: a place is picked for them there, and what it
 * changes is asked about. `openLineup` shows the whole lineup in its order and
 * answers how to go back to the list as it was.
 */
export function useMoveChannels(openLineup: () => () => void) {
  // Which they are stays as it was, whatever the list is narrowed to
  // meanwhile. `back` is the list as it was left.
  const [placing, setPlacing] = useState<(NumberingRequest & { back: () => void }) | null>(null);
  const moving = useMemo(() => new Set(placing?.ids), [placing]);
  // What is asked about: the place picked, or the source's own numbers.
  const [numbering, setNumbering] = useState<{
    request: NumberingRequest;
    place: NumberingPlace;
  } | null>(null);
  return {
    placing,
    moving,
    numbering,
    setNumbering,
    /** Shows the whole lineup, to pick a place in it for these. */
    startPlacing: (request: NumberingRequest) => setPlacing({ ...request, back: openLineup() }),
    stopPlacing: () => {
      placing?.back();
      setPlacing(null);
    },
  };
}
