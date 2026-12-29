import { useMemo, useState } from "react";

import {
  ChartEmptyState,
  LineChart,
  chartSeriesColor,
  type LineChartPoint,
  type LineChartStack,
} from "@/components/admin/dashboard/charts";
import { formatWatchTime } from "@/components/admin/dashboard/format";
import { WidgetViewToggle } from "@/components/admin/dashboard/WidgetViewToggle";
import { MAX_NAMED_BANDS, OTHER_COLOR } from "@/components/admin/dashboard/widgets/egressBands";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { type AdminInsightsAI, useAdminInsightsAI } from "@/hooks/queries/admin/insights";
import { useT } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import type { MessageKey } from "@/locales/keys";

import {
  buildDailyUtcGrid,
  buildInsightsWindowQueryParams,
  formatRatePercentNumber,
  formatShortCalendarDate,
  type InsightsFilterState,
  insightRefreshProps,
} from "./insightsHelpers";
import {
  InsightKpiCard,
  InsightNoticeBanner,
  InsightSectionError,
  ShareBar,
} from "./insightsShared";

type AIModel = AdminInsightsAI["models"][number];
type AIPoint = AdminInsightsAI["points"][number];
type AIFeature = AdminInsightsAI["features"][number]["feature"];
type SplitBy = "model" | "feature";
type Direction = "total" | "input" | "output";

const EM_DASH = "—";
/** Provider types that run on the administrator's own hardware. */
const LOCAL_PROVIDER_TYPES = new Set(["ollama", "whisper"]);

const FEATURE_LABELS: Record<AIFeature, MessageKey> = {
  subtitle_translation: "web.admin.insights.ai.feature.subtitleTranslation",
  metadata_translation: "web.admin.insights.ai.feature.metadataTranslation",
  transcription: "web.admin.insights.ai.feature.transcription",
  embeddings: "web.admin.insights.ai.feature.embeddings",
  dialogue_recap: "web.admin.insights.ai.feature.dialogueRecap",
  dialogue_ask: "web.admin.insights.ai.feature.dialogueAsk",
  other: "web.admin.insights.ai.feature.unattributed",
};

/** A feature this build doesn't know yet (added by a newer server) reads as unattributed. */
function featureLabelKey(feature: AIFeature): MessageKey {
  return FEATURE_LABELS[feature] ?? FEATURE_LABELS.other;
}

const DIRECTION_LABELS: Record<Direction, MessageKey> = {
  total: "web.admin.insights.ai.chart.total",
  input: "web.admin.insights.ai.chart.input",
  output: "web.admin.insights.ai.chart.output",
};

const SPLIT_LABELS: Record<SplitBy, MessageKey> = {
  model: "web.admin.insights.ai.chart.byModel",
  feature: "web.admin.insights.ai.chart.byFeature",
};

const tokenFormatters = new Map<string, Intl.NumberFormat>();

function formatTokens(n: number): string {
  const locale = formatLocale();
  let formatter = tokenFormatters.get(locale ?? "");
  if (!formatter) {
    formatter = new Intl.NumberFormat(locale, { notation: "compact", maximumFractionDigits: 1 });
    tokenFormatters.set(locale ?? "", formatter);
  }
  return formatter.format(n);
}

function formatCount(n: number): string {
  return n.toLocaleString(formatLocale());
}

/** The last UTC day a report covers: `to` is now, or a custom window's exclusive end. */
function lastReportDay(to: string): string {
  return new Date(Date.parse(to) - 1).toISOString().slice(0, 10);
}

/** Speech models report audio and no tokens; they stay out of token charts and shares. */
function isAudioOnly(u: { total_tokens: number; audio_seconds: number }): boolean {
  return u.total_tokens === 0 && u.audio_seconds > 0;
}

function ProviderBadges({ model }: { model: AIModel }) {
  const t = useT();
  return (
    <>
      <Badge variant="outline" className="text-[0.625rem]">
        {model.provider_name || t("web.admin.insights.ai.models.removedProvider")}
      </Badge>
      {LOCAL_PROVIDER_TYPES.has(model.provider_type) ? (
        <Badge variant="secondary" className="text-[0.625rem]">
          {t("web.admin.insights.ai.models.local")}
        </Badge>
      ) : null}
    </>
  );
}

export function AiUsageTab({ filters }: { filters: InsightsFilterState }) {
  const t = useT();
  const [splitBy, setSplitBy] = useState<SplitBy>("model");
  const [direction, setDirection] = useState<Direction>("total");

  const queryParams = useMemo(
    () => buildInsightsWindowQueryParams(filters, { omitLibrary: true, omitUser: true }),
    [filters],
  );
  const query = useAdminInsightsAI(queryParams, { keepPrevious: true });
  const data = query.data;

  const chart = useMemo(() => {
    if (!data || data.points.length === 0) {
      return null;
    }
    const since = data.tracking_since ?? "";
    const windowStart = data.from.slice(0, 10);
    const first = since > windowStart ? since : windowStart;
    const grid = buildDailyUtcGrid(first, lastReportDay(data.to));
    const byDate = new Map(data.points.map((p) => [p.date, p]));
    const makePoints = (pick: (p: AIPoint) => number): LineChartPoint[] =>
      grid.map((day) => {
        const p = byDate.get(day);
        return { t: Date.parse(`${day}T12:00:00Z`), value: p ? pick(p) : 0 };
      });

    if (direction !== "total") {
      return {
        points: makePoints((p) => (direction === "input" ? p.input_tokens : p.output_tokens)),
        stacks: undefined,
        start: first,
      };
    }

    const series =
      splitBy === "model"
        ? data.models
            .filter((m) => m.total_tokens > 0)
            .map((m) => ({
              key: m.key,
              label: m.model,
              pick: (p: AIPoint) => p.tokens_by_model[m.key] ?? 0,
            }))
        : data.features
            .filter((f) => f.total_tokens > 0)
            .map((f) => ({
              key: f.feature,
              label: t(featureLabelKey(f.feature)),
              pick: (p: AIPoint) => p.tokens_by_feature[f.feature] ?? 0,
            }));
    const named = series.slice(0, MAX_NAMED_BANDS);
    const stacks: LineChartStack[] = named.map((s, i) => ({
      key: s.key,
      label: s.label,
      color: chartSeriesColor(i),
      points: makePoints(s.pick),
    }));
    if (series.length > named.length) {
      const otherPoints = makePoints((p) =>
        Math.max(
          p.input_tokens + p.output_tokens - named.reduce((sum, s) => sum + s.pick(p), 0),
          0,
        ),
      );
      stacks.unshift({
        // Not "other": that is a feature's own key in the By feature view.
        key: "overflow",
        label: t("web.admin.dashboard.widgets.egress.otherBand"),
        color: OTHER_COLOR,
        points: otherPoints,
      });
    }
    return {
      points: makePoints((p) => p.input_tokens + p.output_tokens),
      stacks: stacks.length > 0 ? stacks : undefined,
      start: first,
    };
  }, [data, direction, splitBy, t]);

  if (query.isLoading) {
    return (
      <div className="space-y-5">
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
          {Array.from({ length: 4 }).map((_, i) => (
            <Skeleton key={i} className="h-24 rounded-2xl" />
          ))}
        </div>
        <Skeleton className="h-72 rounded-2xl" />
      </div>
    );
  }

  if (query.error || !data) {
    return (
      <InsightSectionError
        error={query.error}
        onRetry={() => {
          void query.refetch();
        }}
      />
    );
  }

  const showTrackingBanner =
    data.tracking_since !== null && Date.parse(data.from) < Date.parse(data.tracking_since);
  const trackingBanner = showTrackingBanner ? (
    <InsightNoticeBanner
      message={t("web.admin.insights.ai.trackingSince", {
        since: formatShortCalendarDate(data.tracking_since),
      })}
    />
  ) : null;

  if (data.summary.requests === 0) {
    return (
      <div className="space-y-5">
        {trackingBanner}
        <Card className="surface-panel rounded-2xl border-0">
          <CardContent className="py-10">
            <ChartEmptyState message={t("web.admin.insights.ai.empty")} />
          </CardContent>
        </Card>
      </div>
    );
  }

  const { summary } = data;
  const days = chart ? chart.points.length : 0;
  const topModel = data.models.find((m) => m.total_tokens > 0);
  const tokenShare = (tokens: number) =>
    summary.total_tokens > 0 ? tokens / summary.total_tokens : 0;

  return (
    <div {...insightRefreshProps(query.isPlaceholderData, "space-y-5")}>
      {trackingBanner}

      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <InsightKpiCard
          label={t("web.admin.insights.ai.kpi.totalTokens")}
          value={formatTokens(summary.total_tokens)}
          subtext={t("web.admin.insights.ai.kpi.tokenSplit", {
            input: formatTokens(summary.input_tokens),
            output: formatTokens(summary.output_tokens),
          })}
        />
        <InsightKpiCard
          label={t("web.admin.insights.ai.kpi.requests")}
          value={formatCount(summary.requests)}
          subtext={t("web.admin.insights.ai.kpi.requestsPerDay", {
            count: formatCount(Math.round(summary.requests / Math.max(days, 1))),
          })}
          accent="info"
        />
        <InsightKpiCard
          label={t("web.admin.insights.ai.kpi.audio")}
          value={summary.audio_seconds > 0 ? formatWatchTime(summary.audio_seconds) : EM_DASH}
          subtext={t("web.admin.insights.ai.kpi.audioDetail")}
        />
        <InsightKpiCard
          label={t("web.admin.insights.ai.kpi.topModel")}
          value={topModel?.model ?? EM_DASH}
          subtext={
            topModel
              ? t("web.admin.insights.ai.kpi.topModelDetail", {
                  share: t("web.admin.insights.percent", {
                    value: formatRatePercentNumber(tokenShare(topModel.total_tokens)),
                  }),
                  provider:
                    topModel.provider_name || t("web.admin.insights.ai.models.removedProvider"),
                })
              : EM_DASH
          }
        />
      </div>

      <Card className="surface-panel rounded-2xl border-0">
        <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-2 space-y-0">
          <div className="space-y-0.5">
            <CardTitle className="text-sm font-bold">
              {t("web.admin.insights.ai.chart.title")}
            </CardTitle>
            <p className="text-muted-foreground text-xs">
              {t("web.admin.insights.ai.chart.subtitle")}
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <WidgetViewToggle
              value={direction}
              options={(["total", "input", "output"] as const).map((value) => ({
                value,
                label: t(DIRECTION_LABELS[value]),
                ariaLabel: t(DIRECTION_LABELS[value]),
              }))}
              onChange={setDirection}
            />
            {direction === "total" ? (
              <WidgetViewToggle
                value={splitBy}
                options={(["model", "feature"] as const).map((value) => ({
                  value,
                  label: t(SPLIT_LABELS[value]),
                  ariaLabel: t(SPLIT_LABELS[value]),
                }))}
                onChange={setSplitBy}
              />
            ) : null}
          </div>
        </CardHeader>
        <CardContent>
          {!chart || summary.total_tokens === 0 ? (
            <ChartEmptyState message={t("web.admin.insights.ai.chart.empty")} />
          ) : (
            <LineChart
              height={220}
              points={chart.points}
              stacks={chart.stacks}
              seriesLabel={t(DIRECTION_LABELS[direction])}
              minTickStep={1}
              formatValue={(v) => t("web.admin.insights.ai.tokens", { value: formatTokens(v) })}
              formatTick={formatTokens}
              formatTimestamp={(ms) =>
                formatShortCalendarDate(new Date(ms).toISOString().slice(0, 10))
              }
              edgeLabels={{
                start: formatShortCalendarDate(chart.start),
                end: formatShortCalendarDate(lastReportDay(data.to)),
              }}
              ariaLabel={t("web.admin.insights.ai.chart.label")}
            />
          )}
        </CardContent>
      </Card>

      <Card className="surface-panel rounded-2xl border-0">
        <CardHeader>
          <CardTitle className="text-sm font-bold">
            {t("web.admin.insights.ai.models.title")}
          </CardTitle>
        </CardHeader>
        <CardContent>
          <>
            <div className="overflow-x-auto">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t("web.admin.insights.ai.column.model")}</TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.ai.column.requests")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.ai.column.input")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.ai.column.cached")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.ai.column.output")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.ai.column.total")}
                    </TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.insights.ai.column.share")}
                    </TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {data.models.map((m) => (
                    <TableRow key={m.key}>
                      <TableCell className="font-medium">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="font-mono text-xs">{m.model}</span>
                          <ProviderBadges model={m} />
                        </div>
                      </TableCell>
                      <TableCell className="text-end tabular-nums">
                        {formatCount(m.requests)}
                      </TableCell>
                      {isAudioOnly(m) ? (
                        <TableCell
                          colSpan={4}
                          className="text-muted-foreground text-end tabular-nums"
                        >
                          {t("web.admin.insights.ai.models.audio", {
                            duration: formatWatchTime(m.audio_seconds),
                          })}
                        </TableCell>
                      ) : (
                        <>
                          <TableCell className="text-end tabular-nums">
                            {formatTokens(m.input_tokens)}
                          </TableCell>
                          <TableCell className="text-muted-foreground text-end tabular-nums">
                            {m.cached_input_tokens > 0
                              ? formatTokens(m.cached_input_tokens)
                              : EM_DASH}
                          </TableCell>
                          <TableCell className="text-end tabular-nums">
                            {m.output_tokens > 0 ? formatTokens(m.output_tokens) : EM_DASH}
                          </TableCell>
                          <TableCell className="text-end font-semibold tabular-nums">
                            {formatTokens(m.total_tokens)}
                          </TableCell>
                        </>
                      )}
                      <TableCell className="text-end tabular-nums">
                        {isAudioOnly(m) ? EM_DASH : <ShareBar share={tokenShare(m.total_tokens)} />}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
            <p className="text-muted-foreground mt-3 text-xs">
              {t("web.admin.insights.ai.models.note")}
            </p>
          </>
        </CardContent>
      </Card>

      <Card className="surface-panel rounded-2xl border-0">
        <CardHeader>
          <CardTitle className="text-sm font-bold">
            {t("web.admin.insights.ai.features.title")}
          </CardTitle>
        </CardHeader>
        <CardContent>
          <div className="overflow-x-auto">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t("web.admin.insights.ai.column.feature")}</TableHead>
                  <TableHead>{t("web.admin.insights.ai.column.models")}</TableHead>
                  <TableHead className="text-end">
                    {t("web.admin.insights.ai.column.requests")}
                  </TableHead>
                  <TableHead className="text-end">
                    {t("web.admin.insights.ai.column.usage")}
                  </TableHead>
                  <TableHead className="text-end">
                    {t("web.admin.insights.ai.column.share")}
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {data.features.map((f) => (
                  <TableRow key={f.feature}>
                    <TableCell className="font-medium">{t(featureLabelKey(f.feature))}</TableCell>
                    <TableCell className="text-muted-foreground font-mono text-xs">
                      {f.models.join(", ")}
                    </TableCell>
                    <TableCell className="text-end tabular-nums">
                      {formatCount(f.requests)}
                    </TableCell>
                    <TableCell className="text-end font-semibold tabular-nums">
                      {isAudioOnly(f)
                        ? t("web.admin.insights.ai.features.audio", {
                            duration: formatWatchTime(f.audio_seconds),
                          })
                        : t("web.admin.insights.ai.tokens", {
                            value: formatTokens(f.total_tokens),
                          })}
                    </TableCell>
                    <TableCell className="text-end tabular-nums">
                      {isAudioOnly(f) ? EM_DASH : <ShareBar share={tokenShare(f.total_tokens)} />}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
