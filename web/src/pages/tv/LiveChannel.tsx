import { useEffect, useRef, useState, type ReactNode } from "react";
import { toast } from "sonner";

import type { TVChannel, TVProgram } from "@/api/v2/tv";
import type { TVLiveEndReason } from "@/api/v2/tvLive";
import { ChannelHud, type ChannelHudNext } from "@/components/tv/ChannelHud";
import { LivePlaybackInfo } from "@/components/tv/LivePlaybackInfo";
import { LivePlayer } from "@/components/tv/LivePlayer";
import { LiveTuneCover } from "@/components/tv/LiveTuneCover";
import { liveRefusalText } from "@/components/tv/liveRefusalText";
import { useOnline } from "@/hooks/useOnline";
import { numberText, useT, type MessageKey } from "@/i18n";
import type { LiveSessionController, LiveState } from "@/lib/tv/liveSession";
import { isHevc } from "@/lib/tv/liveSessionRules";
import { LeftPlace } from "@/lib/tv/liveTimeline";

// After this long the wait is said to be a long one, not a stuck one.
const LONG_START_MS = 10_000;

const ENDED_TEXT: Record<TVLiveEndReason, MessageKey> = {
  stopped: "web.tv.live.ended.stopped",
  replaced: "web.tv.live.ended.replaced",
  expired: "web.tv.live.ended.expired",
  ingest_ended: "web.tv.live.ended.interrupted",
  upstream_lost: "web.tv.live.ended.interrupted",
  server_stopping: "web.tv.live.ended.interrupted",
  access_changed: "web.tv.live.ended.access",
  profile_changed: "web.tv.live.ended.signedOut",
  signed_out: "web.tv.live.ended.signedOut",
  source_changed: "web.tv.live.ended.sourceChanged",
  // Shown through the "cannot be played" refusal; kept for a server that ends with it.
  unsupported_source: "web.tv.live.refused.unsupported.body",
  stopped_by_admin: "web.tv.live.ended.stoppedByAdmin",
  repeating_clip: "web.tv.live.ended.repeatingClip",
  outranked: "web.tv.live.ended.outranked",
};

/** The reasons after which trying the channel again can work. */
const RETRY_AFTER_END: ReadonlySet<TVLiveEndReason> = new Set([
  "stopped",
  "replaced",
  "expired",
  "ingest_ended",
  "upstream_lost",
  "server_stopping",
  "source_changed",
  // Never by itself: the viewer may try again by hand.
  "stopped_by_admin",
  "repeating_clip",
  "outranked",
]);

/** Whether a channel has been opening for `LONG_START_MS`: one timer, no ticking. */
function useLongStart(sinceMs: number | null) {
  const [longFor, setLongFor] = useState<number | null>(null);
  useEffect(() => {
    if (sinceMs === null) return;
    const timer = setTimeout(
      () => setLongFor(sinceMs),
      Math.max(0, sinceMs + LONG_START_MS - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [sinceMs]);
  return sinceMs !== null && longFor === sinceMs;
}

/** A wait this long is told in minutes, not as "a moment". */
const LONG_WAIT_SECONDS = 45;

/**
 * What a channel that is tried again by itself says meanwhile: "in a
 * moment", or the minutes when its source asked for a long pause. It is
 * mounted anew for each wait (a `key`), so the clock it counts against is
 * read when that wait begins.
 */
function UnavailableWait({ retryAtMs }: { retryAtMs: number }) {
  const t = useT();
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 1_000);
    return () => clearInterval(timer);
  }, []);
  const wait = Math.max(0, Math.ceil((retryAtMs - now) / 1000));
  if (wait < LONG_WAIT_SECONDS) return t("web.tv.live.refused.unavailable.body");
  const minutes = Math.ceil(wait / 60);
  return t("web.tv.live.refused.unavailable.wait", {
    count: minutes,
    count_text: numberText(minutes),
  });
}

function RetryButton({ onClick }: { onClick: () => void }) {
  const t = useT();
  return (
    <button type="button" className="hud-primary-btn" onClick={onClick}>
      {t("web.tv.live.retry")}
    </button>
  );
}

/**
 * A live channel on the watch page: opening, playing, refused or ended. The
 * session itself belongs to the page (`useLiveSession`), so that going from
 * one live channel to another is a switch; this draws what it says.
 */
export function LiveChannel({
  channelId,
  channel: listed,
  program,
  year,
  next,
  timeZone,
  zoneLabel,
  state,
  returning,
  controller,
  origin,
  channelControls,
  dockToggleTarget,
  onToggleFavorite,
  onChannelUp,
  onChannelDown,
  listOpen,
  onListOpenChange,
  detailsOpen,
  onDetails,
  skipSeconds,
  onExit,
  onGuide,
}: {
  channelId: string;
  channel: TVChannel | undefined;
  /** The program on air, when the guide has one. */
  program: TVProgram | undefined;
  year?: number;
  next: ChannelHudNext | null;
  timeZone: string;
  zoneLabel?: string;
  state: LiveState;
  /** The page is leaving this channel and says why itself (TVWatch): for the one before after a refusal, or for the guide once a stream limit stopped it. */
  returning?: boolean;
  controller: LiveSessionController;
  /** The server's origin, which the session's address is relative to. */
  origin: string;
  /** The ways to another channel and back to the guide, for the message cards. */
  channelControls: ReactNode;
  dockToggleTarget?: HTMLElement | null;
  onToggleFavorite?: () => void;
  onChannelUp?: () => void;
  onChannelDown?: () => void;
  listOpen: boolean;
  onListOpenChange: (open: boolean) => void;
  /** The program's details are open beside the picture. */
  detailsOpen?: boolean;
  onDetails?: () => void;
  /** The profile's skip steps, as the library player has them. */
  skipSeconds?: { back: number; forward: number };
  onExit: () => void;
  onGuide?: () => void;
}) {
  const t = useT();
  // Playing does not depend on the channel's own details: when they could not
  // be read, the picture, the refusals and the ends are still shown.
  const channel: TVChannel = listed ?? {
    id: channelId,
    name: t("web.tv.title"),
    mode: "live",
    tags: [],
    favorite: false,
    listed: false,
  };
  // What the controller says about another channel is not this channel's state.
  const mine = state.status !== "idle" && state.channelId === channelId ? state : null;
  const online = useOnline();
  const longStart = useLongStart(mine?.status === "starting" ? mine.sinceMs : null);
  // Play on a paused picture whose session was over brings the channel back at live, which is said once it is.
  const rejoining = useRef(false);
  const [left] = useState(() => new LeftPlace());
  const status = mine?.status;
  const resting = mine?.status === "playing" && mine.resting;
  useEffect(() => {
    if (resting || status === "starting" || status === "recovering") return;
    if (status === "playing" && rejoining.current) toast(t("web.tv.live.restarted"));
    rejoining.current = false;
  }, [resting, status, t]);
  // Every moment without a picture is drawn on one cover: the channel, what
  // is on, and what is happening, in the same place from press to picture.
  const cover = (props: Partial<Parameters<typeof LiveTuneCover>[0]>) => (
    <LiveTuneCover
      channel={listed}
      program={program}
      year={year}
      timeZone={timeZone}
      zoneLabel={zoneLabel}
      controls={channelControls}
      {...props}
    />
  );
  if (!mine) return cover({ status: t("web.tv.player.tuning") });

  if (mine.status === "starting") {
    return cover({
      // The server is opening the channel's source and preparing its first segments.
      status: longStart ? t("web.tv.live.starting.long") : t("web.tv.live.cover.connecting"),
    });
  }

  if (mine.status === "refused") {
    if (returning) return cover({ status: t("web.tv.player.tuning") });
    const { refusal } = mine;
    const text = liveRefusalText(refusal);
    return cover({
      channel,
      title: t(text.title),
      detail: text.detail && t(text.detail),
      // Tried again by itself: a wait, so it shows as one. A source that
      // paused may ask for minutes: the wait is told.
      status:
        refusal.kind === "unavailable" && refusal.retryAtMs !== undefined ? (
          <UnavailableWait key={refusal.retryAtMs} retryAtMs={refusal.retryAtMs} />
        ) : undefined,
      actions: text.retry ? <RetryButton onClick={() => controller.retry()} /> : undefined,
    });
  }

  if (mine.status === "recovering") {
    // The picture stopped; its last frame stays behind while the session is read.
    return cover({
      channel,
      status: online ? t("web.tv.live.reconnecting") : t("web.tv.live.offline"),
    });
  }

  if (mine.status === "ended") {
    if (returning) return cover({ channel });
    return cover({
      channel,
      title: t("web.tv.live.ended.title"),
      // A reason this build does not know: the channel stopped, no more said.
      detail: Object.hasOwn(ENDED_TEXT, mine.reason) ? t(ENDED_TEXT[mine.reason]) : undefined,
      actions: RETRY_AFTER_END.has(mine.reason) ? (
        <RetryButton onClick={() => controller.retry()} />
      ) : undefined,
    });
  }

  const { session } = mine;
  return (
    <LivePlayer
      // One player per load: a session set up anew, or read again after an
      // error, starts from a clean player.
      key={mine.loadKey}
      src={new URL(session.master_url, origin || window.location.origin).toString()}
      windowSeconds={session.timeshift_window_seconds}
      liveOffsetSeconds={session.live_offset_seconds}
      skipSeconds={skipSeconds}
      captions={(session.inventory?.captions?.length ?? 0) > 0}
      hevc={isHevc(session)}
      quick={session.quick_start}
      left={left}
      reconnecting={session.state === "reconnecting"}
      header={
        <ChannelHud
          channel={channel}
          program={program}
          year={year}
          next={next}
          timeZone={timeZone}
          zoneLabel={zoneLabel}
          onDetails={onDetails}
        />
      }
      channel={channel}
      cover={
        <LiveTuneCover
          channel={listed}
          program={program}
          year={year}
          timeZone={timeZone}
          zoneLabel={zoneLabel}
          placement="player"
          // The server has the stream ready and the player loads its first
          // segments, unless the session joined is redialing its source.
          status={
            session.state === "reconnecting"
              ? t("web.tv.live.reconnecting")
              : t("web.tv.live.cover.loading")
          }
        />
      }
      overlay={(media) => (
        <LivePlaybackInfo
          media={media}
          sessionId={session.id}
          playback={session.playback}
          stalls={() => controller.stalls()}
        />
      )}
      dockToggleTarget={dockToggleTarget}
      onToggleFavorite={listed ? onToggleFavorite : undefined}
      onChannelUp={onChannelUp}
      onChannelDown={onChannelDown}
      listOpen={listOpen}
      onListOpenChange={onListOpenChange}
      detailsOpen={detailsOpen}
      onFailed={(why) => controller.playerFailed(why)}
      onResume={
        mine.resting
          ? () => {
              rejoining.current = true;
              left.note(channelId, null);
              controller.retry();
            }
          : undefined
      }
      onSettled={() => controller.playbackSettled(mine.loadKey)}
      onStalled={(stalled) => controller.stalled(stalled)}
      onRunning={() => controller.playbackRunning()}
      onPausedChange={(paused) => controller.setPaused(paused)}
      onExit={onExit}
      onGuide={onGuide}
    />
  );
}
