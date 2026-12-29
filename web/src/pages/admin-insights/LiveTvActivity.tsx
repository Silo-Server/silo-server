import { useRef, useState, type RefObject } from "react";
import { AudioLines, ChevronRight, Clock, Film, Gauge, Pause, Play, Radio } from "lucide-react";
import { Link } from "react-router";

import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { liveMethodText } from "@/components/tv/livePlaybackText";
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from "@/components/ui/sheet";
import { numberText, useT, type Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatTime } from "@/lib/datetime";
import { formatMbpsFromKbps } from "@/lib/mediaFormat";
import { formatDecimal } from "@/lib/numberFormat";
import { formatTime as formatElapsed } from "@/player/utils/formatTime";

import {
  ActivityMethodBadge,
  DETAILS_BUTTON_CLASS,
  FACT_LIST_CLASS,
  PANEL_HEADING_CLASS,
  ROW_LINK_CLASS,
  RowLinkText,
  SIDE_FACT_LIST_CLASS,
  StreamDetailRow,
} from "./activityCardParts";
import { getElapsed } from "./activityElapsed";
import {
  liveDeliveredAudio,
  liveDeliveredKbps,
  liveDeliveredVideo,
  liveMethodDescription,
  liveReasonParts,
  liveReasonShort,
  liveSourceAudio,
  liveSourceTags,
  liveSourceVideo,
} from "./liveActivityText";
import { liveChannelBadge, liveClientLabel, type LiveEntry } from "./liveTvViewers";

const MIDDLE_DOT = "·";
// A protocol name, the same in every language.
const HLS = "HLS";

const seconds = (t: Translate, ms: number) =>
  t("web.tv.live.info.seconds", { seconds: formatDecimal(ms / 1000, 1) });

/** The account, linked, with the household profile beside it, and the player below. */
function LiveViewerCell({ entry }: { entry: LiveEntry }) {
  const { viewer, userName } = entry;
  const client = [liveClientLabel(viewer), viewer.device_platform].filter(Boolean).join(" ");
  const profile = viewer.profile_name?.trim();
  return (
    <div className="min-w-0">
      <div className="flex min-w-0 items-center gap-1.5">
        <Link
          to={`/admin/users/${viewer.user_id}`}
          title={userName}
          dir="auto"
          className={`${ROW_LINK_CLASS} min-w-0 text-[0.8125rem] font-medium`}
        >
          <RowLinkText>{userName}</RowLinkText>
        </Link>
        {profile ? (
          <span
            title={profile}
            dir="auto"
            className="border-primary/30 bg-primary/10 text-primary max-w-[7rem] shrink-0 truncate rounded border px-1.5 py-0.5 text-[0.625rem] leading-none"
          >
            {profile}
          </span>
        ) : null}
      </div>
      {client ? (
        <div className="text-muted-foreground truncate text-[0.75rem]" dir="auto" title={client}>
          {client}
        </div>
      ) : null}
    </div>
  );
}

/** One stream as "source → delivered" when the server converts it, else the source, muted. */
function LiveConversionLine({
  t,
  kind,
  source,
  delivered,
}: {
  t: Translate;
  kind: "video" | "audio";
  source: string;
  delivered: string;
}) {
  if (!source && !delivered) return null;
  const Icon = kind === "video" ? Film : AudioLines;
  const changed = delivered !== "" && delivered !== source;
  return (
    <div className="flex min-w-0 items-center gap-1.5 text-[0.75rem]">
      <Icon aria-hidden="true" className="text-muted-foreground h-3 w-3 shrink-0" />
      <span className="sr-only">
        {kind === "video" ? t("web.admin.activity.row.video") : t("web.admin.activity.row.audio")}
      </span>
      <span className={`min-w-0 truncate ${changed ? "" : "text-muted-foreground"}`}>
        {changed
          ? t("web.admin.activity.detail.conversion", { source, output: delivered })
          : source}
      </span>
    </div>
  );
}

function LiveTvCard({
  t,
  entry,
  onOpenDetails,
}: {
  t: Translate;
  entry: LiveEntry;
  onOpenDetails: (returnFocusTo: HTMLElement | null) => void;
}) {
  const { viewer, playback } = entry;
  const cardRef = useRef<HTMLElement>(null);
  const detailsRef = useRef<HTMLButtonElement>(null);
  const reasons = (playback?.reasons ?? []).map((reason) => liveReasonParts(t, reason));
  const [first, ...rest] = reasons;
  const openDetails = () => {
    const active = document.activeElement;
    const opener =
      active instanceof HTMLElement && cardRef.current?.contains(active) ? active : null;
    onOpenDetails(opener ?? detailsRef.current);
  };
  const live = formatMbpsFromKbps(liveDeliveredKbps(playback), "");
  // An untouched stream leaves at the rate it arrives: a second figure, taken
  // at another moment, would read as a change.
  const source =
    entry.method === "direct" ? "" : formatMbpsFromKbps(playback?.source.bitrate_kbps, "");
  return (
    <article
      ref={cardRef}
      data-testid="live-tv-activity-card"
      onClick={(event) => {
        if (
          event.target === event.currentTarget ||
          !(event.target as HTMLElement).closest("a,button")
        ) {
          openDetails();
        }
      }}
      className="bg-card border-border hover:border-foreground/25 flex min-w-0 cursor-pointer flex-col overflow-hidden rounded-xl border transition-colors"
    >
      <div className="flex gap-3 p-3">
        <ChannelBadge channel={liveChannelBadge(entry)} size="xl" className="size-16" />
        <div className="min-w-0 flex-1 space-y-1">
          <div className="min-w-0">
            <div
              title={entry.channel}
              dir="auto"
              className="bidi-text truncate text-[0.8125rem] font-medium"
            >
              {entry.channel}
            </div>
            {viewer.program_title ? (
              <div className="text-muted-foreground truncate text-[0.75rem]" dir="auto">
                {viewer.program_title}
              </div>
            ) : null}
          </div>
          <LiveViewerCell entry={entry} />
        </div>
      </div>
      {playback ? (
        <div className="border-border/60 min-w-0 space-y-1 border-t px-3 py-2.5">
          <div className="flex min-w-0 items-center gap-2">
            <ActivityMethodBadge method={entry.method} />
            {first ? (
              <span title={first.sentence} className="min-w-0 truncate text-[0.75rem]">
                {liveReasonShort(t, first)}
              </span>
            ) : null}
            {rest.length > 0 ? (
              <button
                type="button"
                onClick={openDetails}
                aria-haspopup="dialog"
                aria-label={t("web.admin.activity.row.moreReasonsLabel", {
                  count: rest.length,
                  count_text: rest.length,
                })}
                title={joinList(rest.map((reason) => liveReasonShort(t, reason)))}
                className="text-muted-foreground hover:text-foreground border-border shrink-0 rounded border px-1 text-[0.6875rem] leading-4 tabular-nums transition-colors"
              >
                {t("web.admin.activity.row.moreReasons", { count_text: rest.length })}
              </button>
            ) : null}
          </div>
          <LiveConversionLine
            t={t}
            kind="video"
            source={liveSourceVideo(t, playback)}
            delivered={liveDeliveredVideo(t, playback)}
          />
          <LiveConversionLine
            t={t}
            kind="audio"
            source={liveSourceAudio(playback)}
            delivered={liveDeliveredAudio(playback)}
          />
          {live || source ? (
            <div className="flex min-w-0 items-center gap-1.5 text-[0.75rem] tabular-nums">
              <Gauge aria-hidden="true" className="text-muted-foreground h-3 w-3 shrink-0" />
              <span className="sr-only">{t("web.admin.activity.column.bitrate")}</span>
              {live ? <span className="shrink-0">{live}</span> : null}
              {source ? (
                <span className="text-muted-foreground min-w-0 truncate">
                  {t("web.admin.activity.bitrate.source", { rate: source })}
                </span>
              ) : null}
            </div>
          ) : null}
        </div>
      ) : null}
      <div className="border-border/60 mt-auto flex items-center gap-2 border-t py-1.5 ps-3 pe-1.5">
        <div className="text-muted-foreground flex min-w-0 flex-1 flex-wrap items-center gap-x-2 text-[0.6875rem]">
          <span className="tabular-nums">
            {t("web.admin.tv.live.activity.watching", {
              time: formatElapsed(viewer.watched_seconds),
            })}
          </span>
          {viewer.paused ? (
            <span className="text-warning inline-flex items-center gap-1 font-medium">
              <Pause aria-hidden="true" className="h-3 w-3 shrink-0" />
              {t("web.admin.activity.row.paused")}
            </span>
          ) : (
            <span className="inline-flex shrink-0 items-center">
              <Play aria-hidden="true" className="h-3 w-3" />
              <span className="sr-only">{t("web.admin.activity.row.playing")}</span>
            </span>
          )}
        </div>
        <div
          title={t("web.admin.activity.row.sessionActive", {
            elapsed: getElapsed(viewer.started_at),
          })}
          className="inline-flex items-center gap-1 text-[0.75rem] tabular-nums"
        >
          <Clock aria-hidden="true" className="text-muted-foreground h-3 w-3" />
          <span className="sr-only">
            {t("web.admin.activity.row.sessionActive", { elapsed: getElapsed(viewer.started_at) })}
          </span>
          <span aria-hidden="true">{getElapsed(viewer.started_at)}</span>
        </div>
        <button
          ref={detailsRef}
          type="button"
          onClick={openDetails}
          aria-haspopup="dialog"
          aria-label={t("web.admin.activity.row.details")}
          title={t("web.admin.activity.row.details")}
          className={DETAILS_BUTTON_CLASS}
        >
          <ChevronRight aria-hidden="true" className="h-4 w-4 rtl:-scale-x-100" />
        </button>
      </div>
    </article>
  );
}

/** A live session's details, in the side panel a library session opens. */
function LiveTvDetailsSheet({
  t,
  entry,
  onClose,
  returnFocusRef,
}: {
  t: Translate;
  entry: LiveEntry | undefined;
  onClose: () => void;
  returnFocusRef: RefObject<HTMLElement | null>;
}) {
  // The last session shown, kept while the panel slides closed.
  const [shown, setShown] = useState(entry);
  if (entry !== undefined && entry !== shown) setShown(entry);
  return (
    <Sheet open={entry !== undefined} onOpenChange={(open) => !open && onClose()}>
      <SheetContent
        side="right"
        className="flex w-full flex-col gap-0 overflow-hidden p-0 sm:max-w-xl"
        onCloseAutoFocus={(event) => {
          const target = returnFocusRef.current;
          if (target?.isConnected) {
            event.preventDefault();
            target.focus();
          }
        }}
      >
        {shown ? (
          <>
            <SheetHeader className="border-border/70 flex-row items-start gap-3 border-b px-5 py-4">
              <ChannelBadge channel={liveChannelBadge(shown)} size="lg" />
              <div className="min-w-0 flex-1 space-y-1 pe-8">
                <SheetTitle dir="auto" className="bidi-text truncate text-base font-bold">
                  {shown.channel}
                </SheetTitle>
                <SheetDescription dir="auto" className="truncate text-xs">
                  {[shown.viewer.program_title, shown.userName]
                    .filter(Boolean)
                    .join(` ${MIDDLE_DOT} `)}
                </SheetDescription>
              </div>
            </SheetHeader>
            <div className="@container min-h-0 flex-1 overflow-y-auto">
              <LiveTvDetails t={t} entry={shown} />
            </div>
          </>
        ) : null}
      </SheetContent>
    </Sheet>
  );
}

function LiveTvDetails({ t, entry }: { t: Translate; entry: LiveEntry }) {
  const { viewer, playback } = entry;
  const reasons = (playback?.reasons ?? []).map((reason) => liveReasonParts(t, reason));
  const output = formatMbpsFromKbps(liveDeliveredKbps(playback), "");
  const input = formatMbpsFromKbps(playback?.source.bitrate_kbps, "");
  return (
    <div className="border-border/40 bg-surface/30 space-y-4 border-t px-4 py-3">
      <div className="grid gap-x-5 gap-y-4 text-[0.75rem]">
        {playback ? (
          <div className="min-w-0 space-y-4">
            <dl className={FACT_LIST_CLASS}>
              <dt className="text-muted-foreground">{t("web.admin.activity.panel.decision")}</dt>
              <dd className="min-w-0">
                <span className="inline-flex flex-wrap items-center gap-x-2 gap-y-0.5">
                  <ActivityMethodBadge method={entry.method} />
                  <span>{liveMethodDescription(t, playback.method)}</span>
                </span>
              </dd>
              {reasons.length > 0 ? (
                <>
                  <dt className="text-muted-foreground">{t("web.admin.activity.panel.reasons")}</dt>
                  <dd className="min-w-0">
                    <ul className="space-y-0.5">
                      {reasons.map((reason, i) => (
                        <li
                          key={i}
                          title={reason.sentence}
                          className="flex flex-col leading-snug sm:block"
                        >
                          <span className="font-medium">{reason.label}</span>
                          {reason.value ? (
                            <span className="text-muted-foreground sm:ms-2">{reason.value}</span>
                          ) : null}
                        </li>
                      ))}
                    </ul>
                  </dd>
                </>
              ) : null}
              {playback.replanned ? (
                <>
                  <dt className="text-muted-foreground">{t("web.tv.live.info.replanned")}</dt>
                  <dd className="min-w-0">
                    {t("web.tv.live.info.replannedFrom", {
                      method: liveMethodText(t, playback.replanned.from),
                    })}
                  </dd>
                </>
              ) : null}
            </dl>

            <table className="w-full text-start">
              <thead>
                <tr className="text-muted-foreground">
                  <th scope="col" className="pb-1 text-start font-normal sm:w-36">
                    <span className="sr-only">{t("web.admin.activity.panel.streamDetails")}</span>
                  </th>
                  <th scope="col" className="pb-1 text-start font-normal">
                    {t("web.admin.activity.detail.source")}
                  </th>
                  <th scope="col" className="pb-1 text-start font-normal">
                    {t("web.admin.activity.detail.delivered")}
                  </th>
                </tr>
              </thead>
              <tbody className="align-top">
                <StreamDetailRow
                  label={t("web.admin.activity.row.video")}
                  decision={playback.video.action}
                  source={
                    playback.video.action === "copy"
                      ? liveSourceVideo(t, playback, true)
                      : joinList(
                          [
                            liveSourceVideo(t, playback, true),
                            ...liveSourceTags(t, playback),
                          ].filter((part): part is string => !!part),
                        )
                  }
                  delivered={liveDeliveredVideo(t, playback, true)}
                  tags={[
                    // Those of a converted picture are the source's alone.
                    ...(playback.video.action === "copy" ? liveSourceTags(t, playback) : []),
                    playback.video.deinterlaced ? t("web.tv.live.info.deinterlaced") : null,
                    playback.video.scaled ? t("web.tv.live.info.scaled") : null,
                  ]}
                />
                {playback.audio.action !== "none" ? (
                  <StreamDetailRow
                    label={t("web.admin.activity.row.audio")}
                    decision={playback.audio.action}
                    source={liveSourceAudio(playback, true)}
                    delivered={liveDeliveredAudio(playback, true)}
                    tags={[]}
                  />
                ) : null}
                <StreamDetailRow
                  label={t("web.admin.activity.row.container")}
                  decision={viewer.delivery === "direct" ? "copy" : "hls"}
                  source={
                    playback.source.input === "hls"
                      ? t("web.tv.live.info.inputHls")
                      : playback.source.input === "ts"
                        ? t("web.tv.live.info.inputTs")
                        : ""
                  }
                  delivered={viewer.delivery === "direct" ? t("web.tv.live.info.inputTs") : HLS}
                  tags={[]}
                />
                {output || input ? (
                  <StreamDetailRow
                    label={t("web.admin.activity.column.bitrate")}
                    source={input}
                    delivered={output}
                    tags={[]}
                  />
                ) : null}
              </tbody>
            </table>
          </div>
        ) : null}

        <section className="min-w-0">
          <h3 className={PANEL_HEADING_CLASS}>{t("web.admin.activity.client.heading")}</h3>
          <dl className={SIDE_FACT_LIST_CLASS}>
            <dt className="text-muted-foreground">{t("web.admin.activity.client.app")}</dt>
            <dd className="min-w-0 break-words">
              {liveClientLabel(viewer) || t("web.admin.activity.client.unknown")}
            </dd>
            {viewer.device_platform ? (
              <>
                <dt className="text-muted-foreground">{t("web.admin.activity.client.device")}</dt>
                <dd className="min-w-0 break-words">{viewer.device_platform}</dd>
              </>
            ) : null}
          </dl>
        </section>

        <section className="min-w-0">
          <h3 className={PANEL_HEADING_CLASS}>{t("web.admin.activity.session.heading")}</h3>
          <dl className={SIDE_FACT_LIST_CLASS}>
            <dt className="text-muted-foreground">{t("web.admin.activity.session.started")}</dt>
            <dd className="min-w-0 tabular-nums">
              {t("web.admin.activity.session.startedAgo", {
                time: formatTime(viewer.started_at),
                elapsed: getElapsed(viewer.started_at),
              })}
            </dd>
            <dt className="text-muted-foreground">{t("web.admin.tv.live.activity.watched")}</dt>
            <dd className="min-w-0 tabular-nums">
              {[
                formatElapsed(viewer.watched_seconds),
                viewer.paused ? t("web.admin.activity.row.paused") : "",
              ]
                .filter(Boolean)
                .join(` ${MIDDLE_DOT} `)}
            </dd>
            {viewer.startup_ms != null ? (
              <>
                <dt className="text-muted-foreground">{t("web.admin.tv.live.activity.startup")}</dt>
                <dd className="min-w-0 tabular-nums">{seconds(t, viewer.startup_ms)}</dd>
              </>
            ) : null}
            {viewer.start_buffer_ms ? (
              <>
                <dt className="text-muted-foreground">
                  {t("web.admin.tv.live.activity.startBuffer")}
                </dt>
                <dd className="min-w-0 tabular-nums">{seconds(t, viewer.start_buffer_ms)}</dd>
              </>
            ) : null}
            {viewer.stall_count ? (
              <>
                <dt className="text-muted-foreground">{t("web.tv.live.info.stalls")}</dt>
                <dd className="min-w-0 tabular-nums">
                  {t("web.tv.live.info.stallsValue", {
                    count: viewer.stall_count,
                    seconds: formatDecimal(viewer.stalled_ms / 1000, 1),
                  })}
                </dd>
              </>
            ) : null}
            {playback ? (
              <>
                {playback.health.epochs ? (
                  <>
                    <dt className="text-muted-foreground">{t("web.tv.live.info.epochs")}</dt>
                    <dd className="min-w-0 tabular-nums">{numberText(playback.health.epochs)}</dd>
                  </>
                ) : null}
                <dt className="text-muted-foreground">{t("web.tv.live.info.redials")}</dt>
                <dd className="min-w-0 tabular-nums">{numberText(playback.health.redials)}</dd>
                {playback.health.speed ? (
                  <>
                    <dt className="text-muted-foreground">{t("web.tv.live.info.speed")}</dt>
                    <dd className="min-w-0 tabular-nums">
                      {t("web.tv.live.info.speedValue", {
                        speed: formatDecimal(playback.health.speed, 2),
                      })}
                    </dd>
                  </>
                ) : null}
              </>
            ) : null}
            <dt className="text-muted-foreground">{t("web.admin.activity.session.id")}</dt>
            <dd className="text-muted-foreground min-w-0 font-mono text-[0.6875rem] break-all">
              {viewer.session_id}
            </dd>
          </dl>
        </section>
      </div>
    </div>
  );
}

/**
 * Live TV on Activity: one card a live session, in the library cards' form:
 * the channel's logo, its number and name, the program on air when the guide
 * knows it, who watches on what player, then how the server plays it and why,
 * its video and audio, and its bitrate, in short rows. The details open in the
 * side panel a library session opens. It shows nothing on a server without
 * live channels or with nobody watching one.
 */
export function LiveTvActivity({ entries }: { entries: readonly LiveEntry[] }) {
  const t = useT();
  const [open, setOpen] = useState<string | null>(null);
  const returnFocusRef = useRef<HTMLElement | null>(null);
  const selected = entries.find((entry) => entry.viewer.session_id === open);
  if (open !== null && !selected) setOpen(null);
  if (entries.length === 0) return null;
  return (
    <section aria-labelledby="live-tv-activity" className="space-y-3">
      <h2 id="live-tv-activity" className="flex items-center gap-2 text-sm font-semibold">
        <Radio aria-hidden="true" className="h-4 w-4" />
        {t("web.admin.tv.live.activity.title")}
        <span className="text-muted-foreground tabular-nums">{numberText(entries.length)}</span>
      </h2>
      <div className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,21rem),1fr))] gap-3">
        {entries.map((entry) => (
          <LiveTvCard
            key={entry.viewer.session_id}
            t={t}
            entry={entry}
            onOpenDetails={(opener) => {
              returnFocusRef.current = opener;
              setOpen(entry.viewer.session_id);
            }}
          />
        ))}
      </div>
      <LiveTvDetailsSheet
        t={t}
        entry={selected}
        onClose={() => setOpen(null)}
        returnFocusRef={returnFocusRef}
      />
    </section>
  );
}
