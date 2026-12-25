// Card-relative sizing shared by the badge layer and the watch-status corner.
// Lengths are authored in pixels at the reference poster width and become
// container query units, so a badge keeps its proportion on every card size.

// The desktop Home carousel's measured 185px overlay layer is the visual
// reference, including when the host card has its standard 1px border.
export const POSTER_REFERENCE_WIDTH = 185;
export const EDGE_INSET = 8;
export const EDGE_GAP = 8;

// Minimum clear gap between top-left badges and the top-right watch-status mark.
export const WATCH_STATUS_GAP = 3;

// Badges and watch-status indicators grow with text size up to this factor;
// past it they would cover a small poster. Smaller-than-default text never
// shrinks them.
const WATCH_STATUS_MAX_TEXT_FACTOR = 1.35;
export const TEXT_SCALE_FACTOR_CSS = `clamp(1, var(--ui-root-text-ratio, 1), ${WATCH_STATUS_MAX_TEXT_FACTOR})`;

// container: container query units; fixed: reference pixels (wide cards).
export type ScalingMode = "container" | "fixed";

export type CardOverlayVariant = "poster" | "wide";

// The fields the watch-status corner reads, so a season's watch rollup fits
// as well as a card's user state.
export interface WatchStatusState {
  played?: boolean;
  watched_count?: number | null;
  unplayed_count?: number | null;
}

export type ResolvedWatchStatus = { kind: "played" } | { kind: "remaining"; count: number };

// The episodes a started, unfinished series or season has left, or null.
// Wide cards show only a watched check, never episode counts. An untouched
// series shows nothing unless the profile opts in (see unstartedEpisodeCount):
// by default its count would be on every new show.
function remainingEpisodes(
  userState: WatchStatusState | undefined,
  variant: CardOverlayVariant,
): number | null {
  if (variant === "wide" || !userState || userState.played) return null;
  const watched = userState.watched_count ?? 0;
  const left = userState.unplayed_count ?? 0;
  return watched > 0 && left > 0 ? left : null;
}

// The episodes of a series or season the profile hasn't started, or null.
export function unstartedEpisodeCount(
  userState: WatchStatusState | undefined,
  variant: CardOverlayVariant,
): number | null {
  if (variant === "wide" || !userState || userState.played) return null;
  const left = userState.unplayed_count ?? 0;
  return userState.watched_count === 0 && left > 0 ? left : null;
}

export function resolveStaticWatchStatus(
  userState: WatchStatusState | undefined,
  variant: CardOverlayVariant = "poster",
): ResolvedWatchStatus | null {
  if (userState?.played === true) return { kind: "played" };
  const left = remainingEpisodes(userState, variant);
  return left !== null ? { kind: "remaining", count: left } : null;
}

export interface WatchStatusCss {
  checkDiameter: string;
  countHeight: string;
  fontSize: string;
  inset: string;
}

/**
 * Bounded watch-status sizing from the artwork's dimensions, matching Apple's
 * handheld WatchStatusMetrics and Android handheld WatchStatusMetrics.
 */
export function watchStatusCss(variant: CardOverlayVariant): WatchStatusCss {
  const checkBase = variant === "wide" ? "clamp(18px, 12.5cqh, 24px)" : "clamp(16px, 11cqi, 20px)";
  return {
    checkDiameter: `calc(${checkBase} * ${TEXT_SCALE_FACTOR_CSS})`,
    countHeight: `calc(clamp(20px, 14cqi, 24px) * ${TEXT_SCALE_FACTOR_CSS})`,
    fontSize: `calc(clamp(11px, 8.5cqi, 13px) * ${TEXT_SCALE_FACTOR_CSS})`,
    inset: `calc(clamp(5px, 4.5cqmin, 9px) * ${TEXT_SCALE_FACTOR_CSS})`,
  };
}

export function overlayLength(pixels: number, mode: ScalingMode): string {
  if (mode === "fixed") return `${pixels}px`;
  return `${Number(((pixels / POSTER_REFERENCE_WIDTH) * 100).toFixed(6))}cqi`;
}
