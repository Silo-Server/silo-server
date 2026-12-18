/** .hud-transport-btn's width. */
const TRANSPORT_BUTTON_REM = 3;

/** One way to lay out the transport row: the play button's width and the gap between buttons. */
export interface TransportSizing {
  playRem: number;
  gapRem: number;
}

/**
 * Picks how a transport row that cannot wrap fits across `widthPx`: the first
 * of `sizings` (largest first) that fits, with `sidesRem` of padding around
 * the row. When none fits, as on a phone with large text, the last sizing is
 * zoomed down to the room left, so every button stays on screen.
 */
export function fitTransport<S extends TransportSizing>(
  sizings: readonly S[],
  slots: number,
  sidesRem: number,
  widthPx: number,
  rem: number,
): { sizing: S; zoom: number } {
  const rowRem = ({ playRem, gapRem }: S) =>
    (slots - 1) * (TRANSPORT_BUTTON_REM + gapRem) + playRem;
  const fitting = sizings.find((sizing) => (rowRem(sizing) + sidesRem) * rem <= widthPx);
  if (fitting) return { sizing: fitting, zoom: 1 };
  const last = sizings[sizings.length - 1]!;
  if (widthPx <= 0) return { sizing: last, zoom: 1 };
  return { sizing: last, zoom: (widthPx - sidesRem * rem) / (rowRem(last) * rem) };
}
