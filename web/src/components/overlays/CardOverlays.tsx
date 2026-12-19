import { useLayoutEffect, useMemo, useRef, useState, type CSSProperties } from "react";

import { useLanguageNamesLoaded } from "@/lib/languageNamesLoader";
import { useUnstartedEpisodeCounts } from "@/hooks/useUnstartedEpisodeCounts";
import {
  applyOverlayStyle,
  getPreset,
  orderedCustomOverlaysForPosition,
  orderedOverlaysForPosition,
} from "@/lib/overlays";
import { cn } from "@/lib/utils";
import type { CardOverlayPrefs, OverlayData, OverlayPosition, OverlayPreset } from "@/lib/overlays";

import { WatchStatusBadge } from "./CardWatchStatus";
import { Badge } from "./OverlayBadge";
import { TopFittedBadge } from "./TopFittedBadge";
import {
  POSTER_VARS,
  applyLegacyPosterScale,
  resolveBadge,
  type Rail,
  type ResolvedBadge,
} from "./overlayBadgeGeometry";
import {
  EDGE_GAP,
  EDGE_INSET,
  POSTER_REFERENCE_WIDTH,
  WATCH_STATUS_GAP,
  applyLegacyWatchStatusScale,
  overlayLength,
  resolveStaticWatchStatus,
  setLegacyLength,
  supportsContainerQueryUnits,
  unstartedEpisodeCount,
  watchStatusCss,
  type CardOverlayVariant,
  type ResolvedWatchStatus,
  type ScalingMode,
  type WatchStatusState,
} from "./overlayScale";

// Corner stacks render at most this many badges; anything further down the
// user's order is dropped rather than colliding with the opposite corner.
// Edge rails run along the card's height and hold one more.
const MAX_BADGES_PER_CORNER = 3;
const MAX_BADGES_PER_RAIL = 4;

interface CardOverlaysProps {
  /** Null or omitted when badges are off or the card has no overlay metadata. */
  data?: OverlayData | null;
  prefs?: CardOverlayPrefs | null;
  /** Watch status for the top-right corner; renders even when badges are off. */
  userState?: WatchStatusState;
  variant?: CardOverlayVariant;
  /**
   * Set by hosts that draw a watch-progress bar along the bottom of the
   * artwork (ContinueWatchingCard, EpisodeRow, EpisodeCard). The bar
   * occupies the same edge strip as the bottom badge row, so the row rises
   * just clear of it; with no bar the badges stay flush in the corners.
   */
  hasProgressBar?: boolean;
}

function BadgeStack({
  badges,
  align,
  preset,
  scalingMode,
  rail,
}: {
  badges: ResolvedBadge[];
  align: "start" | "end";
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  rail?: Rail;
}) {
  return (
    <div
      className={`flex min-w-0 flex-col ${align === "start" ? "items-start" : "items-end"} ${preset.gapClass}`}
      style={{ gap: overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap) }}
    >
      {badges.map((badge) => (
        <Badge
          key={badge.def.id}
          badge={badge}
          preset={preset}
          scalingMode={scalingMode}
          rail={rail}
        />
      ))}
    </div>
  );
}

function TopCornerRow({
  badges,
  preset,
  scalingMode,
  status,
  variant,
  statusScalingMode,
  edgeInset,
  edgeGap,
  layerWidth,
}: {
  badges: ResolvedBadge[];
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  status: ResolvedWatchStatus | null;
  variant: CardOverlayVariant;
  statusScalingMode: ScalingMode;
  edgeInset: string;
  edgeGap: string;
  layerWidth: number;
}) {
  const slotRef = useRef<HTMLDivElement>(null);
  const [slotWidth, setSlotWidth] = useState<number | null>(null);
  const wsCss = watchStatusCss(variant, statusScalingMode);

  useLayoutEffect(() => {
    if (!status) return;
    const slot = slotRef.current;
    if (!slot) return;
    let cancelled = false;
    const update = () => {
      if (cancelled) return;
      const layerRectWidth =
        slot.closest<HTMLElement>("[data-card-overlays]")?.getBoundingClientRect().width ?? 0;
      const slotRectWidth = slot.getBoundingClientRect().width;
      if (layerRectWidth <= 0 && slotRectWidth <= 0) return;
      const padLeft = Number.parseFloat(getComputedStyle(slot).paddingLeft) || 0;
      const width = Math.max(0, slotRectWidth - padLeft);
      setSlotWidth((prev) => (prev !== null && Math.abs(prev - width) < 0.5 ? prev : width));
    };
    queueMicrotask(update);
    if (typeof ResizeObserver === "undefined") {
      return () => {
        cancelled = true;
      };
    }
    const observer = new ResizeObserver(update);
    observer.observe(slot);
    return () => {
      cancelled = true;
      observer.disconnect();
    };
  }, [status, variant, scalingMode]);

  return (
    <div
      data-overlay-edge="top"
      className="pointer-events-none absolute inset-x-0 top-0 z-10 flex items-start"
      style={{
        columnGap: status ? `${WATCH_STATUS_GAP}px` : edgeGap,
        paddingRight: status ? 0 : edgeInset,
      }}
    >
      <div
        ref={slotRef}
        className="flex min-w-0 flex-1 flex-col items-start"
        style={{
          paddingTop: edgeInset,
          paddingLeft: edgeInset,
          gap: overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap),
        }}
      >
        {badges.map((badge) =>
          status ? (
            <TopFittedBadge
              key={badge.def.id}
              badge={badge}
              preset={preset}
              scalingMode={scalingMode}
              availableWidth={slotWidth}
              layerWidth={layerWidth}
            />
          ) : (
            <Badge key={badge.def.id} badge={badge} preset={preset} scalingMode={scalingMode} />
          ),
        )}
      </div>
      {status ? (
        <div className="shrink-0" style={{ paddingTop: wsCss.inset, paddingRight: wsCss.inset }}>
          <WatchStatusBadge status={status} variant={variant} scalingMode={statusScalingMode} />
        </div>
      ) : null}
    </div>
  );
}

// The two bottom corners, drawn one row per level from the bottom up, so each
// badge shares its width only with the badge beside it. Side-by-side columns
// would each be as wide as their widest badge, and a long badge in one corner
// would cut the other corner's badges short even where the pair at each
// height fits. A pair too wide for the card wraps, the right badge onto a line
// of its own, so only a badge wider than the card on its own is cut short.
function BottomRows({
  left,
  right,
  preset,
  scalingMode,
  gap,
}: {
  left: ResolvedBadge[];
  right: ResolvedBadge[];
  preset: OverlayPreset;
  scalingMode: ScalingMode;
  gap: string;
}) {
  const levels = Math.max(left.length, right.length);
  // Index 0 is the top row, so the shorter corner lines up with the bottom.
  const at = (badges: ResolvedBadge[], level: number) => badges[badges.length - levels + level];
  const stackGap = overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap);
  return (
    <div className={`flex flex-col ${preset.gapClass}`} style={{ gap: stackGap }}>
      {Array.from({ length: levels }, (_, level) => {
        const start = at(left, level);
        const end = at(right, level);
        return (
          <div
            key={level}
            className="flex min-w-0 flex-wrap items-end"
            style={{ columnGap: gap, rowGap: stackGap }}
          >
            {start ? <Badge badge={start} preset={preset} scalingMode={scalingMode} /> : null}
            {end ? (
              <span className="ml-auto flex min-w-0 justify-end">
                <Badge badge={end} preset={preset} scalingMode={scalingMode} />
              </span>
            ) : null}
          </div>
        );
      })}
    </div>
  );
}

// The band layout draws an edge's badges as one row of marks with thin
// dividers between them. The row shows the marks that fit whole, in the
// viewer's order, and drops the rest, as a corner drops badges past its cap:
// a cut mark ("AT…") says nothing. Only a first mark too wide on its own
// truncates.
function BandMarks({
  badges,
  preset,
  scalingMode,
}: {
  badges: ResolvedBadge[];
  preset: OverlayPreset;
  scalingMode: ScalingMode;
}) {
  const rowRef = useRef<HTMLDivElement>(null);
  const gap = overlayLength(preset.stackGap, scalingMode, POSTER_VARS.stackGap);
  const marksKey = badges.map((badge) => `${badge.def.id}:${badge.label}`).join("|");

  useLayoutEffect(() => {
    const row = rowRef.current;
    const units = Array.from(row?.children ?? []) as HTMLElement[];
    const [first] = units;
    if (!row || !first || units.length < 2) return;
    const fit = () => {
      // Measure every mark at its full width.
      for (const unit of units) unit.style.display = "";
      first.style.flexShrink = "0";
      // Half a pixel absorbs subpixel rounding of the measured edges.
      const limit = row.getBoundingClientRect().right + 0.5;
      const firstDropped = units.findIndex(
        (unit, index) => index > 0 && unit.getBoundingClientRect().right > limit,
      );
      if (firstDropped === -1) return;
      for (const unit of units.slice(firstDropped)) unit.style.display = "none";
      // The first mark may shrink, and truncate, once it is alone.
      if (firstDropped === 1) first.style.flexShrink = "";
    };
    fit();
    if (typeof ResizeObserver === "undefined") return;
    // The marks resize too, when the badge font or an uploaded image loads.
    const observer = new ResizeObserver(fit);
    observer.observe(row);
    for (const unit of units) observer.observe(unit);
    return () => observer.disconnect();
  }, [marksKey, preset, scalingMode]);

  return (
    <div ref={rowRef} className="flex min-w-0 items-center" style={{ gap }}>
      {badges.map((badge, index) => (
        <span
          key={badge.def.id}
          className={cn("flex items-center", index === 0 ? "min-w-0" : "shrink-0")}
          style={{ gap }}
        >
          {index > 0 && (
            <span
              aria-hidden="true"
              className="h-[0.9em] w-px shrink-0 bg-white/40"
              style={{
                fontSize: overlayLength(preset.fontSize, scalingMode, POSTER_VARS.fontSize),
              }}
            />
          )}
          <Badge badge={badge} preset={preset} scalingMode={scalingMode} />
        </span>
      ))}
    </div>
  );
}

// Only unstarted series/seasons subscribe to ui.card_unstarted_episode_counts,
// so movies, episodes, and started shows pay no settings hook overhead.
function CardOverlaysWithUnstartedCount({
  unstartedCount,
  ...props
}: Omit<CardOverlaysProps, "userState"> & { unstartedCount: number }) {
  const show = useUnstartedEpisodeCounts();
  return (
    <CardOverlaysLayer
      {...props}
      status={show ? { kind: "remaining", count: unstartedCount } : null}
    />
  );
}

// Each card edge renders as ONE flex row holding the corner stacks on that
// edge. Sharing a row lets flexbox divide the card width between opposing
// corners (min-w-0 + truncate), so wide badges shrink instead of overlapping.
// The top row shares the top edge between top-left badges and the watch-status
// indicator (WatchStatusBadge) in the top-right corner, using the status
// mark's actual width rather than a fixed reservation.
// Badges placed on an edge rail stack vertically, centred on that side.
//
// Stacking contract with the card quick actions (watched/favorite bottom-left,
// more-menu bottom-right; web/src/components/MediaItemMenu.tsx): this whole
// layer paints at z-10 inside the artwork box, the action wrappers paint at
// z-20 as siblings of the artwork link in the same stacking context, so the
// actions always cover overlay badges. That is by design — badges sit flush in
// the corners and the actions (hover-revealed on fine pointers, persistent on
// coarse ones) render on top of them. The layer is pointer-events-none end to
// end, so a badge can never swallow a click aimed at an action underneath it.
export default function CardOverlays({
  data,
  prefs,
  userState,
  variant = "poster",
  hasProgressBar = false,
}: CardOverlaysProps) {
  const staticStatus = resolveStaticWatchStatus(userState, variant);
  if (staticStatus === null) {
    const unstarted = unstartedEpisodeCount(userState, variant);
    if (unstarted !== null) {
      return (
        <CardOverlaysWithUnstartedCount
          data={data}
          prefs={prefs}
          variant={variant}
          hasProgressBar={hasProgressBar}
          unstartedCount={unstarted}
        />
      );
    }
  }
  return (
    <CardOverlaysLayer
      data={data}
      prefs={prefs}
      variant={variant}
      hasProgressBar={hasProgressBar}
      status={staticStatus}
    />
  );
}

function CardOverlaysLayer({
  data,
  prefs,
  variant = "poster",
  hasProgressBar = false,
  status,
}: Omit<CardOverlaysProps, "userState"> & { status: ResolvedWatchStatus | null }) {
  // The language badge resolves names from lazily loaded data and stays empty
  // until it arrives; this re-renders the card when it does. Cards without the
  // badge skip the re-render.
  useLanguageNamesLoaded(Boolean(data && prefs?.items.original_language?.enabled === true));
  const preset = useMemo(
    () => (prefs ? applyOverlayStyle(getPreset(prefs.preset), prefs.style) : null),
    [prefs],
  );
  const resolve = (pos: OverlayPosition, limit: number): ResolvedBadge[] => {
    if (!data || !prefs || !preset) return [];
    const builtIn = orderedOverlaysForPosition(prefs, pos)
      .map((def) => resolveBadge(def, data, preset, prefs.items[def.id]))
      .filter((badge): badge is ResolvedBadge => badge !== null);
    const custom = orderedCustomOverlaysForPosition(prefs.custom, pos)
      .map(({ def, config, isImageOnly }) =>
        resolveBadge(def, data, preset, config, isImageOnly?.(data) ?? false),
      )
      .filter((badge): badge is ResolvedBadge => badge !== null);
    return [...builtIn, ...custom].slice(0, limit);
  };

  const topLeft = resolve("top-left", MAX_BADGES_PER_CORNER);
  const bottomLeft = resolve("bottom-left", MAX_BADGES_PER_CORNER);
  const bottomRight = resolve("bottom-right", MAX_BADGES_PER_CORNER);
  const leftRail = resolve("left-edge", MAX_BADGES_PER_RAIL);
  const rightRail = resolve("right-edge", MAX_BADGES_PER_RAIL);
  const hasAnyBadges =
    topLeft.length > 0 ||
    bottomLeft.length > 0 ||
    bottomRight.length > 0 ||
    leftRail.length > 0 ||
    rightRail.length > 0;

  const wide = variant === "wide";
  const hasContainerUnits = supportsContainerQueryUnits();
  const scalingMode: ScalingMode = wide ? "fixed" : hasContainerUnits ? "container" : "legacy";
  const statusScalingMode: ScalingMode = hasContainerUnits ? "container" : "legacy";
  const layerRef = useRef<HTMLDivElement>(null);
  const [layerWidth, setLayerWidth] = useState(POSTER_REFERENCE_WIDTH);

  useLayoutEffect(() => {
    const layer = layerRef.current;
    if (!layer || (!hasAnyBadges && !status)) return;
    const roundedPoster =
      preset !== null && scalingMode !== "fixed" && preset.borderRadius !== "full";
    const needsLegacyBadges = preset !== null && scalingMode === "legacy";
    const needsLegacyStatus = status !== null && statusScalingMode === "legacy";
    const needsTopMeasure = topLeft.length > 0 && status !== null && preset?.layout !== "band";

    if (!needsLegacyBadges && !roundedPoster && !needsLegacyStatus && !needsTopMeasure) {
      return;
    }

    let baseBorderRadius = preset && preset.borderRadius !== "full" ? preset.borderRadius : 0;
    if (roundedPoster && preset) {
      layer.style.removeProperty(POSTER_VARS.borderRadius);
      const badge = layer.querySelector<HTMLElement>("span[data-overlay-badge][class*='rounded']");
      if (badge) {
        // A rail tab squares one side, so the larger top corner is the radius.
        const computed = getComputedStyle(badge);
        const measured = [computed.borderTopLeftRadius, computed.borderTopRightRadius]
          .map((value) => Number.parseFloat(value ?? ""))
          .filter(Number.isFinite);
        if (measured.length > 0) baseBorderRadius = Math.max(...measured);
      }
    }

    const applyDomVars = (width: number, height: number) => {
      if (needsLegacyBadges && preset) {
        applyLegacyPosterScale(layer, width, preset, baseBorderRadius);
      } else if (roundedPoster) {
        setLegacyLength(
          layer,
          POSTER_VARS.borderRadius,
          baseBorderRadius,
          width / POSTER_REFERENCE_WIDTH,
        );
      }
      if (needsLegacyStatus) {
        applyLegacyWatchStatusScale(layer, width, height, variant);
      }
    };
    let cancelled = false;
    const syncLayerWidth = (width: number) => {
      if (cancelled || !needsTopMeasure || width <= 0) return;
      setLayerWidth((prev) => (Math.abs(prev - width) < 0.5 ? prev : width));
    };
    const rect = layer.getBoundingClientRect();
    // Apply legacy CSS variables synchronously during layout so child
    // TopFittedBadge microtask measurements always see updated font/padding sizes.
    applyDomVars(rect.width, rect.height);
    queueMicrotask(() => syncLayerWidth(rect.width));
    if (typeof ResizeObserver === "undefined") {
      return () => {
        cancelled = true;
      };
    }
    const observer = new ResizeObserver((entries) => {
      const entry = entries[0];
      if (!entry) return;
      applyDomVars(entry.contentRect.width, entry.contentRect.height);
      syncLayerWidth(entry.contentRect.width);
    });
    observer.observe(layer);
    return () => {
      cancelled = true;
      observer.disconnect();
    };
  }, [hasAnyBadges, preset, scalingMode, status, statusScalingMode, topLeft.length, variant]);

  if (!hasAnyBadges && !status) {
    return null;
  }

  const band = preset?.layout === "band";
  const edgeInset = overlayLength(EDGE_INSET, scalingMode, POSTER_VARS.edgeInset);
  const edgeGap = overlayLength(EDGE_GAP, scalingMode, POSTER_VARS.edgeGap);
  // The progress bar's top edge sits at a fixed 0.5rem + 3px
  // (WatchProgressBar) while edgeInset shrinks with the card, so small cards
  // need the fixed 14px floor (0.5rem + 6px) to keep bottom badges clear of it.
  const bottomInset = hasProgressBar
    ? `max(calc(${edgeInset} * 2), calc(0.5rem + 6px))`
    : edgeInset;
  const wsCss = watchStatusCss(variant, statusScalingMode);
  // A filled badge on a rail sits flush against the edge as a tab; a
  // transparent one (minimal, band) keeps the corner inset.
  const flushRails = !band && preset?.id !== "minimal";
  const railInset = flushRails ? 0 : edgeInset;

  const bandScrim = (edge: "top" | "bottom"): CSSProperties => ({
    background: `linear-gradient(to ${edge === "top" ? "bottom" : "top"}, rgb(0 0 0 / 0.85), rgb(0 0 0 / 0.6) 55%, transparent)`,
  });

  return (
    // Positions are on the artwork, which doesn't mirror: the layer lays out left to
    // right in every language (its rows are flex rows, and the overflow check
    // measures right edges). container-type: size lets watch status scale with
    // width, height, or the shorter side (cqi, cqh, cqmin).
    <div
      ref={layerRef}
      dir="ltr"
      data-card-overlays={variant}
      className="@container/card-overlays pointer-events-none absolute inset-0 z-10"
      style={{ containerType: "size" }}
    >
      {topLeft.length === 0 && status ? (
        <div
          data-overlay-edge="top"
          className="pointer-events-none absolute inset-x-0 top-0 z-10 flex items-start justify-end"
        >
          <div className="shrink-0" style={{ paddingTop: wsCss.inset, paddingRight: wsCss.inset }}>
            <WatchStatusBadge status={status} variant={variant} scalingMode={statusScalingMode} />
          </div>
        </div>
      ) : null}
      {topLeft.length > 0 &&
        preset &&
        (band ? (
          <div
            data-overlay-edge="top"
            className="pointer-events-none absolute inset-x-0 top-0 z-10 flex items-start"
            style={{
              ...bandScrim("top"),
              paddingLeft: edgeInset,
              paddingRight: status ? 0 : edgeInset,
              paddingBottom: `calc(${edgeInset} * 3)`,
              columnGap: edgeGap,
            }}
          >
            <div className="min-w-0 flex-1" style={{ paddingTop: edgeInset }}>
              <BandMarks badges={topLeft} preset={preset} scalingMode={scalingMode} />
            </div>
            {status ? (
              <div
                className="shrink-0"
                style={{ paddingTop: wsCss.inset, paddingRight: wsCss.inset }}
              >
                <WatchStatusBadge
                  status={status}
                  variant={variant}
                  scalingMode={statusScalingMode}
                />
              </div>
            ) : null}
          </div>
        ) : (
          <TopCornerRow
            badges={topLeft}
            preset={preset}
            scalingMode={scalingMode}
            status={status}
            variant={variant}
            statusScalingMode={statusScalingMode}
            edgeInset={edgeInset}
            edgeGap={edgeGap}
            layerWidth={layerWidth}
          />
        ))}
      {leftRail.length > 0 && preset && (
        <div
          data-overlay-edge="left"
          className="pointer-events-none absolute top-1/2 z-10 flex max-w-[60%] -translate-y-1/2"
          style={{ left: railInset }}
        >
          <BadgeStack
            badges={leftRail}
            align="start"
            preset={preset}
            scalingMode={scalingMode}
            rail={flushRails ? "left" : undefined}
          />
        </div>
      )}
      {rightRail.length > 0 && preset && (
        <div
          data-overlay-edge="right"
          className="pointer-events-none absolute top-1/2 z-10 flex max-w-[60%] -translate-y-1/2 justify-end"
          style={{ right: railInset }}
        >
          <BadgeStack
            badges={rightRail}
            align="end"
            preset={preset}
            scalingMode={scalingMode}
            rail={flushRails ? "right" : undefined}
          />
        </div>
      )}
      {(bottomLeft.length > 0 || bottomRight.length > 0) &&
        preset &&
        (band ? (
          /* One centred strip for the whole bottom edge, left corner first. */
          <div
            data-overlay-edge="bottom"
            className="pointer-events-none absolute inset-x-0 bottom-0 z-10 flex justify-center"
            style={{
              ...bandScrim("bottom"),
              paddingTop: `calc(${edgeInset} * 3)`,
              paddingInline: edgeInset,
              paddingBottom: bottomInset,
            }}
          >
            <BandMarks
              badges={[...bottomLeft, ...bottomRight]}
              preset={preset}
              scalingMode={scalingMode}
            />
          </div>
        ) : (
          /* Bottom badges anchor flush in the corners with the same inset as
             the top row; card actions cover them by design (see above). The
             single exception is a watch-progress bar, which lives in this same
             edge strip and would be cut in half by a flush badge, so hosts
             that draw one lift the row clear of it with the same floor as band. */
          <div
            data-overlay-edge="bottom"
            className="pointer-events-none absolute inset-x-2 bottom-2 z-10"
            style={{ right: edgeInset, bottom: bottomInset, left: edgeInset }}
          >
            <BottomRows
              left={bottomLeft}
              right={bottomRight}
              preset={preset}
              scalingMode={scalingMode}
              gap={edgeGap}
            />
          </div>
        ))}
    </div>
  );
}
