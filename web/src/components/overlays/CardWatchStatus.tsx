import { Check } from "lucide-react";
import { useLayoutEffect, useRef, type CSSProperties } from "react";

import { useUnstartedEpisodeCounts } from "@/hooks/useUnstartedEpisodeCounts";
import { numberText, useT } from "@/i18n";

import {
  applyLegacyWatchStatusScale,
  resolveStaticWatchStatus,
  supportsContainerQueryUnits,
  unstartedEpisodeCount,
  watchStatusCss,
  type CardOverlayVariant,
  type ResolvedWatchStatus,
  type ScalingMode,
  type WatchStatusState,
} from "./overlayScale";

interface CardWatchStatusProps {
  userState: WatchStatusState | undefined;
  variant?: CardOverlayVariant;
}

// Standalone watch-status corner for cards that draw only watch status without
// CardOverlays. Cards that render CardOverlays pass `userState` into it instead
// so the top badge row shares one flex row with this indicator.
export default function CardWatchStatus({ userState, variant = "poster" }: CardWatchStatusProps) {
  const staticStatus = resolveStaticWatchStatus(userState, variant);
  if (staticStatus !== null) {
    return <StandaloneWatchStatus status={staticStatus} variant={variant} />;
  }
  const unstarted = unstartedEpisodeCount(userState, variant);
  return unstarted === null ? null : (
    <StandaloneUnstartedEpisodeCount count={unstarted} variant={variant} />
  );
}

// A series or season the profile hasn't started shows its count only when the
// profile turned on ui.card_unstarted_episode_counts. Only these posters read
// the setting.
function StandaloneUnstartedEpisodeCount({
  count,
  variant,
}: {
  count: number;
  variant: CardOverlayVariant;
}) {
  const show = useUnstartedEpisodeCounts();
  return show ? (
    <StandaloneWatchStatus status={{ kind: "remaining", count }} variant={variant} />
  ) : null;
}

function StandaloneWatchStatus({
  status,
  variant,
}: {
  status: ResolvedWatchStatus;
  variant: CardOverlayVariant;
}) {
  const containerRef = useRef<HTMLDivElement>(null);
  const scaling: ScalingMode = supportsContainerQueryUnits() ? "container" : "legacy";
  const css = watchStatusCss(variant, scaling);

  useLayoutEffect(() => {
    const el = containerRef.current;
    if (!el || scaling !== "legacy" || typeof ResizeObserver === "undefined") return;
    const update = (width: number, height: number) =>
      applyLegacyWatchStatusScale(el, width, height, variant);
    const rect = el.getBoundingClientRect();
    update(rect.width, rect.height);
    const observer = new ResizeObserver((entries) => {
      const entry = entries[0];
      if (entry) update(entry.contentRect.width, entry.contentRect.height);
    });
    observer.observe(el);
    return () => observer.disconnect();
  }, [scaling, variant]);

  return (
    <div
      ref={containerRef}
      dir="ltr"
      className="@container/card-watch-status pointer-events-none absolute inset-0 z-10 flex items-start justify-end"
      style={{ containerType: "size" }}
    >
      <div style={{ paddingTop: css.inset, paddingRight: css.inset }}>
        <WatchStatusBadge status={status} variant={variant} scalingMode={scaling} />
      </div>
    </div>
  );
}

export function WatchStatusBadge({
  status,
  variant,
  scalingMode,
}: {
  status: ResolvedWatchStatus;
  variant: CardOverlayVariant;
  scalingMode: ScalingMode;
}) {
  const t = useT();
  const css = watchStatusCss(variant, scalingMode);

  if (status.kind === "played") {
    const style: CSSProperties = {
      width: css.checkDiameter,
      height: css.checkDiameter,
    };
    // A black check: white on this green is 2.5:1, below the 3:1 a graphic
    // needs; black is 8.5:1, the side readableTextOn picks.
    return (
      <span
        role="img"
        aria-label={t("web.common.overlays.watched")}
        data-watched-indicator={variant}
        className="grid shrink-0 place-items-center rounded-full border border-white/35 bg-emerald-500 text-black shadow-sm"
        style={style}
      >
        <Check aria-hidden="true" strokeWidth={3.25} style={{ width: "70%", height: "70%" }} />
      </span>
    );
  }

  const style: CSSProperties = {
    minWidth: css.countHeight,
    height: css.countHeight,
    fontSize: css.fontSize,
  };
  return (
    <span
      role="img"
      dir="ltr"
      aria-label={t("web.common.overlays.episodesLeft", {
        count: status.count,
        count_text: status.count,
      })}
      data-watch-status-remaining={status.count}
      className="grid shrink-0 place-items-center rounded-full border border-white/20 bg-black/65 px-[0.4em] leading-none font-bold whitespace-nowrap text-white tabular-nums shadow-sm backdrop-blur-sm"
      style={style}
    >
      {numberText(status.count)}
    </span>
  );
}
