import { StackedColumnChart, chartSeriesColor } from "@/components/admin/dashboard/charts";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import type { AdminInsightsProblemsPage } from "@/hooks/queries/admin/insights";
import { useT } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { preferredDateLocale } from "@/lib/datetime";

import { formatActivityBucketLabel } from "./insightsHelpers";
import { buildProblemTimeline, PROBLEM_KINDS, REFUSAL_KINDS } from "./problemTimeline";
import { formatCount } from "./problemsFormat";

export function ProblemDistribution({
  data,
  refused = false,
  selected,
  onChange,
}: {
  data: AdminInsightsProblemsPage;
  refused?: boolean;
  selected?: string;
  onChange: (kind: string | null) => void;
}) {
  const t = useT();
  const keys = refused ? REFUSAL_KINDS : PROBLEM_KINDS;
  const kinds = Object.keys(keys);
  const highlightedSeries = selected
    ? kinds.flatMap((kind, index) =>
        (
          selected === "problems"
            ? kind === "failed_start" || kind === "heavy_buffering"
            : kind === selected
        )
          ? [index]
          : [],
      )
    : undefined;
  const series = Object.values(keys);
  const labels = series.map(({ label }) => t(label));
  const fields = series.map(({ field }) => field);
  const { buckets } = buildProblemTimeline(data, fields);
  const counts = fields.map((_, i) => buckets.reduce((sum, b) => sum + (b.segments[i] ?? 0), 0));
  const total = counts.reduce((sum, count) => sum + count, 0);
  const unit = t(
    refused
      ? "web.admin.tasks.detail.columns.attempts"
      : "web.admin.insights.devices.versions.sessionsColumn",
  );
  const title = t(
    refused
      ? "web.admin.insights.problems.refusedStarts"
      : "web.admin.insights.problems.recentProblems",
  );
  const dates = new Intl.DateTimeFormat(preferredDateLocale(), {
    day: "numeric",
    month: "short",
    year: "numeric",
    timeZone: "UTC",
  });
  const ranges = new Map(buckets.map(({ t, end }) => [t, dates.formatRange(t, end)]));
  const percentage = new Intl.NumberFormat(formatLocale(), {
    style: "percent",
    maximumFractionDigits: 1,
  });
  return (
    <>
      {total > 0 && (
        <div className="@container mb-3.5 space-y-2 pt-2 [--chart-1:var(--destructive-label)] [--chart-2:var(--warning-label)] [--chart-3:var(--color-indigo-300)]">
          <StackedColumnChart
            ariaLabel={title}
            height="clamp(126px, 13cqw, 172px)"
            histogram
            highlightedSeries={highlightedSeries}
            seriesLabels={labels}
            buckets={buckets}
            hideLegend
            formatTick={(time) => formatActivityBucketLabel(time, "day")}
            formatBucket={(time) => ranges.get(time) ?? dates.format(time)}
          />
          <div className="flex flex-col flex-wrap items-center justify-center gap-px @min-[730px]:flex-row @min-[940px]:gap-[clamp(8px,2.4cqw,38px)]">
            {kinds.map((kind, i) => (
              <button
                type="button"
                key={kind}
                aria-pressed={kind === selected}
                onClick={() => onChange(kind === selected ? null : kind)}
                className="hover:bg-muted/50 focus-visible:ring-ring aria-pressed:bg-muted aria-pressed:border-border flex min-h-8 w-full max-w-[274px] cursor-pointer items-center justify-between gap-2 rounded-lg border border-transparent px-2 py-1 text-start text-xs font-semibold focus-visible:ring-2 @min-[730px]:min-h-9 @min-[730px]:w-auto @min-[730px]:max-w-none @min-[940px]:gap-3 @min-[940px]:px-2.5"
              >
                <span className="flex items-center gap-2">
                  <span
                    className="size-[9px] shrink-0 rounded-[3px]"
                    style={{ backgroundColor: chartSeriesColor(i) }}
                  />
                  {labels[i]}
                </span>
                <span className="flex items-baseline gap-2 tabular-nums">
                  <span className="text-sm font-bold">{formatCount(counts[i] ?? 0)}</span>
                  <span className="text-muted-foreground font-medium">
                    {percentage.format((counts[i] ?? 0) / total)}
                  </span>
                </span>
              </button>
            ))}
          </div>
        </div>
      )}
      <div className="border-border mb-3 flex flex-wrap items-center justify-between gap-2 border-t pt-4">
        <span className="text-muted-foreground text-xs">
          {unit} <strong className="text-foreground ms-1 tabular-nums">{formatCount(total)}</strong>
        </span>
        <Select
          value={selected ?? "all"}
          onValueChange={(value) => onChange(value === "all" ? null : value)}
        >
          <SelectTrigger
            aria-label={t(
              refused
                ? "web.admin.insights.problems.column.kind"
                : "web.admin.insights.problems.column.problem",
            )}
            className="h-8 max-w-full min-w-[8.5rem] text-xs"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">{t("web.admin.diagnostics.filters.allTypes")}</SelectItem>
            {!refused && (
              <SelectItem value="problems">
                {t("web.admin.insights.problems.card.problems")}
              </SelectItem>
            )}
            {kinds.map((kind, i) => (
              <SelectItem key={kind} value={kind}>
                {labels[i]}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
    </>
  );
}
