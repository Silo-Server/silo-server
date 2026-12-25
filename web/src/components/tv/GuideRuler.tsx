import { fromColumn } from "@/lib/tv/guideColumn";
import { memo, useCallback, useMemo, useState } from "react";
import { useAppLanguage, useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { GUIDE_STEP_MS } from "@/lib/tv/guide";
import { formatGuideDay } from "@/lib/tv/timeZone";
import { formatCount } from "@/lib/numberFormat";
import { cn } from "@/lib/utils";

export const RULER_HEIGHT = 36;
/** Past the schedule's last instant: room to say that it ends there. */
export const GUIDE_TAIL_WIDTH = 176;
const PILL_GAP = 4;
const RULER_LABEL_WIDTH_PX = 68;

interface GuideRulerProps {
  /** The time the lanes span: the schedule the server keeps. */
  startMs: number;
  endMs: number;
  /** The hours to draw labels for: what is on screen and a little around it. */
  fromMs: number;
  toMs: number;
  /** Pixel bounds of the visible lanes, excluding the sticky channel column. */
  viewportLeft: number;
  viewportRight: number;
  /** The half hours on screen, for the column's description read aloud. */
  shownFromMs: number;
  shownToMs: number;
  nowMs: number;
  timeZone: string;
  pxPerMs: number;
  /** Shown in the channel column's header; null leaves it out. */
  channelCount: number | null;
  /** Each midnight inside the held time, in the zone shown. */
  midnights: readonly number[];
}

/**
 * The grid's header row: the channel column's heading, a label each half
 * hour, each new day, the Now pill, and where the schedule starts and ends.
 */
export const GuideRuler = memo(function GuideRuler({
  startMs,
  endMs,
  fromMs,
  toMs,
  viewportLeft,
  viewportRight,
  shownFromMs,
  shownToMs,
  nowMs,
  timeZone,
  pxPerMs,
  channelCount,
  midnights,
}: GuideRulerProps) {
  const t = useT();
  // Times come from a plain helper; follow language and clock-format changes.
  useAppLanguage();
  const timeLabel = (ms: number) => formatTime(ms, { timeZone });
  const laneWidth = (endMs - startMs) * pxPerMs;
  const nowLeft = (nowMs - startMs) * pxPerMs;
  const nowVisible = nowLeft >= viewportLeft && nowLeft < Math.min(laneWidth, viewportRight);

  // Keep the line at the current minute. Only its label moves in from the
  // edges. Measure on resize, not on each scroll, as type size and locale vary.
  const [labelWidth, setLabelWidth] = useState(0);
  const measureLabel = useCallback((label: HTMLSpanElement | null) => {
    if (!label) return;
    const measure = () => setLabelWidth(label.offsetWidth);
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(label);
    return () => observer.disconnect();
  }, []);
  const pillWidth = Math.min(labelWidth + 16, viewportRight - viewportLeft - 2 * PILL_GAP);
  const timeOnly = labelWidth + 8 > pillWidth;
  const pillLeft = Math.max(
    viewportLeft + PILL_GAP,
    Math.min(nowLeft - pillWidth / 2, viewportRight - pillWidth - PILL_GAP),
  );
  const underPill = (left: number) =>
    nowVisible &&
    left < pillLeft + pillWidth + PILL_GAP &&
    left + RULER_LABEL_WIDTH_PX > pillLeft - PILL_GAP;
  const tickWidth = (left: number) => {
    const end = nowVisible && left < pillLeft ? pillLeft - PILL_GAP : viewportRight;
    return Math.max(0, Math.min(GUIDE_STEP_MS * pxPerMs, end - left));
  };
  // The schedule is days long: only the half hours near the screen are drawn.
  const ticks = useMemo(() => {
    const result: number[] = [];
    const first =
      startMs + Math.max(0, Math.ceil((fromMs - startMs) / GUIDE_STEP_MS)) * GUIDE_STEP_MS;
    for (let ms = first; ms < Math.min(endMs, toMs); ms += GUIDE_STEP_MS) result.push(ms);
    return result;
  }, [endMs, fromMs, startMs, toMs]);

  return (
    <div
      role="row"
      aria-rowindex={1}
      className="border-border bg-card sticky top-0 z-30 flex border-b"
      style={{ height: RULER_HEIGHT }}
    >
      <div
        role="columnheader"
        className={cn(
          "bg-card text-muted-foreground border-border sticky z-20 flex shrink-0 items-center justify-between gap-2 border-e font-semibold tracking-wider uppercase",
          channelCount === null ? "justify-center px-1 text-[0.625rem]" : "px-3 text-[0.6875rem]",
        )}
        style={{ left: 0, width: fromColumn() }}
      >
        <span className="truncate">{t("web.tv.guide.channelColumn")}</span>
        {channelCount !== null ? (
          <span aria-hidden="true" className="tabular-nums">
            {formatCount(channelCount)}
          </span>
        ) : null}
      </div>
      <div role="columnheader" className="relative shrink-0" style={{ width: laneWidth }}>
        <span className="sr-only">
          {t("web.tv.guide.timeColumn", {
            // What is on screen, not the sixteen days the lanes span.
            day: formatGuideDay(Math.max(startMs, shownFromMs), timeZone),
            start: timeLabel(Math.max(startMs, shownFromMs)),
            end: timeLabel(Math.min(endMs, shownToMs)),
          })}
        </span>
        {ticks.map((ms) => {
          // A new day's label stands in for the midnight tick, and the
          // schedule's start for the first one.
          if (midnights.includes(ms) || ms === startMs) return null;
          const left = (ms - startMs) * pxPerMs;
          // Keep the tick at either edge, with its time only where the
          // full label fits. A clipped hour can look like another time.
          const hidden = underPill(left) || left + 8 < viewportLeft;
          return (
            <span
              key={ms}
              aria-hidden="true"
              data-testid="guide-tick"
              data-under-now={underPill(left) ? "true" : undefined}
              className="text-muted-foreground border-border @container/tick absolute top-0 flex h-full items-center border-s text-xs font-medium tabular-nums"
              style={{
                left,
                width: tickWidth(left),
              }}
            >
              <span
                className={cn(
                  "ps-2 whitespace-nowrap @max-[4.25rem]/tick:invisible",
                  hidden && "invisible",
                )}
              >
                {timeLabel(ms)}
              </span>
            </span>
          );
        })}
        {midnights.map((ms) => {
          const left = (ms - startMs) * pxPerMs;
          // Near midnight the pill sits on the new day's label, as it can
          // on a tick's: the day is drawn by its line alone then.
          const hidden = underPill(left) || left + 8 < viewportLeft;
          return (
            <span
              key={ms}
              data-testid="guide-day-start"
              data-under-now={underPill(left) ? "true" : undefined}
              className="border-primary text-foreground @container/tick absolute top-0 z-[5] flex h-full items-center border-s-2 text-xs font-semibold whitespace-nowrap"
              style={{ left, width: tickWidth(left) }}
            >
              <span
                aria-hidden="true"
                className={cn(
                  "bg-card ps-2 pe-1 @max-[6rem]/tick:invisible",
                  hidden && "invisible",
                )}
              >
                {formatGuideDay(ms, timeZone, "short")}
              </span>
              <span className="sr-only">
                {t("web.tv.guide.dayStarts", { day: formatGuideDay(ms, timeZone) })}
              </span>
            </span>
          );
        })}
        {!midnights.includes(startMs) ? (
          <span
            data-testid="guide-schedule-start"
            className="border-muted-foreground/70 text-muted-foreground bg-card absolute top-0 z-[5] flex h-full items-center border-s-2 ps-2 pe-1 text-xs font-semibold whitespace-nowrap"
            style={{ left: 0 }}
          >
            {t("web.tv.guide.scheduleStart")}
          </span>
        ) : null}
        {nowVisible && (
          <span
            data-testid="guide-now-pill"
            className="bg-destructive-fill text-destructive-foreground pointer-events-none absolute top-1/2 z-10 flex -translate-y-1/2 justify-center overflow-hidden rounded-full py-0.5 text-[0.6875rem] font-semibold whitespace-nowrap tabular-nums"
            style={{ left: pillLeft, width: pillWidth }}
          >
            {/* Keep the full label measurable and available to screen readers. */}
            <span ref={measureLabel} className={cn("shrink-0", timeOnly && "opacity-0")}>
              {t("web.tv.guide.nowLine", { time: timeLabel(nowMs) })}
            </span>
            {timeOnly && (
              <span aria-hidden="true" className="absolute">
                {timeLabel(nowMs)}
              </span>
            )}
          </span>
        )}
      </div>
      <div
        role="columnheader"
        data-testid="guide-schedule-tail"
        className="text-muted-foreground border-muted-foreground/70 flex shrink-0 items-center border-s-2 ps-2 text-xs font-semibold whitespace-nowrap"
        style={{ width: GUIDE_TAIL_WIDTH }}
      >
        {t("web.tv.guide.scheduleEnd")}
      </div>
    </div>
  );
});
