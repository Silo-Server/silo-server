import { Link } from "react-router";

import type { AdminUser } from "@/api/types";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminUserWatchHistory } from "@/hooks/queries/admin/userActivity";
import { useT } from "@/i18n";
import { sessionProfileLabel } from "@/lib/adminSessionProfile";

import { formatDayTime, formatPlayMethod, watchedFraction } from "../format";
import { userDetailTabSearch } from "../userDetailTabs";
import { DetailCard, ListRow } from "../ui";
import { playRowTitle } from "./playRowTitle";

/** The account's last four finished plays in the past 30 days. */
export function RecentlyWatchedCard({ user }: { user: AdminUser }) {
  const t = useT();
  const history = useAdminUserWatchHistory({ userId: user.id, days: 30, pageSize: 4 });
  const plays = history.data?.slice(0, 4);

  return (
    <DetailCard
      title={t("web.admin.users.detail.overview.recent.title")}
      actions={
        <Button asChild variant="ghost" size="xs">
          <Link to={userDetailTabSearch("activity")}>
            {t("web.admin.users.detail.overview.recent.allActivity")}
          </Link>
        </Button>
      }
    >
      {history.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 px-4 py-4 text-sm sm:px-5">
          {t("web.admin.users.detail.overview.recent.failed")}
          <Button type="button" variant="outline" size="sm" onClick={() => history.refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      ) : !plays ? (
        <div className="space-y-3 px-4 py-4 sm:px-5">
          <Skeleton className="h-9 w-full" />
          <Skeleton className="h-9 w-full" />
        </div>
      ) : plays.length === 0 ? (
        <p className="text-muted-foreground px-4 py-6 text-center text-sm sm:px-5">
          {t("web.admin.users.detail.overview.recent.empty")}
        </p>
      ) : (
        plays.map((play) => {
          const progress = play.completed
            ? t("web.admin.users.detail.overview.recent.finished")
            : t("web.admin.users.detail.common.percent", {
                percent: Math.round(
                  watchedFraction(play.end_position_seconds, play.duration_seconds, false) * 100,
                ),
              });
          return (
            <ListRow
              key={play.session_id}
              {...playRowTitle(t, play)}
              meta={[
                play.watch_party_guest ? sessionProfileLabel(t, play) : play.profile_name,
                formatPlayMethod(play.play_method),
                progress,
              ]
                .filter(Boolean)
                .join(" · ")}
              trailing={formatDayTime(play.ended_at)}
            />
          );
        })
      )}
    </DetailCard>
  );
}
