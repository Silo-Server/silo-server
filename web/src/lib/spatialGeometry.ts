// The geometry behind arrow-key focus movement (see spatialNavigation).

export type NavDirection = "up" | "down" | "left" | "right";

export interface NavBox {
  left: number;
  top: number;
  right: number;
  bottom: number;
}

// Rings, negative margins and rounding let neighbours overlap by a few pixels
// without either being "behind" the other.
export const OVERLAP_TOLERANCE = 8;
// Drifting sideways costs more than travelling forward, so Down from a card
// picks the card below it over a nearer one off to the side.
const ORTHOGONAL_WEIGHT = 2;

function intervalGap(aStart: number, aEnd: number, bStart: number, bEnd: number): number {
  return Math.max(0, bStart - aEnd, aStart - bEnd);
}

export function intervalOverlap(
  aStart: number,
  aEnd: number,
  bStart: number,
  bEnd: number,
): number {
  return Math.max(0, Math.min(aEnd, bEnd) - Math.max(aStart, bStart));
}

/**
 * How far `to` lies from `from` in `direction`, or null when it is not in that
 * direction at all. Compared in order, lower is nearer:
 *
 * 1. Whether `to` is out of line, sharing none of `from`'s cross axis. Anything
 *    in line wins, so Up from a card reaches the card above it rather than a
 *    sidebar link off to the side that happens to be closer.
 * 2. Distance, where sharing more of the cross axis counts in a candidate's
 *    favour: the card beside this one beats a short sidebar link the same
 *    distance away.
 * 3. Alignment of centres, for exact ties.
 *
 * With `cone` false, an out-of-line box counts however far off to the side it
 * lies.
 */
function directionalDistance(
  from: NavBox,
  to: NavBox,
  direction: NavDirection,
  cone = true,
): [number, number, number] | null {
  const horizontal = direction === "left" || direction === "right";
  const fromCenter = horizontal ? (from.left + from.right) / 2 : (from.top + from.bottom) / 2;
  const toCenter = horizontal ? (to.left + to.right) / 2 : (to.top + to.bottom) / 2;
  let gap: number;
  switch (direction) {
    case "right":
      gap = to.left - from.right;
      break;
    case "left":
      gap = from.left - to.right;
      break;
    case "down":
      gap = to.top - from.bottom;
      break;
    case "up":
      gap = from.top - to.bottom;
      break;
  }
  const forward = direction === "right" || direction === "down" ? 1 : -1;
  if (gap < -OVERLAP_TOLERANCE || (toCenter - fromCenter) * forward <= 0) return null;

  const [fromStart, fromEnd, toStart, toEnd] = horizontal
    ? [from.top, from.bottom, to.top, to.bottom]
    : [from.left, from.right, to.left, to.right];
  const overlap = intervalOverlap(fromStart, fromEnd, toStart, toEnd);
  const sideways = intervalGap(fromStart, fromEnd, toStart, toEnd);
  // Out of line, it must still lie within 45° of the direction pressed: Down
  // from the corner of a page is not a way to reach the far side of the screen.
  if (cone && overlap === 0 && sideways > Math.max(0, gap)) return null;
  const distance = Math.max(0, gap) + sideways * ORTHOGONAL_WEIGHT - Math.sqrt(overlap);
  const centerOffset = Math.abs((fromStart + fromEnd) / 2 - (toStart + toEnd) / 2);
  return [overlap > 0 ? 0 : 1, distance, centerOffset];
}

function isNearer(a: readonly number[], b: readonly number[]): boolean {
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return (a[i] ?? 0) < (b[i] ?? 0);
  }
  return false;
}

/** Index of the nearest box in `direction`, or -1 when there is none. */
export function pickNearest(
  from: NavBox,
  boxes: NavBox[],
  direction: NavDirection,
  cone = true,
): number {
  let best = -1;
  let bestScore: number[] | null = null;
  boxes.forEach((box, index) => {
    const score = directionalDistance(from, box, direction, cone);
    if (score && (!bestScore || isNearer(score, bestScore))) {
      best = index;
      bestScore = score;
    }
  });
  return best;
}
