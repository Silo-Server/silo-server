import { useMemo, useState, type ReactNode } from "react";

import { formatDataTotal } from "@/components/admin/dashboard/format";
import { WidgetViewToggle } from "@/components/admin/dashboard/WidgetViewToggle";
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
import {
  useAdminInsightsDownloads,
  type AdminInsightsDownload,
} from "@/hooks/queries/admin/insights";
import { useT, type Translate } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import type { MessageKey } from "@/locales/keys";

import { LoadMoreButton } from "../admin-downloads/controls";
import { formatHistoryDuration } from "../admin-history/historyFormat";
import {
  buildInsightsWindowQueryParams,
  formatInsightsCount,
  formatShortTimestampInTz,
  insightRefreshProps,
  type InsightsFilterState,
} from "./insightsHelpers";
import { InsightNoticeBanner, InsightSectionError } from "./insightsShared";

type DownloadsView = "all" | "active" | "playbackSpeed";

const EM_DASH = "—";
const D = "web.admin.insights.downloads";

const VIEWS: Record<DownloadsView, MessageKey> = {
  all: `${D}.view.all`,
  active: `${D}.view.active`,
  playbackSpeed: `${D}.view.playbackSpeed`,
};

const KINDS: Record<string, MessageKey> = {
  direct_download: `${D}.kind.direct_download`,
  managed_download: `${D}.kind.managed_download`,
  jellyfin_download: `${D}.kind.jellyfin_download`,
  proxy_download: `${D}.kind.proxy_download`,
};

function kindLabel(t: Translate, kind: string): string {
  return t((Object.hasOwn(KINDS, kind) ? KINDS[kind] : undefined) ?? `${D}.kind.otherRequest`);
}

function paceText(t: Translate, pace: number | null): string {
  if (pace == null) return EM_DASH;
  return t(`${D}.pace`, {
    pace: pace.toLocaleString(formatLocale(), { maximumFractionDigits: pace < 10 ? 1 : 0 }),
  });
}

/** A cell's main value over smaller details; empty details are left out. */
function StackedCell({
  main,
  details,
  className,
}: {
  main: string;
  details: readonly ReactNode[];
  className?: string;
}) {
  return (
    <div className={className}>
      <div className="bidi-text truncate font-medium" dir="auto" title={main}>
        {main}
      </div>
      {details.filter(Boolean).map((detail, index) => (
        <div
          key={index}
          className="text-muted-foreground bidi-text mt-0.5 truncate text-[0.6875rem]"
          dir="auto"
          title={typeof detail === "string" ? detail : undefined}
        >
          {detail}
        </div>
      ))}
    </div>
  );
}

function DownloadRow({ row, tz }: { row: AdminInsightsDownload; tz: string }) {
  const t = useT();
  const title =
    row.series_title ||
    row.media_title ||
    t("web.common.activity.title.file", { id: row.media_file_id });
  const seconds = row.last_byte_at
    ? (Date.parse(row.last_byte_at) - Date.parse(row.started_at)) / 1000
    : null;
  return (
    <TableRow>
      <TableCell className="text-xs whitespace-nowrap tabular-nums">
        <div>{formatShortTimestampInTz(row.started_at, tz)}</div>
        <div className="text-muted-foreground mt-0.5 text-[0.6875rem]">
          {row.active ? (
            <Badge variant="outline" className="text-[0.625rem]">
              {t(`${D}.active`)}
            </Badge>
          ) : (
            formatHistoryDuration(seconds, t)
          )}
        </div>
      </TableCell>
      <TableCell>
        <StackedCell
          className="max-w-[16rem]"
          main={title}
          details={[row.series_title && row.media_title, kindLabel(t, row.kind)]}
        />
      </TableCell>
      <TableCell>
        <StackedCell
          className="max-w-[12rem]"
          main={row.username || EM_DASH}
          details={[row.client_ip]}
        />
      </TableCell>
      <TableCell>
        <StackedCell
          className="max-w-[14rem]"
          main={row.client_name || row.user_agent || t(`${D}.unknownApp`)}
          details={[row.client_name && row.client_version, row.client_name && row.user_agent]}
        />
      </TableCell>
      <TableCell className="text-xs whitespace-nowrap tabular-nums">
        <div>
          {row.file_size
            ? t(`${D}.sentOfSize`, {
                sent: formatDataTotal(row.bytes_sent),
                size: formatDataTotal(row.file_size),
              })
            : formatDataTotal(row.bytes_sent)}
        </div>
        <div className="text-muted-foreground mt-0.5 text-[0.6875rem]">
          {formatInsightsCount(t, `${D}.requests`, row.request_count)}
        </div>
      </TableCell>
      <TableCell className="text-xs whitespace-nowrap tabular-nums">
        <div>{paceText(t, row.playback_pace)}</div>
        {row.at_playback_speed ? (
          <Badge
            variant="outline"
            className="bg-warning/10 text-warning-label border-warning/25 mt-1 text-[0.625rem]"
          >
            {t(`${D}.atPlaybackSpeed`)}
          </Badge>
        ) : null}
      </TableCell>
    </TableRow>
  );
}

/**
 * Every file the server sent outside a playback session. An app that streams
 * through the download feature shows here, sent about as fast as it plays.
 */
export function DownloadsTab({ filters }: { filters: InsightsFilterState }) {
  const t = useT();
  const [view, setView] = useState<DownloadsView>("all");
  const params = useMemo(
    () => ({
      ...buildInsightsWindowQueryParams(filters, { omitLibrary: true }),
      ...(view === "active" ? { active: true } : {}),
      ...(view === "playbackSpeed" ? { at_playback_speed: true } : {}),
    }),
    [filters, view],
  );
  const query = useAdminInsightsDownloads(params);
  const rows = query.data?.pages.flatMap((page) => page.items) ?? [];
  const filtered = view !== "all" || filters.userId !== undefined;

  return (
    <Card className="surface-panel rounded-2xl border-0">
      <CardHeader className="flex flex-row flex-wrap items-start justify-between gap-2 space-y-0">
        <div className="space-y-0.5">
          <CardTitle className="text-sm font-bold">{t(`${D}.title`)}</CardTitle>
          <p className="text-muted-foreground text-xs">{t(`${D}.subtitle`)}</p>
        </div>
        <div role="group" aria-label={t(`${D}.view.label`)}>
          <WidgetViewToggle
            value={view}
            options={(Object.keys(VIEWS) as DownloadsView[]).map((value) => ({
              value,
              label: t(VIEWS[value]),
              ariaLabel: t(VIEWS[value]),
            }))}
            onChange={setView}
          />
        </div>
      </CardHeader>
      <CardContent className="space-y-4">
        {view === "playbackSpeed" ? (
          <InsightNoticeBanner message={t(`${D}.playbackSpeedNote`)} />
        ) : null}
        {query.isLoading || (query.isPlaceholderData && rows.length === 0) ? (
          <div className="space-y-3">
            {Array.from({ length: 5 }).map((_, i) => (
              <Skeleton key={i} className="h-12 w-full rounded-lg" />
            ))}
          </div>
        ) : query.error && rows.length === 0 ? (
          <InsightSectionError
            error={query.error}
            onRetry={() => {
              void query.refetch();
            }}
          />
        ) : rows.length === 0 ? (
          <div className="text-muted-foreground py-10 text-center text-sm">
            {t(filtered ? `${D}.emptyFiltered` : `${D}.empty`)}
          </div>
        ) : (
          <div {...insightRefreshProps(query.isPlaceholderData, "overflow-x-auto")}>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t(`${D}.column.started`)}</TableHead>
                  <TableHead>{t(`${D}.column.file`)}</TableHead>
                  <TableHead>{t(`${D}.column.account`)}</TableHead>
                  <TableHead>{t(`${D}.column.app`)}</TableHead>
                  <TableHead>{t(`${D}.column.sent`)}</TableHead>
                  <TableHead>{t(`${D}.column.speed`)}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((row) => (
                  <DownloadRow key={row.id} row={row} tz={filters.tz} />
                ))}
              </TableBody>
            </Table>
          </div>
        )}
        {query.error && rows.length > 0 ? (
          <InsightSectionError
            error={query.error}
            onRetry={() => {
              void (query.isFetchNextPageError ? query.fetchNextPage() : query.refetch());
            }}
          />
        ) : (
          <LoadMoreButton query={query} />
        )}
      </CardContent>
    </Card>
  );
}
