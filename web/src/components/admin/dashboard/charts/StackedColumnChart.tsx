import { useMemo, useState } from "react";

import { useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { cn } from "@/lib/utils";
import { chartSeriesColor, stackSegments } from "./chartMath";
import { ChartLegend, ChartTooltip, ChartTooltipRow } from "./chartChrome";
import { formatLocale } from "@/lib/appLocale";

export interface StackedColumnBucket {
  /** Bucket start in epoch milliseconds. */
  t: number;
  /** One value per series, in the same order as `seriesLabels`. */
  segments: readonly number[];
}

export interface StackedColumnChartProps {
  buckets: readonly StackedColumnBucket[];
  /** Series names, in fixed entity order — index 0 sits at the baseline. */
  seriesLabels: readonly string[];
  /** Plot height (numbers are pixels) (legend and tick labels sit outside it); ignored when `fill`. */
  height?: number | string;
  /** Fill each time band and include a count axis instead of narrow dashboard marks. */
  histogram?: boolean;
  highlightedSeries?: readonly number[];
  /**
   * Take the height of the parent instead of `height`, so the columns follow
   * the widget's row height. The marks are laid out in CSS rather than in a
   * viewBox, so a taller box simply gives every column more room. Below the
   * dashboard's 12-column layout the rows are content-sized, and
   * `.admin-chart-fill` in app.css keeps the plot at a fixed-height chart's
   * 10rem instead.
   */
  fill?: boolean;
  formatValue?: (value: number) => string;
  formatBucket?: (t: number) => string;
  /** A shorter axis label when the tooltip spells out a date range. */
  formatTick?: (t: number) => string;
  /** Skip the default key when the caller provides an interactive legend. */
  hideLegend?: boolean;
  /** Label for the tooltip's total row; omit to hide the row. */
  totalLabel?: string;
  ariaLabel: string;
  className?: string;
}

/** Maximum width for the narrow columns in dashboard widgets. */
const MAX_COLUMN_WIDTH = 24;
/** Enough height that a single play is still visible above the baseline. */
const MIN_SEGMENT_PX = 2;
const TARGET_TICK_LABELS = 4;

function defaultFormatValue(value: number): string {
  return value.toLocaleString(formatLocale());
}

/**
 * Baseline-anchored stacked columns for bucketed counts (playback by method).
 *
 * Only the topmost segment of a column is rounded. Every column carries
 * its own hover/focus readout.
 */
export function StackedColumnChart({
  buckets,
  seriesLabels,
  height = 160,
  histogram = false,
  highlightedSeries,
  fill = false,
  formatValue = defaultFormatValue,
  formatBucket = (time) => formatTime(time),
  formatTick = formatBucket,
  hideLegend = false,
  totalLabel,
  ariaLabel,
  className,
}: StackedColumnChartProps) {
  const t = useT();
  const [activeIndex, setActiveIndex] = useState<number | null>(null);

  const columns = useMemo(
    () =>
      buckets.map((bucket) => {
        const segments = stackSegments(seriesLabels.map((_, index) => bucket.segments[index] ?? 0));
        const total = segments[segments.length - 1]?.end ?? 0;
        let topIndex = -1;
        for (const segment of segments) {
          if (segment.value > 0) {
            topIndex = segment.index;
          }
        }
        return { t: bucket.t, segments, total, topIndex };
      }),
    [buckets, seriesLabels],
  );

  const max = columns.reduce((peak, column) => Math.max(peak, column.total), 0);
  const scaleMax = histogram ? Math.max(4, Math.ceil(max / 4) * 4) : max || 1;
  const tickStride = Math.max(1, Math.ceil(columns.length / TARGET_TICK_LABELS));
  const tickCount = Math.min(7, columns.length);
  const ticks = histogram
    ? Array.from({ length: tickCount }, (_, i) =>
        Math.round((i * (columns.length - 1)) / Math.max(1, tickCount - 1)),
      )
    : Array.from({ length: Math.ceil(columns.length / tickStride) }, (_, i) => i * tickStride);
  const active = activeIndex === null ? null : (columns[activeIndex] ?? null);
  const columnRatio = (index: number) =>
    columns.length > 0 ? (index + 0.5) / columns.length : 0.5;
  const activeRatio = activeIndex === null ? 0.5 : columnRatio(activeIndex);

  // Time runs left to right in every language; the plot and its labels use physical
  // coordinates (eslint.config.js PHYSICAL_DIRECTION).
  return (
    <div
      dir="ltr"
      className={cn(
        "w-full",
        histogram && "@container/plot pe-2",
        fill && "flex min-h-0 flex-1 flex-col",
        className,
      )}
      style={
        histogram
          ? { paddingInlineStart: `max(2.25rem, ${formatValue(scaleMax).length + 1}ch)` }
          : undefined
      }
    >
      {!hideLegend && (
        <ChartLegend
          className="mb-2.5 shrink-0"
          entries={seriesLabels.map((label, index) => ({
            label,
            color: chartSeriesColor(index),
          }))}
        />
      )}
      <div
        className={cn("relative", fill && "admin-chart-fill")}
        style={fill ? undefined : { height }}
      >
        {histogram &&
          [0, 0.5, 1].map((fraction) => (
            <div
              key={fraction}
              aria-hidden="true"
              className={cn(
                "border-border/70 pointer-events-none absolute w-full border-dashed",
                fraction > 0 && "border-t",
              )}
              style={{ bottom: `${fraction * 100}%` }}
            >
              <span className="text-muted-foreground absolute end-full me-1.5 -translate-y-1/2 text-[0.6875rem] tabular-nums">
                {formatValue(scaleMax * fraction)}
              </span>
            </div>
          ))}
        <div
          role="img"
          aria-label={ariaLabel}
          className={cn("flex h-full items-stretch", histogram ? "relative" : "gap-[2px]")}
          onPointerLeave={() => setActiveIndex(null)}
        >
          {columns.map((column, index) => (
            <div
              key={column.t}
              className={cn(
                "focus-visible:ring-ring flex min-w-0 flex-1 justify-center rounded-sm transition-colors duration-100 focus-visible:ring-2 focus-visible:outline-none",
                activeIndex === index && "bg-foreground/5",
              )}
              tabIndex={0}
              aria-label={t("web.admin.dashboard.chart.columnReading", {
                bucket: formatBucket(column.t),
                value: formatValue(column.total),
              })}
              onPointerEnter={() => setActiveIndex(index)}
              onFocus={() => setActiveIndex(index)}
              onBlur={() => setActiveIndex(null)}
            >
              <div
                className={cn(
                  "flex h-full flex-col-reverse justify-start",
                  histogram
                    ? "w-[max(65%,calc(100%-clamp(3px,1.15cqw,18px)))] gap-px"
                    : "w-full gap-[2px]",
                )}
                style={{ maxWidth: histogram ? undefined : MAX_COLUMN_WIDTH }}
              >
                {column.segments.map((segment) =>
                  segment.value > 0 ? (
                    <div
                      key={segment.index}
                      className={cn(
                        segment.index === column.topIndex && "rounded-t-[4px]",
                        highlightedSeries !== undefined &&
                          !highlightedSeries.includes(segment.index) &&
                          "opacity-45",
                      )}
                      style={{
                        height: `${(segment.value / scaleMax) * 100}%`,
                        minHeight: MIN_SEGMENT_PX,
                        backgroundColor: chartSeriesColor(segment.index),
                      }}
                    />
                  ) : null,
                )}
              </div>
            </div>
          ))}
        </div>
        <div
          aria-hidden="true"
          className="bg-border/70 pointer-events-none absolute inset-x-0 bottom-0 h-px"
        />
        {active ? (
          <ChartTooltip xRatio={activeRatio} title={formatBucket(active.t)}>
            {seriesLabels.map((label, index) => (
              <ChartTooltipRow
                key={label}
                color={chartSeriesColor(index)}
                label={label}
                value={formatValue(active.segments[index]?.value ?? 0)}
              />
            ))}
            {totalLabel !== "" ? (
              <div className="border-border/60 mt-1 border-t pt-1">
                <ChartTooltipRow
                  label={totalLabel ?? t("web.admin.dashboard.chart.total")}
                  value={formatValue(active.total)}
                />
              </div>
            ) : null}
          </ChartTooltip>
        ) : null}
      </div>
      <div className="text-muted-foreground relative mt-1.5 h-3.5 shrink-0 text-[0.625rem] tabular-nums">
        {ticks.map((index, i) => {
          const column = columns[index];
          if (!column) return null;
          const ratio = columnRatio(index);
          return (
            <span
              key={column.t}
              className={cn(
                "absolute whitespace-nowrap",
                histogram && "text-[0.625rem] @min-[460px]/plot:text-[0.6875rem]",
                histogram &&
                  i % 2 !== 0 &&
                  i < ticks.length - 1 &&
                  "hidden @min-[460px]/plot:block",
              )}
              style={{
                left: histogram ? `clamp(20px, ${ratio * 100}%, 100% - 20px)` : `${ratio * 100}%`,
                transform:
                  !histogram && ratio < 0.1
                    ? "translateX(0)"
                    : !histogram && ratio > 0.9
                      ? "translateX(-100%)"
                      : "translateX(-50%)",
              }}
            >
              {formatTick(column.t)}
            </span>
          );
        })}
      </div>
    </div>
  );
}
