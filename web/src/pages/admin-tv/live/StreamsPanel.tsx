import { useQueries } from "@tanstack/react-query";
import { useRef, useState } from "react";
import { Link } from "react-router";

import { getAdminTvChannel } from "@/api/v2/adminTv";
import { stopAdminTvStream, type AdminTvIngest, type AdminTvStreams } from "@/api/v2/adminTvLive";
import { isNotFoundProblem } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { codecName } from "@/components/tv/livePlaybackText";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { adminTvKeys } from "@/hooks/queries/admin/tv";
import { useAdminUsers } from "@/hooks/queries/admin/users";
import { numberText, useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatTime } from "@/lib/datetime";
import { formatFileSize } from "@/lib/mediaFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { DetailCard } from "@/pages/admin-users/detail/ui";

import { useAdminTvSources, useAdminTvStreams } from "./liveQueries";
import { counted, sourceHref } from "./liveText";

const INGEST_STATE: Record<AdminTvIngest["state"], MessageKey> = {
  starting: "web.admin.tv.live.streams.state.starting",
  ready: "web.admin.tv.live.streams.state.ready",
  reconnecting: "web.admin.tv.live.streams.state.reconnecting",
  grace: "web.admin.tv.live.streams.state.grace",
  ended: "web.admin.tv.live.streams.state.ended",
};

const SEPARATOR = " · ";

/** A stop asked of a stream more than one person watches. */
interface StopAsked {
  id: string;
  channel: string;
  count: number;
}

/** What a stream is, as the source sends it: "1080i MPEG-2, AC-3". */
function streamFacts(ingest: AdminTvIngest): string {
  const picture = ingest.height ? `${ingest.height}${ingest.interlaced ? "i" : "p"}` : "";
  const video = [picture, codecName(ingest.video_codec)].filter(Boolean).join(" ");
  return joinList([video, codecName(ingest.audio_codec)].filter(Boolean));
}

/** What a channel at rest says. One output of two can rest while the other plays. */
function restingText({ reason, output }: AdminTvStreams["resting"][number]): MessageKey {
  if (reason === "repeating_clip") return "web.admin.tv.live.streams.resting.repeatingClip";
  if (reason !== "too_slow") return "web.admin.tv.live.streams.resting.failed";
  return output
    ? "web.admin.tv.live.streams.resting.tooSlow"
    : "web.admin.tv.live.streams.resting.tooSlowOnly";
}

/**
 * Who is watching what, now. One row a stream the server holds open: every
 * viewer of a channel shares one stream, and it is streams that a source's
 * limit counts.
 */
export function StreamsPanel({ headingId }: { headingId: string }) {
  const t = useT();
  const streams = useAdminTvStreams();
  const sources = useAdminTvSources();
  const users = useAdminUsers();
  const data: AdminTvStreams | undefined = streams.data;
  const live = (data?.ingests ?? []).filter((ingest) => ingest.state !== "ended");
  const resting = data?.resting ?? [];
  // A viewer comes with the name of the channel watched. The other channels
  // with a stream open, or resting, are read, each by its id: the lineup has
  // no bound, and a stream names one channel of it.
  const watchedNames = new Map(
    (data?.viewers ?? []).flatMap((viewer) =>
      viewer.channel_name ? [[viewer.channel_id, viewer.channel_name] as const] : [],
    ),
  );
  const unnamed = [
    ...new Set([
      ...live.map((ingest) => ingest.channel_id),
      ...resting.map((channel) => channel.channel_id),
    ]),
  ]
    .filter((id) => !watchedNames.has(id))
    .sort();
  const names = useQueries({
    queries: unnamed.map((id) => ({
      queryKey: [...adminTvKeys.channels(), "one", id] as const,
      queryFn: () => getAdminTvChannel(id),
      retry: false,
      staleTime: 60_000,
    })),
  });
  const channelName = (id: string) => {
    const read = names[unnamed.indexOf(id)];
    return (
      watchedNames.get(id) ??
      read?.data?.value.name ??
      // Only the server's word that there is no such channel makes it a deleted one.
      t(
        isNotFoundProblem(read?.error)
          ? "web.admin.tv.live.streams.unknownChannel"
          : "web.admin.tv.channels.column.channel",
      )
    );
  };
  const sourceName = (id: string) => sources.data?.find((source) => source.id === id)?.name;
  const userName = (id: string) =>
    users.data?.find((user) => String(user.id) === id)?.username ??
    t("web.admin.tv.live.streams.unknownUser");
  const standingText = (viewer: AdminTvStreams["viewers"][number]) =>
    viewer.stream_kind && viewer.stream_priority !== undefined
      ? t(
          viewer.stream_kind === "reserved"
            ? "web.admin.tv.live.streams.reserved"
            : "web.admin.tv.live.streams.conditional",
          { priority: numberText(viewer.stream_priority) },
        )
      : undefined;
  const viewers = (data?.viewers ?? []).filter((viewer) => viewer.state !== "ended");
  // A stream more than one person watches is stopped after a confirmation,
  // which stays open, busy, until the stop is answered and the list read
  // again, so focus goes back to a row that is still there. Each stream's
  // stop is its own: the set of those on their way is read at once
  // (inFlight) and shown (stopping). The list is read again whatever the
  // answer: a stream that already ended goes, and its stop failed at
  // nothing.
  const [confirming, setConfirming] = useState<StopAsked>();
  const [shownConfirm, setShownConfirm] = useState<StopAsked>();
  if (confirming && confirming !== shownConfirm) setShownConfirm(confirming);
  const inFlight = useRef(new Set<string>());
  const [stopping, setStopping] = useState<ReadonlySet<string>>(new Set());
  const [stopFailed, setStopFailed] = useState(false);
  const stopButtons = useRef(new Map<string, HTMLButtonElement>());
  const panel = useRef<HTMLDivElement>(null);
  const stop = async (id: string) => {
    if (inFlight.current.has(id)) return;
    inFlight.current.add(id);
    setStopping(new Set(inFlight.current));
    setStopFailed(false);
    let failed = false;
    try {
      await stopAdminTvStream(id);
    } catch {
      failed = true;
    }
    let listed = true;
    try {
      const fresh = await streams.refetch();
      listed = fresh?.data?.ingests.some((ingest) => ingest.id === id) ?? true;
    } finally {
      inFlight.current.delete(id);
      setStopping(new Set(inFlight.current));
      setStopFailed(failed && listed);
      setConfirming((asked) => (asked?.id === id ? undefined : asked));
    }
  };

  return (
    <DetailCard
      title={t("web.admin.tv.live.streams.title")}
      headingId={headingId}
      description={
        data
          ? t("web.admin.tv.live.streams.summary", {
              streams: counted(live.length).count_text,
              viewers: counted(viewers.length).count_text,
            })
          : undefined
      }
    >
      <div ref={panel} tabIndex={-1} className="space-y-3 p-4 outline-none sm:p-5">
        {streams.isError ? (
          <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
            <span>{t("web.admin.tv.live.streams.loadFailed")}</span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => void streams.refetch()}
            >
              {t("common.retry")}
            </Button>
          </div>
        ) : null}
        {!data && !streams.isError ? (
          <p role="status" className="text-muted-foreground text-sm">
            {t("common.loading")}
          </p>
        ) : live.length === 0 ? (
          !streams.isError && viewers.length === 0 ? (
            <p className="text-muted-foreground text-sm">{t("web.admin.tv.live.streams.none")}</p>
          ) : null
        ) : (
          <ul className="divide-border/70 divide-y">
            {live.map((ingest) => {
              const watching = viewers.filter(
                (viewer) =>
                  viewer.ingest_id === ingest.id ||
                  (!viewer.ingest_id && viewer.channel_id === ingest.channel_id),
              );
              const source = sourceName(ingest.source_id);
              return (
                <li key={ingest.id} className="grid gap-1.5 py-3 first:pt-0 last:pb-0">
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                    <span dir="auto" className="min-w-0 truncate text-sm font-semibold">
                      {channelName(ingest.channel_id)}
                    </span>
                    <Badge variant={ingest.state === "ready" ? "secondary" : "outline"}>
                      {t(INGEST_STATE[ingest.state])}
                    </Badge>
                    {ingest.stops_first ? (
                      <Badge variant="outline">{t("web.admin.tv.tieBreak.wouldStop")}</Badge>
                    ) : null}
                    {ingest.transcoding ? (
                      <Badge variant="outline">{t("web.admin.tv.live.streams.transcoding")}</Badge>
                    ) : null}
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="ms-auto"
                      ref={(button) => {
                        if (button) stopButtons.current.set(ingest.id, button);
                        else stopButtons.current.delete(ingest.id);
                      }}
                      disabled={streams.isError || stopping.has(ingest.id)}
                      aria-label={t("web.admin.tv.live.streams.stopLabel", {
                        channel: channelName(ingest.channel_id),
                      })}
                      onClick={() =>
                        watching.length > 1
                          ? setConfirming({
                              id: ingest.id,
                              channel: channelName(ingest.channel_id),
                              count: watching.length,
                            })
                          : void stop(ingest.id)
                      }
                    >
                      {t("web.admin.tv.live.streams.stop")}
                    </Button>
                  </div>
                  <p className="text-muted-foreground text-xs">
                    {[
                      source ? (
                        <Link
                          key="source"
                          className="hover:text-foreground underline underline-offset-2"
                          to={sourceHref(ingest.source_id)}
                        >
                          {source}
                        </Link>
                      ) : null,
                      streamFacts(ingest) || null,
                    ]
                      .filter(Boolean)
                      .map((part, index) => (
                        <span key={index}>
                          {index > 0 ? SEPARATOR : null}
                          {part}
                        </span>
                      ))}
                  </p>
                  <p className="text-sm">
                    {watching.length === 0
                      ? t("web.admin.tv.live.streams.noViewers")
                      : t("web.admin.tv.live.streams.watchedBy", {
                          count: watching.length,
                          names: joinList([
                            ...new Set(watching.map((viewer) => userName(viewer.user_id))),
                          ]),
                        })}
                  </p>
                  {watching.length > 0 ? (
                    <p className="text-muted-foreground text-xs">
                      {[...new Set(watching.map(standingText).filter(Boolean))].join(SEPARATOR)}
                    </p>
                  ) : null}
                </li>
              );
            })}
          </ul>
        )}
        {stopFailed ? (
          <p role="alert" className="text-destructive text-sm">
            {t("web.admin.tv.live.streams.stopFailed")}
          </p>
        ) : null}
        {resting.length > 0 ? (
          <section aria-labelledby={`${headingId}-resting`} className="space-y-1.5">
            <h3 id={`${headingId}-resting`} className="text-sm font-semibold">
              {t("web.admin.tv.live.streams.resting.heading")}
            </h3>
            <ul className="text-muted-foreground space-y-1 text-sm">
              {resting.map((channel) => (
                <li key={`${channel.channel_id}:${channel.output ?? ""}`}>
                  {t(restingText(channel), {
                    channel: channelName(channel.channel_id),
                    time: formatTime(channel.until),
                  })}
                </li>
              ))}
            </ul>
          </section>
        ) : null}
        {data && data.scratch_budget_bytes > 0 ? (
          <p className="text-muted-foreground text-xs">
            {t("web.admin.tv.live.streams.scratch", {
              used: formatFileSize(data.scratch_bytes, { fallback: "0", iecUnits: true }),
              budget: formatFileSize(data.scratch_budget_bytes, { iecUnits: true }),
            })}
          </p>
        ) : null}
      </div>
      {shownConfirm ? (
        <ConfirmDialog
          open={confirming !== undefined}
          onOpenChange={(open) => {
            // Not closed while its stop is on its way.
            if (!open && confirming && !inFlight.current.has(confirming.id))
              setConfirming(undefined);
          }}
          title={t("web.admin.tv.live.streams.stopConfirm.title")}
          description={t("web.admin.tv.live.streams.stopConfirm.body", {
            count: shownConfirm.count,
            channel: shownConfirm.channel,
          })}
          confirmLabel={t("web.admin.tv.live.streams.stopConfirm.action")}
          variant="destructive"
          isPending={stopping.has(shownConfirm.id)}
          className={TOUCH_TARGETS}
          onConfirm={() => void stop(shownConfirm.id)}
          onCloseAutoFocus={(event) => {
            // Back to the stream's Stop button, or to the list once the
            // stream has gone from it.
            const button = stopButtons.current.get(shownConfirm.id);
            const target = button?.isConnected ? button : panel.current;
            if (target) {
              event.preventDefault();
              target.focus();
            }
          }}
        />
      ) : null}
    </DetailCard>
  );
}
