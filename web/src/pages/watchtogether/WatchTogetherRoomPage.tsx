import {
  useGuestInvitesAllowed,
  usePartyUpgrades,
} from "@/components/watchtogether/usePartyUpgrades";
import { PartyOptions } from "@/components/watchtogether/PartyOptions";
import { captureSuggestionDraft } from "@/api/v2/watchTogetherSuggestionCreate";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useLocation, useNavigate, useParams, useSearchParams } from "react-router";
import { UserPlus, Users } from "lucide-react";
import { toast } from "sonner";
import { ApiClientError, getAuthContextVersion, StaleApiRequestContextError } from "@/api/client";
import { Button } from "@/components/ui/button";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useOptionalAuth } from "@/hooks/useAuth";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { englishText, useT, type Translate } from "@/i18n";
import { episodeName } from "@/lib/episodeCardLabels";
import {
  copyWatchTogetherInvite,
  endWatchTogetherRoom,
  setWatchTogetherGuestControl,
} from "@/lib/watchTogetherActions";
import { isRoomStaged, type WatchTogetherSuggestion } from "@/lib/watchTogether";
import { storage } from "@/utils/storage";
import { useWatchPlaybackController } from "@/playback/watchPlaybackContext";
import { useWatchTogetherRoomConnection } from "@/player/hooks/useWatchTogetherRoomConnection";
import { useActivityFeed } from "./hooks/useActivityFeed";
import { leaveRecentRoom, markRecentRoomEnded, rememberRecentRoom } from "./hooks/useRecentRooms";
import { useRoomActions } from "./hooks/useRoomActions";
import { memberKey } from "./room/members";
import { RoomRail } from "./room/RoomRail";
import { RoomStatusStrip } from "./room/RoomStatusStrip";
import { GuestInvites } from "./room/stage/GuestInvites";
import { LobbyEmptyStage, LobbyStagedStage, LobbySuggestions } from "./room/stage/LobbyStage";
import { PlayingStage } from "./room/stage/PlayingStage";
import { VotingStage } from "./room/stage/VotingStage";
import { BrowseShelf, type BrowseSelection } from "./room/browse/BrowseShelf";
import { CandidateStage, type CandidateChoice } from "./room/browse/CandidateStage";
import { itemHeadline } from "./room/stage/StagedHero";
import { motionScrollBehavior } from "@/hooks/usePrefersReducedMotion";

function describeRoomError(error: unknown, t: Translate) {
  if (error === "not_found") return t("web.watchTogether.common.roomNotFound");
  if (error === "ended") return t("web.watchTogether.room.ended");
  if (error === "forbidden") return t("web.watchTogether.room.forbidden");
  if (error === "host_left" || error === "room_closed") return t("web.watchTogether.room.closed");
  if (error instanceof ApiClientError) {
    if (error.status === 404) return t("web.watchTogether.common.roomNotFound");
    if (error.status === 410) return t("web.watchTogether.common.roomInactive");
    return error.message;
  }
  return error instanceof Error ? error.message : t("web.watchTogether.room.unavailable");
}

type WatchTogetherRoomLocationState = {
  openPartyPicker?: boolean;
  suppressAutoStartSelection?: { contentId: string; fileId?: number; libraryId?: number };
  /** Set by the detail-page sheet in vote mode: the item becomes the first suggestion. */
  suggestFirst?: {
    content_id: string;
    content_type: "movie" | "episode";
    title: string;
    subtitle: string;
    poster_url: string;
  };
};

function RoomTerminalState({
  title,
  description,
  children,
}: {
  title: string;
  description: string;
  children?: React.ReactNode;
}) {
  return (
    <div
      role="alert"
      className="mx-auto flex w-full max-w-5xl flex-col items-center gap-3 px-6 py-24 text-center"
    >
      <div className="bg-surface flex size-16 items-center justify-center rounded-2xl border border-white/10">
        <Users className="text-muted-foreground size-7" />
      </div>
      <h1 className="mt-2 text-xl font-semibold tracking-tight">{title}</h1>
      <p className="text-muted-foreground max-w-sm text-sm">{description}</p>
      <div className="mt-3 flex items-center gap-2">{children}</div>
    </div>
  );
}

/**
 * The room: a persistent stage on the left that changes with the phase, the
 * browse shelf under it, and a people/activity rail on the right. Browsing
 * puts a candidate on the stage; confirming there stages or suggests it.
 */
export default function WatchTogetherRoomPage() {
  const t = useT();
  useDocumentTitle(t("watchParty.title"));
  const { roomId } = useParams<{ roomId: string }>();
  const location = useLocation();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const roomToken = searchParams.get("room_token");
  const auth = useOptionalAuth();
  const userId = auth?.user?.id;
  const profileId = auth?.profile?.id;
  const playbackController = useWatchPlaybackController();
  const activePlaybackRequest = playbackController.state.request;
  // While the player is in the foreground for this same room it owns the
  // socket; a second connection here would double every dispatch.
  const suppressRoomConnection =
    playbackController.state.mode === "foreground" &&
    activePlaybackRequest?.roomId === roomId &&
    activePlaybackRequest?.roomToken === roomToken;
  const partyUpgrades = usePartyUpgrades(!!roomId && !!roomToken);
  const connection = useWatchTogetherRoomConnection({
    partyUpgrades,
    roomId: suppressRoomConnection ? null : roomId,
    roomToken: suppressRoomConnection ? null : roomToken,
  });
  const room = connection.room;
  const actions = useRoomActions(connection);
  const entries = useActivityFeed(
    room,
    connection.suggestions,
    connection.connectionState,
    Date.now,
    connection.partyUpgrades,
    connection.activities,
  );
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, []);

  const [candidate, setCandidate] = useState<BrowseSelection | null>(null);
  const [ending, setEnding] = useState(false);
  const [busySuggestion, setBusySuggestion] = useState<string | null>(null);

  const isHost = room?.self_can_manage_room === true;
  const canInviteGuests = useGuestInvitesAllowed(isHost);
  const [guestsOpen, setGuestsOpen] = useState(false);
  const isVote = room?.selection_mode === "vote";
  const isPlaying = room?.phase === "playing";
  const staged = isRoomStaged(room);
  const currentProfileId = storage.get(storage.KEYS.PROFILE_ID) ?? "";
  const memberNames = useMemo(
    () => new Map((room?.members ?? []).map((m) => [memberKey(m), m.display_name])),
    [room?.members],
  );

  // Guests have no watch history, so what people have seen leaves them out.
  const viewers = useMemo(
    () => (room?.members ?? []).filter((member) => !member.is_guest),
    [room?.members],
  );

  // Remember the room for the hub and the detail page; forget it when it ends.
  const stagedDetail = useCatalogItemDetail(room?.selected_content_id, room?.selected_library_id);
  useEffect(() => {
    if (!room || !roomToken || !auth?.user || !auth.profile) return;
    rememberRecentRoom({
      room,
      token: roomToken,
      userId: auth.user.id,
      profileId: auth.profile.id,
      // Stored with the room, so English like the title the start sheet stores.
      title: stagedDetail.data ? itemHeadline(stagedDetail.data, englishText) : undefined,
    });
  }, [room, roomToken, auth?.user, auth?.profile, stagedDetail.data]);
  useEffect(() => {
    if (roomId && connection.closedReason && userId != null && profileId) {
      markRecentRoomEnded({
        room_id: roomId,
        user_id: userId,
        profile_id: profileId,
      });
    }
  }, [roomId, connection.closedReason, userId, profileId]);

  // Auto-start: when the room starts playing a new selection, enter the
  // player. Keyed on the selection revision so a lobby restage never fires.
  const lastAutoStartRevisionRef = useRef<number | null>(null);
  const suppressAutoStartSelectionRef = useRef(
    (location.state as WatchTogetherRoomLocationState | null)?.suppressAutoStartSelection ?? null,
  );
  useEffect(() => {
    suppressAutoStartSelectionRef.current =
      (location.state as WatchTogetherRoomLocationState | null)?.suppressAutoStartSelection ?? null;
  }, [location.state]);
  useEffect(() => {
    if (!room || !roomId || !roomToken || connection.replacementReason) return;
    const suppressed = suppressAutoStartSelectionRef.current;
    if (suppressed) {
      suppressAutoStartSelectionRef.current = null;
      // Exit must reach the room even if the host started another selection
      // before this first snapshot arrived. Follow subsequent starts normally.
      lastAutoStartRevisionRef.current = room.selection_revision;
      return;
    }
    if (room.phase !== "playing" || !room.selected_content_id) return;
    if (lastAutoStartRevisionRef.current === room.selection_revision) return;
    lastAutoStartRevisionRef.current = room.selection_revision;
    // Started by the room, not by a Play press on this device.
    playbackController.startPlayback(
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
  }, [connection.replacementReason, playbackController, room, roomId, roomToken]);

  // Vote mode from a detail page: the sheet could not suggest before the
  // room existed, so it hands the item over and the room suggests it once,
  // with the room proof it now has.
  const suggestFirstRef = useRef(
    (location.state as WatchTogetherRoomLocationState | null)?.suggestFirst ?? null,
  );
  useEffect(() => {
    const first = suggestFirstRef.current;
    if (
      !first ||
      !room ||
      !roomId ||
      !roomToken ||
      room.selection_mode !== "vote" ||
      connection.replacementReason
    )
      return;
    suggestFirstRef.current = null;
    const draft = captureSuggestionDraft(roomId, roomToken, {
      content_id: first.content_id,
      content_type: first.content_type,
      title: first.title,
      subtitle: first.subtitle,
      poster_url: first.poster_url,
    });
    void connection.createSuggestion(draft).catch((error: unknown) => {
      if (!(error instanceof StaleApiRequestContextError))
        toast.error(
          error instanceof Error
            ? error.message
            : t("web.watchTogether.room.firstSuggestionFailed"),
        );
    });
  }, [connection, room, roomId, roomToken, t]);

  const rejoinPlayback = useCallback(() => {
    if (!room?.selected_content_id || !roomId || !roomToken) return;
    lastAutoStartRevisionRef.current = room.selection_revision;
    playbackController.startPlayback(
      {
        contentId: room.selected_content_id,
        fileId: room.selected_file_id,
        libraryId: room.selected_library_id,
        roomId,
        roomToken,
        restart: true,
      },
      "viewer",
    );
  }, [playbackController, room, roomId, roomToken]);

  // What choosing from the shelf does: the host stages in a host-pick lobby;
  // everyone else, and everyone while voting or playing, suggests.
  const browseVerb: "stage" | "suggest" = isHost && !isVote && !isPlaying ? "stage" : "suggest";
  // A candidate belongs to one phase. Starting, stopping or switching modes
  // changes what confirming would mean, so it is dropped.
  const phaseKey = `${room?.phase ?? ""}:${room?.selection_mode ?? ""}`;
  const lastPhaseKeyRef = useRef(phaseKey);
  useEffect(() => {
    if (lastPhaseKeyRef.current !== phaseKey) {
      lastPhaseKeyRef.current = phaseKey;
      setCandidate(null);
    }
  }, [phaseKey]);
  const stageRef = useRef<HTMLDivElement | null>(null);
  // A staged lobby and a playing room fold the shelf to one line so the ready
  // check or the now-playing card owns the screen; "Change" reopens it.
  // The shelf stays mounted so folding preserves the viewer's search and filters.
  // Guests keep browsing in a staged lobby: suggesting is what they do while
  // the host decides.
  const shelfCollapsible = (staged && !isVote && isHost) || isPlaying;
  const [shelfOpen, setShelfOpen] = useState(false);
  const openPartyPicker =
    (location.state as WatchTogetherRoomLocationState | null)?.openPartyPicker === true;
  useEffect(() => {
    if (!shelfCollapsible) setShelfOpen(false);
    else if (openPartyPicker && !isPlaying) setShelfOpen(true);
  }, [shelfCollapsible, openPartyPicker, isPlaying]);
  const shelfTrigger = useRef<HTMLElement | null>(null);
  const dismissCandidate = useCallback(() => {
    setCandidate(null);
    const trigger = shelfTrigger.current;
    if (trigger?.isConnected) trigger.focus();
  }, []);
  const selectCandidate = useCallback((selection: BrowseSelection) => {
    shelfTrigger.current =
      document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setCandidate(selection);
    // On one column the stage is above the shelf: bring the candidate up so
    // its action is never below the fold.
    stageRef.current?.scrollIntoView?.({ block: "start", behavior: motionScrollBehavior() });
  }, []);

  const handleConfirm = useCallback(
    async (choice: CandidateChoice) => {
      if (!roomId || !roomToken) return;
      if (browseVerb === "stage") {
        const result = await actions.stage({
          content_id: choice.content_id,
          library_id: choice.library_id,
        });
        if (result !== null) setCandidate(null);
        return;
      }
      try {
        await connection.createSuggestion(
          captureSuggestionDraft(roomId, roomToken, {
            content_id: choice.content_id,
            content_type: choice.content_type,
            title: choice.title,
            subtitle: choice.subtitle,
            poster_url: choice.poster_url,
          }),
        );
        toast.success(
          t("web.watchTogether.room.suggested", {
            title: episodeName(t, choice.episode_number, choice.title),
          }),
        );
        setCandidate(null);
      } catch (error) {
        if (error instanceof StaleApiRequestContextError) return;
        toast.error(
          error instanceof Error ? error.message : t("web.watchTogether.common.suggestFailed"),
        );
      }
    },
    [actions, browseVerb, connection, roomId, roomToken, t],
  );

  const handleVoteToggle = useCallback(
    async (suggestion: WatchTogetherSuggestion) => {
      setBusySuggestion(suggestion.id);
      try {
        if (suggestion.voted_by_me) await connection.unvote(suggestion.id);
        else await connection.vote(suggestion.id);
      } catch (error) {
        if (!(error instanceof StaleApiRequestContextError))
          toast.error(
            error instanceof Error ? error.message : t("web.watchTogether.room.voteFailed"),
          );
      } finally {
        setBusySuggestion(null);
      }
    },
    [connection, t],
  );
  const handleDelete = useCallback(
    async (id: string) => {
      setBusySuggestion(id);
      try {
        await connection.deleteSuggestion(id);
      } catch (error) {
        if (!(error instanceof StaleApiRequestContextError))
          toast.error(
            error instanceof Error ? error.message : t("web.watchTogether.room.removeFailed"),
          );
      } finally {
        setBusySuggestion(null);
      }
    },
    [connection, t],
  );
  // Host-pick lobbies still take suggestions; the host queues one by staging
  // its item, which is the same move as picking it from the shelf.
  const lobbySuggestions =
    room && !isVote && !isPlaying ? (
      <LobbySuggestions
        suggestions={connection.suggestions}
        isHost={isHost}
        currentProfileId={currentProfileId}
        memberNames={memberNames}
        busyId={busySuggestion}
        queueing={actions.busy === "stage"}
        onQueue={(suggestion) => void actions.stage({ content_id: suggestion.content_id })}
        onDelete={(id) => void handleDelete(id)}
      />
    ) : null;
  const handleCopyInvite = useCallback(() => {
    void copyWatchTogetherInvite(room?.invite_path, room?.code).then((copied) => {
      if (!copied) toast.error(t("web.watchTogether.room.inviteNotReady"));
    });
  }, [room?.code, room?.invite_path, t]);
  const handleEnd = useCallback(async () => {
    setEnding(true);
    try {
      await endWatchTogetherRoom(connection.closeRoom);
    } finally {
      setEnding(false);
    }
  }, [connection.closeRoom]);

  if (!roomId || !roomToken) {
    return (
      <RoomTerminalState
        title={t("web.watchTogether.room.incompleteTitle")}
        description={t("web.watchTogether.room.incompleteBody")}
      >
        <Button type="button" onClick={() => navigate("/rooms")}>
          {t("watchParty.page.joinWithCode")}
        </Button>
      </RoomTerminalState>
    );
  }
  if (connection.closedReason) {
    return (
      <RoomTerminalState
        title={describeRoomError(connection.closedReason, t)}
        description={t("web.watchTogether.room.closedBody")}
      >
        <Button type="button" onClick={() => navigate("/rooms")}>
          {t("web.watchTogether.room.backToHub")}
        </Button>
      </RoomTerminalState>
    );
  }
  if (connection.replacementReason) {
    return (
      <RoomTerminalState
        title={t("web.watchTogether.room.replacedTitle")}
        description={connection.replacementReason}
      >
        <Button type="button" onClick={connection.rejoinRoom}>
          {t("web.watchTogether.room.rejoin")}
        </Button>
        <Button type="button" variant="outline" onClick={() => navigate("/rooms")}>
          {t("web.watchTogether.room.backToHub")}
        </Button>
      </RoomTerminalState>
    );
  }

  return (
    <div className="flex h-[100dvh] min-h-[32rem] flex-col">
      <RoomStatusStrip
        room={room}
        connectionState={connection.connectionState}
        isHost={isHost}
        canSwitchMode={!isPlaying}
        onSwitchMode={(mode) => void actions.switchMode(mode)}
        onLeave={() => {
          if (userId != null && profileId)
            leaveRecentRoom({ room_id: roomId, user_id: userId, profile_id: profileId });
          navigate("/rooms");
        }}
        onEnd={handleEnd}
        ending={ending}
        onCopyInvite={room?.invite_path ? handleCopyInvite : undefined}
        onInviteGuest={canInviteGuests ? () => setGuestsOpen(true) : undefined}
      />
      {room && canInviteGuests ? (
        <GuestInvites room={room} open={guestsOpen} onOpenChange={setGuestsOpen} />
      ) : null}
      <div className="flex min-h-0 flex-1 flex-col md:flex-row">
        <main className="flex min-h-0 min-w-0 flex-1 flex-col">
          <div className="overlay-scroll flex min-h-0 min-w-0 flex-1 flex-col gap-5 overflow-x-hidden overflow-y-auto px-4 py-4 sm:px-5">
            {!room ? (
              <div className="text-muted-foreground flex flex-1 items-center justify-center text-sm">
                {t("web.watchTogether.room.connecting")}
              </div>
            ) : (
              <>
                <div ref={stageRef} className="min-w-0 scroll-mt-4">
                  {candidate ? (
                    <CandidateStage
                      selection={candidate}
                      roomId={roomId}
                      roomToken={roomToken}
                      members={viewers}
                      verb={browseVerb}
                      replaces={
                        browseVerb === "stage" && staged && stagedDetail.data
                          ? itemHeadline(stagedDetail.data, t)
                          : undefined
                      }
                      busy={actions.busy === "stage"}
                      onConfirm={(choice) => void handleConfirm(choice)}
                      onDismiss={dismissCandidate}
                    />
                  ) : isPlaying && room.selected_content_id ? (
                    <PlayingStage
                      room={room}
                      suggestions={connection.suggestions}
                      serverTimeOffsetMs={connection.serverTimeOffsetMs}
                      isHost={isHost}
                      currentProfileId={currentProfileId}
                      memberNames={memberNames}
                      busyId={busySuggestion}
                      onRejoin={rejoinPlayback}
                      onStop={isHost ? () => void actions.stop() : undefined}
                      stopping={actions.busy === "stop"}
                      onVoteToggle={(s) => void handleVoteToggle(s)}
                      onDelete={(id) => void handleDelete(id)}
                    />
                  ) : isVote ? (
                    <VotingStage
                      room={room}
                      suggestions={connection.suggestions}
                      isHost={isHost}
                      currentProfileId={currentProfileId}
                      memberNames={memberNames}
                      busyId={busySuggestion}
                      promoting={actions.busy === "promote"}
                      onVoteToggle={(s) => void handleVoteToggle(s)}
                      onPromote={(id) => void actions.promote(id)}
                      onDelete={(id) => void handleDelete(id)}
                      onCopyInvite={handleCopyInvite}
                      showLegacyControls={!connection.partyUpgrades}
                      onSetPolicy={(policy) =>
                        void setWatchTogetherGuestControl(connection.updatePolicy, policy)
                      }
                    />
                  ) : staged ? (
                    <div className="flex flex-col gap-4">
                      <LobbyStagedStage
                        room={room}
                        isHost={isHost}
                        busy={actions.busy !== null}
                        onStart={() => void actions.start()}
                        showLegacyControls={!connection.partyUpgrades}
                        onResume={
                          connection.partyUpgrades
                            ? () => {
                                if (
                                  !connection.sendRoomMessage({ type: "party_start", resume: true })
                                    .ok
                                )
                                  toast.error(t("web.watchTogether.actions.startFailed"));
                              }
                            : undefined
                        }
                        onChange={() => setShelfOpen(true)}
                        onSetReady={(ready) => actions.setReady(ready)}
                        onCopyInvite={handleCopyInvite}
                        onSetPolicy={(policy) =>
                          void setWatchTogetherGuestControl(connection.updatePolicy, policy)
                        }
                      />
                      {lobbySuggestions}
                    </div>
                  ) : (
                    <div className="flex flex-col gap-4">
                      <LobbyEmptyStage
                        room={room}
                        isHost={isHost}
                        onOpenVoting={() => void actions.switchMode("vote")}
                      />
                      {lobbySuggestions}
                    </div>
                  )}
                </div>
                {connection.partyUpgrades && !candidate && !room.up_next ? (
                  <div className="surface-panel-subtle rounded-xl px-4 py-3 text-sm">
                    <PartyOptions
                      room={room}
                      sendRoomMessage={connection.sendRoomMessage}
                      disabled={connection.connectionState !== "connected"}
                    />
                  </div>
                ) : null}
                {/* The strip has no room for this on a phone. */}
                {canInviteGuests ? (
                  <Button
                    type="button"
                    variant="outline"
                    className="self-start sm:hidden"
                    onClick={() => setGuestsOpen(true)}
                  >
                    <UserPlus className="size-4" />
                    {t("web.watchTogether.guests.invite")}
                  </Button>
                ) : null}
                <BrowseShelf
                  key={JSON.stringify([roomId, userId, profileId, getAuthContextVersion()])}
                  connected={connection.connectionState === "connected"}
                  setPickerHidden={connection.setPickerHidden}
                  roomId={roomId}
                  roomToken={roomToken}
                  members={viewers}
                  selectedId={
                    candidate?.card.content_id ?? (staged ? room.selected_content_id : undefined)
                  }
                  verb={browseVerb === "stage" ? "pick" : "suggest"}
                  collapsible={shelfCollapsible}
                  collapsedLabel={
                    isPlaying
                      ? t("web.watchTogether.room.suggestAfter")
                      : t("web.watchTogether.room.changeUpNext")
                  }
                  open={shelfOpen}
                  focusSearch={openPartyPicker && !isPlaying && (!shelfCollapsible || shelfOpen)}
                  onOpenChange={setShelfOpen}
                  onSelect={selectCandidate}
                />
              </>
            )}
          </div>
        </main>
        <RoomRail
          room={room}
          entries={entries}
          now={now}
          footer={
            isHost
              ? t("web.watchTogether.room.hostFooter")
              : room
                ? t("web.watchTogether.room.guestFooter", {
                    host:
                      room.members?.find((m) => m.is_host)?.display_name ??
                      t("web.watchTogether.room.unknownHost"),
                    policy: room.guests_can_seek
                      ? t("watchParty.next.sharedControls")
                      : room.guest_control_policy === "guest_play_pause"
                        ? t("web.watchTogether.common.policyGuestPlayPause")
                        : t("web.watchTogether.common.policyHostOnly"),
                  })
                : undefined
          }
        />
      </div>
    </div>
  );
}
