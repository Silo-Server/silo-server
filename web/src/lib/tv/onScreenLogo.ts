import type { components } from "@/api/v2/schema";
import type { MarkerRegionView } from "@/player/types";

export type OnScreenLogo = components["schemas"]["TVOnScreenLogo"];

/** Seconds of the program during which the logo stays off. */
export interface QuietSpan {
  start: number;
  end: number;
}

/** What turning the logo on for the first time sets. */
export const DEFAULT_ON_SCREEN_LOGO: OnScreenLogo = {
  enabled: true,
  corner: "bottom_right",
  anchor: "picture",
  style: "color",
  width_percent: 9,
  margin_x_percent: 4,
  margin_y_percent: 4,
  opacity_percent: 60,
  every_seconds: 900,
  show_seconds: 20,
  avoid_credits: true,
  show_on_tune: true,
};

/** An opaque logo that never leaves is the one a screen can keep a trace of. */
export function risksBurnIn(logo: OnScreenLogo): boolean {
  return logo.enabled && logo.every_seconds === 0 && logo.opacity_percent > 50;
}

/** The spans a logo set to avoid credits stays off for, from the file's markers. */
export function quietSpans(logo: OnScreenLogo, regions: readonly MarkerRegionView[]): QuietSpan[] {
  return logo.avoid_credits ? regions.map(({ start, end }) => ({ start, end })) : [];
}

export const inQuietSpan = (position: number, quiet: readonly QuietSpan[]) =>
  quiet.some((span) => span.start <= position && position < span.end);

/** The first moment from `at` on that is in no quiet span. `quiet` is ordered by start. */
function afterQuiet(at: number, quiet: readonly QuietSpan[]): number {
  let from = at;
  for (const span of quiet) if (span.start <= from && from < span.end) from = span.end;
  return from;
}

/**
 * Whether the logo is up at `position`, in seconds of the program. It is a
 * function of the position alone: every viewer sees the logo over the same
 * pictures, and pausing or rewinding changes nothing about when.
 *
 * Each period of `every_seconds` has one showing, due at its start. One due
 * in a quiet span comes up when that ends, unless its period is over by then,
 * and a quiet span that begins during a showing takes the logo off.
 */
export function logoIsUp(
  logo: OnScreenLogo,
  position: number,
  quiet: readonly QuietSpan[] = [],
): boolean {
  if (!logo.enabled || !(position >= 0)) return false;
  if (inQuietSpan(position, quiet)) return false;
  if (logo.every_seconds <= 0) return true;
  const due = Math.floor(position / logo.every_seconds) * logo.every_seconds;
  const start = afterQuiet(due, quiet);
  return position >= start && position < start + logo.show_seconds;
}

export const SHIFT_SECONDS = 180;
const SHIFTS = [
  [0, 0],
  [1, 0],
  [1, 1],
  [0, 1],
  [-1, 1],
  [-1, 0],
  [-1, -1],
  [0, -1],
  [1, -1],
] as const;

/**
 * Where the logo sits around its place at `seconds` of the device's clock: a
 * step of -1, 0 or 1 each way, so its edges never rest on the same pixels for
 * long. Not by the position in the program, which starts over with each one:
 * on a channel of short clips the logo would never move.
 */
export function logoShift(seconds: number): readonly [number, number] {
  return SHIFTS[Math.floor(Math.max(0, seconds) / SHIFT_SECONDS) % SHIFTS.length] ?? SHIFTS[0];
}
