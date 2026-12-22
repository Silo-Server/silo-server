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
export const WATCH_STATUS_MAX_TEXT_FACTOR = 1.35;
export const TEXT_SCALE_FACTOR_CSS = `clamp(1, var(--ui-root-text-ratio, 1), ${WATCH_STATUS_MAX_TEXT_FACTOR})`;

// container: container query units; legacy: CSS variables a ResizeObserver
// fills from the measured width; fixed: reference pixels (wide cards).
export type ScalingMode = "container" | "legacy" | "fixed";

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

export interface WatchStatusMetrics {
  checkDiameter: number;
  countHeight: number;
  fontSize: number;
  inset: number;
}

export interface WatchStatusCss {
  checkDiameter: string;
  countHeight: string;
  fontSize: string;
  inset: string;
}

export const WATCH_STATUS_VARS = {
  checkDiameter: "--card-watch-status-check",
  countHeight: "--card-watch-status-count",
  fontSize: "--card-watch-status-font",
  inset: "--card-watch-status-inset",
} as const;

function clampRounded(value: number, min: number, max: number): number {
  return Math.min(Math.max(Math.round(value), min), max);
}

/**
 * Bounded watch-status sizing from final artwork dimensions, matching Apple's
 * handheld WatchStatusMetrics and Android handheld WatchStatusMetrics.
 */
export function watchStatusMetrics(
  artworkWidth: number,
  artworkHeight: number,
  variant: CardOverlayVariant,
  textFactor = 1,
): WatchStatusMetrics {
  const clampedText = Math.min(Math.max(textFactor, 1), WATCH_STATUS_MAX_TEXT_FACTOR);
  const checkDiameter =
    variant === "wide"
      ? clampRounded(artworkHeight * 0.125, 18, 24) * clampedText
      : clampRounded(artworkWidth * 0.11, 16, 20) * clampedText;
  const countHeight = clampRounded(artworkWidth * 0.14, 20, 24) * clampedText;
  const fontSize = clampRounded(artworkWidth * 0.085, 11, 13) * clampedText;
  const inset = clampRounded(Math.min(artworkWidth, artworkHeight) * 0.045, 5, 9) * clampedText;
  return { checkDiameter, countHeight, fontSize, inset };
}

// Reference fallback sizes when neither container units nor ResizeObserver are available.
const REFERENCE_POSTER_STATUS = watchStatusMetrics(185, 277.5, "poster", 1);
const REFERENCE_WIDE_STATUS = watchStatusMetrics(280, 157.5, "wide", 1);

export function watchStatusCss(variant: CardOverlayVariant, mode: ScalingMode): WatchStatusCss {
  if (mode === "container") {
    const checkBase =
      variant === "wide" ? "clamp(18px, 12.5cqh, 24px)" : "clamp(16px, 11cqi, 20px)";
    return {
      checkDiameter: `calc(${checkBase} * ${TEXT_SCALE_FACTOR_CSS})`,
      countHeight: `calc(clamp(20px, 14cqi, 24px) * ${TEXT_SCALE_FACTOR_CSS})`,
      fontSize: `calc(clamp(11px, 8.5cqi, 13px) * ${TEXT_SCALE_FACTOR_CSS})`,
      inset: `calc(clamp(5px, 4.5cqmin, 9px) * ${TEXT_SCALE_FACTOR_CSS})`,
    };
  }
  const fallback = variant === "wide" ? REFERENCE_WIDE_STATUS : REFERENCE_POSTER_STATUS;
  if (mode === "legacy") {
    return {
      checkDiameter: `calc(var(${WATCH_STATUS_VARS.checkDiameter}, ${fallback.checkDiameter}px) * ${TEXT_SCALE_FACTOR_CSS})`,
      countHeight: `calc(var(${WATCH_STATUS_VARS.countHeight}, ${fallback.countHeight}px) * ${TEXT_SCALE_FACTOR_CSS})`,
      fontSize: `calc(var(${WATCH_STATUS_VARS.fontSize}, ${fallback.fontSize}px) * ${TEXT_SCALE_FACTOR_CSS})`,
      inset: `calc(var(${WATCH_STATUS_VARS.inset}, ${fallback.inset}px) * ${TEXT_SCALE_FACTOR_CSS})`,
    };
  }
  return {
    checkDiameter: `calc(${fallback.checkDiameter}px * ${TEXT_SCALE_FACTOR_CSS})`,
    countHeight: `calc(${fallback.countHeight}px * ${TEXT_SCALE_FACTOR_CSS})`,
    fontSize: `calc(${fallback.fontSize}px * ${TEXT_SCALE_FACTOR_CSS})`,
    inset: `calc(${fallback.inset}px * ${TEXT_SCALE_FACTOR_CSS})`,
  };
}

export function applyLegacyWatchStatusScale(
  element: HTMLElement,
  width: number,
  height: number,
  variant: CardOverlayVariant,
) {
  if (width <= 0 || height <= 0) return;
  const metrics = watchStatusMetrics(width, height, variant, 1);
  element.style.setProperty(WATCH_STATUS_VARS.checkDiameter, `${metrics.checkDiameter}px`);
  element.style.setProperty(WATCH_STATUS_VARS.countHeight, `${metrics.countHeight}px`);
  element.style.setProperty(WATCH_STATUS_VARS.fontSize, `${metrics.fontSize}px`);
  element.style.setProperty(WATCH_STATUS_VARS.inset, `${metrics.inset}px`);
}

export function overlayLength(pixels: number, mode: ScalingMode, legacyVariable: string): string {
  if (mode === "fixed") return `${pixels}px`;
  if (mode === "legacy") return `var(${legacyVariable}, ${pixels}px)`;
  return `${Number(((pixels / POSTER_REFERENCE_WIDTH) * 100).toFixed(6))}cqi`;
}

// Every poster card asks on every render, so the answer is cached. It is keyed
// to the `CSS` object so a replaced global (as in tests) is asked again.
let containerQueryUnitsSupport: { css: typeof CSS; supported: boolean } | null = null;

export function supportsContainerQueryUnits(): boolean {
  if (typeof CSS === "undefined" || typeof CSS.supports !== "function") return false;
  if (containerQueryUnitsSupport?.css !== CSS) {
    containerQueryUnitsSupport = {
      css: CSS,
      supported:
        CSS.supports("container-type", "size") &&
        CSS.supports("width", "1cqi") &&
        CSS.supports("height", "1cqh") &&
        CSS.supports("width", "1cqmin"),
    };
  }
  return containerQueryUnitsSupport.supported;
}

export function setLegacyLength(
  element: HTMLElement,
  variable: string,
  pixels: number,
  scale: number,
) {
  element.style.setProperty(variable, `${Number((pixels * scale).toFixed(4))}px`);
}
