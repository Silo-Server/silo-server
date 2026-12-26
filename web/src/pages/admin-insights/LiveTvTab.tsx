import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import { adminTvScope, captureAdminTvAuthority } from "@/api/v2/adminTv";
import {
  getAdminTvLiveInsights,
  listAdminTvLiveHistory,
  type AdminTvLiveHistoryEntry,
  type AdminTvLiveWindow,
} from "@/api/v2/adminTvLive";
import { BarList, type BarListItem } from "@/components/admin/dashboard/charts";
import { formatWatchTime } from "@/components/admin/dashboard/format";
import { formatHistoryDuration } from "@/pages/admin-history/historyFormat";
import { liveMethodText, liveReasonText } from "@/components/tv/livePlaybackText";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { adminKeys } from "@/hooks/queries/keys";
import { useT, type Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatDateTime } from "@/lib/datetime";
import { formatCount } from "@/lib/numberFormat";

import { formatInsightsCount, type InsightsFilterState } from "./insightsHelpers";
import { InsightKpiCard, InsightSectionError } from "./insightsShared";
import { liveFailureText, liveReasonLabel } from "./liveTvText";

/**
 * The page's window as the live history reads it: the range, its days and
 * the timezone, which the server resolves as it does for every Insights tab.
 * A custom range chosen the wrong way round is read between its two days.
 */
function liveWindowOf(filters: InsightsFilterState): AdminTvLiveWindow {
  const [from, to] =
    filters.fromDate <= filters.toDate
      ? [filters.fromDate, filters.toDate]
      : [filters.toDate, filters.fromDate];
  return {
    range: filters.range,
    tz: filters.tz,
    ...(filters.range === "custom" ? { from_date: from, to_date: to } : {}),
    ...(filters.userId ? { user_id: filters.userId } : {}),
  };
}

function counts(
  items: { code: string; value?: string; count: number }[],
  label: (code: string, value?: string) => string,
): BarListItem[] {
  return items.map((item) => ({
    id: item.value ? `${item.code}=${item.value}` : item.code,
    label: label(item.code, item.value),
    value: item.count,
  }));
}

function HistoryRow({ t, row }: { t: Translate; row: AdminTvLiveHistoryEntry }) {
  const programs = joinList(row.programs.map((p) => p.title).filter(Boolean));
  // Why it was changed, and why it failed when it did: a session that played
  // and then failed says both.
  const why = row.reasons.map((reason) => liveReasonText(t, reason));
  if (row.outcome === "failed") why.push(liveFailureText(t, row.refusal || row.end_reason));
  return (
    <tr className="border-border/60 border-t align-top">
      <td className="py-2 pe-3 text-[0.75rem] whitespace-nowrap tabular-nums">
        {formatDateTime(row.started_at)}
      </td>
      <td className="py-2 pe-3">
        <div className="flex items-center gap-2 text-[0.8125rem] font-medium">
          {/* The history keeps a channel's name, not its logo: its initials stand in. */}
          {row.channel_name ? (
            <ChannelBadge
              channel={{ name: row.channel_name }}
              size="sm"
              className="size-6 text-[0.5625rem]"
            />
          ) : null}
          <span dir="auto">
            {[row.channel_number, row.channel_name].filter(Boolean).join(" ") ||
              t("web.admin.tv.live.streams.unknownChannel")}
          </span>
        </div>
        <div className="text-muted-foreground text-[0.75rem]" dir="auto">
          {programs || t("web.admin.tv.live.activity.noProgram")}
        </div>
      </td>
      <td className="py-2 pe-3 text-[0.8125rem]" dir="auto">
        {row.profile_name}
        {row.client_name ? (
          <div className="text-muted-foreground text-[0.75rem]">{row.client_name}</div>
        ) : null}
      </td>
      <td className="py-2 pe-3 text-[0.8125rem] whitespace-nowrap tabular-nums">
        {formatHistoryDuration(row.watched_seconds, t)}
      </td>
      <td className="py-2 pe-3 text-[0.8125rem]">
        {row.play_method ? <div>{liveMethodText(t, row.play_method)}</div> : null}
        {row.outcome === "failed" ? (
          <div className="text-warning-label">{t("web.admin.insights.liveTv.failed")}</div>
        ) : null}
      </td>
      <td className="text-muted-foreground space-y-0.5 py-2 text-[0.75rem]">
        {why.map((text, i) => (
          <div key={i}>{text}</div>
        ))}
      </td>
    </tr>
  );
}

/**
 * Live TV in the page's window: how many sessions and how long, the
 * channels watched most, how the server played them and why it changed their
 * streams, why sessions failed, and the sessions themselves, newest first.
 * Library playback is on the other tabs; this is live channels only.
 */
export function LiveTvTab({ filters }: { filters: InsightsFilterState }) {
  const t = useT();
  const context = captureProfileRequestContext();
  const window = liveWindowOf(filters);
  const scope = adminTvScope(context);
  // Under the Insights key, so the page's Refresh reads them again; a preset
  // range ends at the server's now, so a refresh brings sessions since.
  const summary = useQuery({
    queryKey: [...adminKeys.insightsRoot(), "livetv", scope, "summary", window] as const,
    queryFn: ({ signal }) =>
      getAdminTvLiveInsights(window, context ?? captureAdminTvAuthority(), signal),
    enabled: context !== null,
    retry: false,
  });
  const history = useInfiniteQuery({
    queryKey: [...adminKeys.insightsRoot(), "livetv", scope, "history", window] as const,
    queryFn: ({ pageParam, signal }) =>
      listAdminTvLiveHistory(
        { ...window, cursor: pageParam || undefined, limit: 25 },
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    initialPageParam: "",
    getNextPageParam: (last) =>
      last.page?.has_more ? (last.page.next_cursor ?? undefined) : undefined,
    enabled: context !== null,
    retry: false,
  });

  if (summary.error) {
    return <InsightSectionError error={summary.error} onRetry={() => void summary.refetch()} />;
  }
  if (summary.isPending) return <p role="status">{t("common.loading")}</p>;
  const data = summary.data;
  const rows = history.data?.pages.flatMap((page) => page.items) ?? [];

  return (
    <div className="space-y-5" data-testid="live-tv-insights">
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <InsightKpiCard
          label={t("web.admin.insights.liveTv.kpi.sessions")}
          value={formatCount(data.sessions)}
        />
        <InsightKpiCard
          label={t("web.admin.insights.activity.kpi.watchTime")}
          value={formatWatchTime(data.watched_seconds)}
        />
        <InsightKpiCard
          label={t("web.admin.insights.liveTv.kpi.viewers")}
          value={formatCount(data.viewers)}
          accent="info"
        />
        <InsightKpiCard
          label={t("web.admin.insights.liveTv.kpi.failed")}
          value={formatCount(data.failed)}
          accent={data.failed > 0 ? "warning" : "default"}
        />
      </div>

      <div className="grid grid-cols-1 gap-5 xl:grid-cols-2">
        <Card className="surface-panel rounded-2xl border-0">
          <CardHeader>
            <CardTitle className="text-sm font-bold">
              {t("web.admin.insights.liveTv.topChannels")}
            </CardTitle>
          </CardHeader>
          <CardContent>
            <BarList
              items={data.top_channels.map((c) => ({
                id: c.channel_id,
                label:
                  [c.channel_number, c.channel_name].filter(Boolean).join(" ") ||
                  t("web.admin.tv.live.streams.unknownChannel"),
                value: c.watched_seconds,
                secondary: formatInsightsCount(t, "web.admin.insights.sessionCount", c.sessions),
              }))}
              formatValue={(seconds) => formatWatchTime(seconds)}
              emptyLabel={t("web.admin.insights.liveTv.empty")}
            />
          </CardContent>
        </Card>
        <Card className="surface-panel rounded-2xl border-0">
          <CardHeader>
            <CardTitle className="text-sm font-bold">
              {t("web.admin.insights.liveTv.methods")}
            </CardTitle>
          </CardHeader>
          <CardContent>
            <BarList
              items={counts(data.play_methods, (code) => liveMethodText(t, code))}
              seriesIndex={1}
              formatValue={(n) => formatInsightsCount(t, "web.admin.insights.sessionCount", n)}
              emptyLabel={t("web.admin.insights.liveTv.empty")}
            />
          </CardContent>
        </Card>
        <Card className="surface-panel rounded-2xl border-0">
          <CardHeader>
            <CardTitle className="text-sm font-bold">
              {t("web.admin.insights.liveTv.reasons")}
            </CardTitle>
          </CardHeader>
          <CardContent>
            <BarList
              items={counts(data.transcode_reasons, (code, value) =>
                liveReasonLabel(t, code, value),
              )}
              seriesIndex={2}
              formatValue={(n) => formatInsightsCount(t, "web.admin.insights.sessionCount", n)}
              emptyLabel={t("web.admin.insights.liveTv.noReasons")}
            />
          </CardContent>
        </Card>
        <Card className="surface-panel rounded-2xl border-0">
          <CardHeader>
            <CardTitle className="text-sm font-bold">
              {t("web.admin.insights.liveTv.failures")}
            </CardTitle>
          </CardHeader>
          <CardContent>
            <BarList
              items={counts(data.failures, (code) => liveFailureText(t, code))}
              seriesIndex={3}
              formatValue={(n) => formatInsightsCount(t, "web.admin.insights.sessionCount", n)}
              emptyLabel={t("web.admin.insights.liveTv.noFailures")}
            />
          </CardContent>
        </Card>
      </div>

      <Card className="surface-panel rounded-2xl border-0">
        <CardHeader>
          <CardTitle className="text-sm font-bold">
            {t("web.admin.insights.liveTv.recent")}
          </CardTitle>
        </CardHeader>
        <CardContent className="overflow-x-auto">
          {rows.length === 0 && !history.isSuccess ? null : rows.length === 0 ? (
            <p className="text-muted-foreground py-4 text-center text-sm">
              {t("web.admin.insights.liveTv.empty")}
            </p>
          ) : (
            <table className="w-full text-start">
              <thead>
                <tr className="text-muted-foreground text-[0.6875rem] font-medium">
                  <th className="pe-3 pb-1 text-start">
                    {t("web.admin.insights.liveTv.col.started")}
                  </th>
                  <th className="pe-3 pb-1 text-start">
                    {t("web.admin.insights.liveTv.col.channel")}
                  </th>
                  <th className="pe-3 pb-1 text-start">
                    {t("web.admin.insights.liveTv.col.viewer")}
                  </th>
                  <th className="pe-3 pb-1 text-start">
                    {t("web.admin.insights.activity.kpi.watchTime")}
                  </th>
                  <th className="pe-3 pb-1 text-start">{t("web.player.info.playMethod")}</th>
                  <th className="pb-1 text-start">{t("web.tv.live.info.why")}</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((row) => (
                  <HistoryRow key={row.session_id} t={t} row={row} />
                ))}
              </tbody>
            </table>
          )}
          {history.error ? (
            <InsightSectionError
              error={history.error}
              onRetry={() =>
                void (history.isFetchNextPageError ? history.fetchNextPage() : history.refetch())
              }
            />
          ) : history.hasNextPage ? (
            <div className="mt-3 flex justify-center">
              <Button
                variant="outline"
                size="sm"
                disabled={history.isFetchingNextPage}
                onClick={() => void history.fetchNextPage()}
              >
                {t("web.admin.insights.liveTv.more")}
              </Button>
            </div>
          ) : null}
        </CardContent>
      </Card>
    </div>
  );
}
