import { useEffect, useRef, useState, type ComponentType } from "react";
import { PartyCountdown } from "@/components/watchtogether/PartyCountdown";
import { useWatchDetail } from "@/hooks/queries/items";
import { useT } from "@/i18n";
import { episodeName, formatEpisodeLabel } from "@/lib/episodeCardLabels";
import type { PartyTransition } from "@/lib/watchTogether";
import { usePlayingRoomActivity } from "@/pages/watchtogether/hooks/useRecentRooms";
import { useWatchPlaybackController } from "@/playback/watchPlaybackContext";
import type { WatchTogetherRoomConnectionResult } from "../hooks/useWatchTogetherRoomConnection";
import type { WatchPageProps } from "../types";
import { PlayerLoadingCover } from "./PlayerLoadingCover";

export type BoundPageProps = WatchPageProps & {
  watchTogetherConnection: WatchTogetherRoomConnectionResult;
};

// Keep the room connection above the playback epoch. A fresh selection
// retires the old stream immediately, while a readiness update and the
// countdown's release reuse the same player and preparation attempt.
export function RoomPlayer({
  Player,
  ...props
}: BoundPageProps & { Player: ComponentType<BoundPageProps> }) {
  const {
    watchTogetherConnection: connection,
    watchTogetherRoomId: roomId,
    watchTogetherRoomToken: roomToken,
    contentId,
    fileId,
    libraryId,
    onExit,
  } = props;
  const t = useT();
  const { startPlayback } = useWatchPlaybackController();
  const room = connection.room?.room_id === roomId ? connection.room : null;
  usePlayingRoomActivity(
    connection.connectionState === "connected" &&
      !connection.replacementReason &&
      room?.phase === "playing"
      ? roomId
      : null,
    roomToken,
  );
  const matches =
    room &&
    room.selected_content_id === contentId &&
    room.selected_file_id === fileId &&
    room.selected_library_id === libraryId;
  // Warm the exact query the watch route reads before changing its address.
  // Without this step the loading screen unmounts the only room socket.
  const next = useWatchDetail(
    !matches && room?.phase === "playing" && !connection.replacementReason
      ? room.selected_content_id
      : undefined,
    room?.selected_file_id,
    room?.selected_library_id,
  );
  const handled = useRef<number | null>(null);
  const leaving = useRef(false);
  const changingTitle = useRef<{ revision: number; contentId?: string } | null>(null);
  useEffect(() => {
    if (connection.replacementReason) return;
    // A guest can receive a lobby snapshot before the socket negotiates
    // countdown support. Keep the connection until the room confirms its state.
    if (!connection.closedReason && room?.phase === "lobby" && room.preparation_pending) return;
    if (connection.closedReason || room?.phase === "lobby" || room?.phase === "ended") {
      if (!leaving.current) {
        leaving.current = true;
        // Only the confirmed cancellation for this selection may open the
        // shelf. A later title, disconnect or replacement must not inherit it.
        const request = changingTitle.current;
        const openPicker =
          request &&
          !connection.closedReason &&
          room?.phase === "lobby" &&
          room.selection_revision === request.revision + 1 &&
          room.selected_content_id === request.contentId;
        if (openPicker) void onExit(undefined, "changeTitle");
        else void onExit();
      }
      return;
    }
    if (
      !room ||
      matches ||
      !room.selected_content_id ||
      !roomId ||
      !roomToken ||
      !next.data ||
      handled.current === room.selection_revision
    )
      return;
    handled.current = room.selection_revision;
    startPlayback(
      {
        contentId: room.selected_content_id,
        fileId: room.selected_file_id,
        libraryId: room.selected_library_id,
        roomId,
        roomToken,
        restart: true,
      },
      "automatic",
    );
  }, [
    connection.closedReason,
    connection.replacementReason,
    matches,
    next.data,
    onExit,
    room,
    roomId,
    roomToken,
    startPlayback,
  ]);
  // A release snapshot precedes its Play command. Keep the cover until
  // the new anchor becomes effective. Only the transport drives the video.
  const [held, setHeld] = useState<{ revision: number; transition: PartyTransition } | null>(null);
  if (room?.up_next && room.up_next !== held?.transition) {
    setHeld({ revision: room.selection_revision, transition: room.up_next });
  }
  const releaseAt =
    room &&
    !room.up_next &&
    room.playback_state === "playing" &&
    held?.revision === room.selection_revision
      ? room.anchor_updated_at
      : null;
  useEffect(() => {
    if (!held || room?.up_next) return;
    const delay = releaseAt
      ? Date.parse(releaseAt) - Date.now() - connection.serverTimeOffsetMs
      : 0;
    const timer = window.setTimeout(() => setHeld(null), Math.max(0, delay));
    return () => window.clearTimeout(timer);
  }, [held, room?.up_next, releaseAt, connection.serverTimeOffsetMs]);

  if (connection.replacementReason && !matches) {
    return (
      <div className="hud fixed inset-0 z-50 flex flex-col items-center justify-center gap-4 bg-black text-white">
        <p>{connection.replacementReason}</p>
        <button type="button" className="hud-primary-btn" onClick={connection.rejoinRoom}>
          {t("web.player.room.rejoin")}
        </button>
        <button type="button" className="hud-secondary-btn" onClick={() => void onExit()}>
          {t("player.goBack")}
        </button>
      </div>
    );
  }
  if (!matches && next.isError) {
    return (
      <div className="hud fixed inset-0 z-50 flex flex-col items-center justify-center gap-4 bg-black text-white">
        <p role="alert">{t("web.player.watch.titleUnavailable")}</p>
        <button type="button" className="hud-primary-btn" onClick={() => void onExit()}>
          {t("player.goBack")}
        </button>
      </div>
    );
  }
  if (!room || room.phase !== "playing")
    return (
      <PlayerLoadingCover label={t("web.player.watch.preparing")} className="fixed inset-0 z-50" />
    );
  const transition = connection.replacementReason
    ? undefined
    : (room.up_next ?? (releaseAt ? held?.transition : undefined));
  const series = matches ? props.seriesContext?.seriesTitle : next.data?.series_title;
  const ctx = matches ? props.seriesContext : null;
  const title = matches
    ? episodeName(t, ctx?.currentEpisode, props.title)
    : episodeName(t, next.data?.episode_number, next.data?.title);
  const code = ctx
    ? formatEpisodeLabel({
        season_number: ctx.currentSeason,
        episode_number: ctx.currentEpisode,
        episode_labels: ctx.episodeLabels,
        air_date: ctx.currentAirDate,
      })
    : !matches && next.data?.season_number != null && next.data.episode_number != null
      ? formatEpisodeLabel({
          ...next.data,
          season_number: next.data.season_number,
          episode_number: next.data.episode_number,
        })
      : undefined;
  return (
    <>
      {matches ? (
        <div inert={!!transition}>
          <Player
            key={room.selection_revision}
            {...props}
            initialPosition={room.anchor_position_seconds}
            forceInitialPosition
          />
        </div>
      ) : !transition ? (
        <PlayerLoadingCover
          label={t("web.player.watch.preparing")}
          className="fixed inset-0 z-50"
        />
      ) : null}
      {transition ? (
        <PartyCountdown
          key={transition.transition_id}
          connection={connection}
          transition={transition}
          title={title || t("watchParty.next.preparing")}
          subtitle={[series, code].filter(Boolean).join(" · ")}
          starting={!!releaseAt}
          onChangeTitle={() => {
            changingTitle.current = {
              revision: room.selection_revision,
              contentId: room.selected_content_id,
            };
          }}
          onExit={() => void onExit()}
        />
      ) : null}
    </>
  );
}
