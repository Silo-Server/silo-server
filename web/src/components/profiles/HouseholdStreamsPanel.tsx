import { Link } from "react-router";
import { Loader, Pause, Play, Radio } from "lucide-react";

import type { AdminSession } from "@/api/types";
import { Badge } from "@/components/ui/badge";
import { JellyfinSessionPill } from "@/components/JellyfinSessionPill";
import { Skeleton } from "@/components/ui/skeleton";
import { useHouseholdSessions } from "@/hooks/queries/profiles";
import {
  activityMethodMeta,
  classifyActivityMethod,
  formatSessionBitrate,
  getSessionClientLabel,
  getPlaybackSessionSubtitle,
  getPlaybackSessionTitle,
} from "@/pages/adminActivityPresentation";
import { buildWatchHref, createWatchRouteRequest } from "@/pages/watchRouteHelpers";
import { useT, type Translate } from "@/i18n";

function formatElapsed(t: Translate, startedAt: string): string {
  const started = new Date(startedAt).getTime();
  if (Number.isNaN(started)) {
    return "";
  }
  const minutes = Math.max(0, Math.floor((Date.now() - started) / 60_000));
  if (minutes < 60) {
    return t("web.profiles.streams.elapsedMinutes", { minutes: minutes });
  }
  const hours = Math.floor(minutes / 60);
  const remainder = minutes % 60;
  return remainder > 0
    ? t("web.profiles.streams.elapsedHoursMinutes", {
        hours: hours,
        minutes: remainder,
      })
    : t("web.profiles.streams.elapsedHours", { hours: hours });
}

function streamMeta(t: Translate, session: AdminSession): string {
  return [
    formatElapsed(t, session.started_at),
    getSessionClientLabel(session),
    session.client_ip,
    session.node_display_name,
  ]
    .filter(Boolean)
    .join(" · ");
}

function StreamRow({ session }: { session: AdminSession }) {
  const t = useT();
  const title = getPlaybackSessionTitle(session);
  const subtitle = getPlaybackSessionSubtitle(session);
  const profileLabel = session.profile_name?.trim() || t("web.profiles.streams.profileFallback");
  const methodMeta = activityMethodMeta(classifyActivityMethod(session));
  const bitrate = formatSessionBitrate(session.stream_bitrate_kbps);
  const watchHref =
    session.media_item_id && session.media_file_id
      ? buildWatchHref(
          createWatchRouteRequest({
            contentId: session.media_item_id,
            fileId: session.media_file_id,
          }),
        )
      : null;

  return (
    <div className="border-border flex gap-3 rounded-md border px-3 py-3 sm:px-4">
      <div className="bg-muted h-14 w-10 shrink-0 overflow-hidden rounded">
        {session.poster_url ? (
          <img src={session.poster_url} alt="" className="h-full w-full object-cover" />
        ) : null}
      </div>

      <div className="min-w-0 flex-1 space-y-1.5">
        <div className="flex flex-wrap items-center gap-2">
          <Badge variant="outline">{profileLabel}</Badge>
          <Badge variant="outline" className="gap-1">
            {session.is_paused ? <Pause className="h-3 w-3" /> : <Play className="h-3 w-3" />}
            {session.is_paused
              ? t("web.profiles.streams.paused")
              : t("web.profiles.streams.playing")}
          </Badge>
          <span className={`inline-flex h-2 w-2 rounded-full ${methodMeta.swatchClass}`} />
          <span className="text-muted-foreground text-xs">
            {methodMeta.label}
            {bitrate ? (
              <>
                {" · "}
                <bdi>{bitrate}</bdi>
              </>
            ) : null}
          </span>
          <JellyfinSessionPill session={session} />
        </div>

        <div className="min-w-0">
          {watchHref ? (
            <Link to={watchHref} className="truncate text-sm font-semibold hover:underline">
              {title}
            </Link>
          ) : (
            <p className="truncate text-sm font-semibold">{title}</p>
          )}
          {subtitle ? <p className="text-muted-foreground truncate text-xs">{subtitle}</p> : null}
        </div>

        <p className="text-muted-foreground text-xs">{streamMeta(t, session)}</p>
      </div>
    </div>
  );
}

export function HouseholdStreamsPanel() {
  const t = useT();
  const { data: sessions = [], isLoading, isFetching } = useHouseholdSessions();

  return (
    <section className="surface-panel space-y-3 rounded-md border px-4 py-4 shadow-none sm:px-5">
      <div className="flex items-start justify-between gap-3">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <h3 className="text-sm font-semibold">{t("web.profiles.streams.heading")}</h3>
            {sessions.length > 0 ? (
              <span className="live-badge flex items-center gap-1">
                <Radio className="h-3 w-3" />
                {t("web.profiles.streams.live", {
                  count: sessions.length,
                  count_text: sessions.length,
                })}
              </span>
            ) : null}
          </div>
          <p className="text-muted-foreground text-sm">{t("web.profiles.streams.hint")}</p>
        </div>
        {isFetching && !isLoading ? (
          <Loader className="text-muted-foreground h-4 w-4 animate-spin" />
        ) : null}
      </div>

      {isLoading ? (
        <div className="space-y-2">
          <Skeleton className="h-20 w-full rounded-md" />
          <Skeleton className="h-20 w-full rounded-md" />
        </div>
      ) : sessions.length === 0 ? (
        <p className="text-muted-foreground text-sm">{t("web.profiles.streams.empty")}</p>
      ) : (
        <div className="space-y-2">
          {sessions.map((session) => (
            <StreamRow key={session.session_id} session={session} />
          ))}
        </div>
      )}
    </section>
  );
}
