import { useMemo, useState } from "react";
import { Link } from "react-router";
import { ArrowUpRight } from "lucide-react";

import type { AdminSession } from "@/api/types";
import type { AdminUserPlay } from "@/api/v2/adminUserActivity";
import { TvOriginPill } from "@/components/admin/TvOriginPill";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  useAdminUserLiveSessions,
  useAdminUserProfileActivity,
  useAdminUserWatchHistory,
  useAdminUserWatchSummary,
} from "@/hooks/queries/admin/userActivity";
import { useT, type MessageKey, type Translate } from "@/i18n";
import { sessionProfileLabel } from "@/lib/adminSessionProfile";
import { cn } from "@/lib/utils";

import {
  episodeCode,
  formatPlayMethod,
  formatShortDate,
  playMethodBadgeClass,
  watchedFraction,
} from "../format";
import { DetailCard, ProgressBar } from "../ui";
import { formatLocale } from "@/lib/appLocale";
import { TOUCH_HIT_AREA, TOUCH_TARGETS } from "@/lib/touchTargets";

const ALL_PROFILES = "all";
const PERIODS: readonly { days: number; label: MessageKey }[] = [
  { days: 7, label: "web.admin.users.detail.activity.history.period.week" },
  { days: 30, label: "web.admin.users.detail.activity.history.period.month" },
  { days: 90, label: "web.admin.users.detail.activity.history.period.quarter" },
  { days: 365, label: "web.admin.users.detail.activity.history.period.year" },
];
const PAGE_SIZE = 25;

interface HistoryRow {
  key: string;
  live: boolean;
  itemId: string;
  title: string;
  code: string;
  profile: string;
  guest: boolean;
  method: string;
  watched: number;
  endedAt: string;
  origin?: "library" | "tv";
}

function playRow(t: Translate, play: AdminUserPlay): HistoryRow {
  const episode = episodeCode(play.season_number, play.episode_number);
  return {
    key: play.session_id,
    live: false,
    itemId: play.media_item_id,
    title:
      play.series_title ||
      play.media_title ||
      play.media_item_id ||
      t("web.admin.users.detail.common.unknownTitle"),
    code: play.series_title ? episode : "",
    profile: sessionProfileLabel(t, play),
    guest: play.watch_party_guest ?? false,
    method: play.play_method,
    watched: watchedFraction(play.end_position_seconds, play.duration_seconds, play.completed),
    endedAt: play.ended_at,
    origin: play.origin,
  };
}

function liveRow(t: Translate, session: AdminSession): HistoryRow {
  return {
    key: `live:${session.session_id}`,
    live: true,
    itemId: session.media_item_id ?? "",
    title:
      session.series_title ||
      session.media_title ||
      t("web.admin.users.detail.common.unknownTitle"),
    code: session.series_title ? episodeCode(session.season_number, session.episode_number) : "",
    profile: sessionProfileLabel(t, session),
    guest: session.watch_party_guest ?? false,
    method: session.effective_play_method || session.play_method,
    watched: watchedFraction(session.position_seconds, session.file_duration, false),
    endedAt: "",
    origin: session.origin,
  };
}

export function WatchHistoryCard({
  userId,
  summaryAvailable,
}: {
  userId: number;
  summaryAvailable: boolean;
}) {
  const t = useT();
  const [profileId, setProfileId] = useState<string>(ALL_PROFILES);
  const [days, setDays] = useState(30);
  const profileFilter = profileId === ALL_PROFILES ? undefined : profileId;

  const profiles = useAdminUserProfileActivity(userId);
  const history = useAdminUserWatchHistory({
    userId,
    profileId: profileFilter,
    days,
    pageSize: PAGE_SIZE,
  });
  const summary = useAdminUserWatchSummary(userId, {
    days,
    profileId: profileFilter,
    enabled: summaryAvailable,
  });
  const live = useAdminUserLiveSessions(userId);

  const rows = useMemo(() => {
    const liveRows = (live.data ?? [])
      .filter((session) => !profileFilter || session.profile_id === profileFilter)
      .map((session) => liveRow(t, session));
    return [...liveRows, ...(history.data ?? []).map((play) => playRow(t, play))];
  }, [t, live.data, history.data, profileFilter]);

  const period = PERIODS.find((p) => p.days === days) ?? PERIODS[1]!;
  const plays = summaryAvailable ? summary.data?.plays : undefined;
  const shown = rows.length;
  // The account's plays leave out its guests and what plays now. While pages are
  // left, how many guests are on them is unknown, and so is the total.
  const guestPlays = history.data?.filter((play) => play.watch_party_guest).length ?? 0;
  const total =
    plays === undefined || (guestPlays > 0 && history.hasNextPage)
      ? undefined
      : plays + guestPlays + (shown - (history.data?.length ?? 0));
  const historyLink =
    `/admin/history?user_id=${userId}` +
    (profileFilter ? `&profile_id=${encodeURIComponent(profileFilter)}` : "");
  // With no rows yet: loading text, the empty state, or nothing beside the error.
  const emptyMessage = history.isLoading
    ? t("web.admin.users.detail.activity.history.loading")
    : history.isError
      ? null
      : t("web.admin.users.detail.activity.history.empty");

  return (
    <DetailCard
      title={t("web.admin.users.detail.activity.history.title")}
      description={
        plays !== undefined
          ? t("web.admin.users.detail.activity.history.summary", {
              count: plays,
              count_text: plays.toLocaleString(formatLocale()),
              days: days,
            })
          : undefined
      }
      actions={
        <div className="flex flex-wrap items-center gap-2">
          <Select value={profileId} onValueChange={setProfileId}>
            <SelectTrigger
              size="sm"
              className="w-36"
              aria-label={t("web.admin.users.detail.common.profileFilter")}
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent className={TOUCH_TARGETS}>
              <SelectItem value={ALL_PROFILES}>
                {t("web.admin.users.detail.common.allProfiles")}
              </SelectItem>
              {(profiles.data ?? []).map((profile) => (
                <SelectItem key={profile.id} value={profile.id}>
                  {profile.name || profile.id}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Select value={String(days)} onValueChange={(value) => setDays(Number(value))}>
            <SelectTrigger
              size="sm"
              className="w-36"
              aria-label={t("web.admin.users.detail.activity.history.periodLabel")}
            >
              <SelectValue>{t(period.label)}</SelectValue>
            </SelectTrigger>
            <SelectContent className={TOUCH_TARGETS}>
              {PERIODS.map((option) => (
                <SelectItem key={option.days} value={String(option.days)}>
                  {t(option.label)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      }
      footer={
        <>
          <span className="text-muted-foreground me-auto text-xs">
            {total !== undefined
              ? t("web.admin.users.detail.activity.history.showingOf", {
                  shown: shown,
                  total: total,
                })
              : t("web.admin.users.detail.activity.history.showing", { shown: shown })}
          </span>
          <Button variant="ghost" size="sm" asChild>
            <Link to={historyLink}>
              {t("web.admin.users.detail.activity.history.openHistory")}
              <ArrowUpRight className="h-3 w-3" />
            </Link>
          </Button>
          {history.hasNextPage && (
            <Button
              variant="outline"
              size="sm"
              disabled={history.isFetchingNextPage}
              onClick={() => history.fetchNextPage()}
            >
              {t("web.admin.users.detail.common.loadMore")}
            </Button>
          )}
        </>
      }
    >
      {history.isError && (
        <div role="alert" className="flex items-center gap-3 px-5 py-4 text-sm">
          <span className="text-destructive">
            {t("web.admin.users.detail.activity.history.failed")}
          </span>
          <Button variant="outline" size="sm" onClick={() => history.refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      )}
      {rows.length > 0 ? (
        <div className="overflow-x-auto">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="ps-4 sm:ps-5">
                  {t("web.admin.users.detail.activity.history.column.title")}
                </TableHead>
                <TableHead className="hidden sm:table-cell">
                  {t("web.admin.users.detail.activity.history.column.profile")}
                </TableHead>
                <TableHead>{t("web.admin.users.detail.activity.history.column.method")}</TableHead>
                <TableHead className="hidden sm:table-cell">
                  {t("web.admin.users.detail.activity.history.column.watched")}
                </TableHead>
                <TableHead className="pe-4 sm:pe-5">
                  {t("web.admin.users.detail.activity.history.column.when")}
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {rows.map((row) => (
                <TableRow key={row.key} data-live={row.live ? "true" : undefined}>
                  <TableCell className="max-w-[18rem] ps-4 wrap-anywhere whitespace-normal sm:ps-5">
                    {row.itemId ? (
                      <Link
                        to={`/item/${encodeURIComponent(row.itemId)}`}
                        className={cn(
                          "hover:text-primary font-semibold transition-colors hover:underline",
                          TOUCH_HIT_AREA,
                        )}
                      >
                        {row.title}
                      </Link>
                    ) : (
                      <span className="font-semibold">{row.title}</span>
                    )}
                    {row.code ? (
                      <span className="text-muted-foreground ms-1.5 text-xs">{row.code}</span>
                    ) : null}
                    <TvOriginPill origin={row.origin} className="ms-1.5 align-middle" />
                    {/* Phones have no profile column. */}
                    {row.guest ? (
                      <span dir="auto" className="text-muted-foreground block text-xs sm:hidden">
                        {row.profile}
                      </span>
                    ) : null}
                  </TableCell>
                  <TableCell dir="auto" className="hidden sm:table-cell">
                    {row.profile}
                  </TableCell>
                  <TableCell>
                    <Badge
                      variant="outline"
                      className={cn("rounded-full", playMethodBadgeClass(row.method))}
                    >
                      {formatPlayMethod(row.method)}
                    </Badge>
                  </TableCell>
                  <TableCell className="hidden sm:table-cell">
                    <ProgressBar value={row.watched} className="w-24" />
                  </TableCell>
                  <TableCell className="text-muted-foreground pe-4 sm:pe-5">
                    {row.live ? (
                      <span className="text-foreground inline-flex items-center gap-1.5">
                        <span aria-hidden className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
                        {t("web.admin.users.detail.activity.history.now")}
                      </span>
                    ) : (
                      formatShortDate(row.endedAt)
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      ) : (
        emptyMessage && (
          <p className="text-muted-foreground px-5 py-8 text-center text-sm">{emptyMessage}</p>
        )
      )}
    </DetailCard>
  );
}
