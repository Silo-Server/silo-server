import { useCallback, useEffect, useRef, useState } from "react";
import { seatEndReason, type PartyGuestEndReason } from "@/api/v2/partyGuest";
import type { PartyGuestError } from "@/api/v2/partyGuest";
import { Button } from "@/components/ui/button";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useLinkToken } from "@/hooks/useLinkToken";
import { useT } from "@/i18n";
import { clearSeat, confirmClaim, loadSeat, type PartyGuestSeat } from "@/lib/partyGuestSeat";
import { DEFAULT_SUBTITLE_APPEARANCE } from "@/lib/subtitleAppearance";
import { GuestCard } from "./GuestCard";
import { GuestEnded } from "./GuestEnded";
import { GuestLobby } from "./GuestLobby";
import { GuestPlayer, type GuestTrackChoice } from "./GuestPlayer";
import { InvalidInvite, JoinForm } from "./JoinForm";
import { useGuestRoomConnection } from "./useGuestRoomConnection";
import { useLeaveParty } from "./useLeaveParty";

/**
 * A Watch Party for someone without an account. An invitation in the address
 * asks for a name first; without one, or with the one it came from, the place
 * this browser already holds opens the party again.
 */
export default function PartyGuestPage() {
  const t = useT();
  useDocumentTitle(t("web.partyGuest.documentTitle"));
  const inviteToken = useLinkToken();
  const [seat, setSeat] = useState<PartyGuestSeat | null>(() => {
    const stored = loadSeat();
    return !inviteToken || stored?.invite === inviteToken ? stored : null;
  });
  const [ended, setEnded] = useState<PartyGuestEndReason | null>(null);
  const leave = useLeaveParty();

  if (ended) return <GuestEnded reason={ended} />;
  if (seat) {
    return (
      <GuestParty
        key={seat.pass}
        pass={seat.pass}
        onLeave={() => {
          leave(seat.pass);
          clearSeat(seat.pass);
          setEnded("left");
        }}
        onEnded={(reason) => {
          clearSeat(seat.pass);
          setEnded(reason);
        }}
      />
    );
  }
  if (!inviteToken) return <InvalidInvite />;
  return (
    <JoinForm
      inviteToken={inviteToken}
      onJoined={(joined) => {
        const previous = loadSeat();
        confirmClaim(joined);
        if (previous && previous.pass !== joined.pass) leave(previous.pass);
        setSeat(joined);
      }}
      onReturn={setSeat}
    />
  );
}

/** How soon a refused or ended stream may start again, once the room moved on. */
const RESTART_AFTER_MS = 1_000;
/** The same when the room says nothing new. */
const RESTART_WITHOUT_NEWS_MS = 5_000;

function GuestParty({
  pass,
  onLeave,
  onEnded,
}: {
  pass: string;
  onLeave: () => void;
  onEnded: (reason: PartyGuestEndReason) => void;
}) {
  const t = useT();
  const connection = useGuestRoomConnection(pass, onEnded);
  const { guestRoom, title } = connection;
  // The selection the player is up for. It stays up while the host is away,
  // when a new start would be refused.
  const [playing, setPlaying] = useState<number | null>(null);
  const [closed, setClosed] = useState<number | null>(null);
  const [attempt, setAttempt] = useState(0);
  const [held, setHeld] = useState<{ since: number; room: typeof guestRoom } | null>(null);
  const [subtitleAppearance, setSubtitleAppearance] = useState(DEFAULT_SUBTITLE_APPEARANCE);
  const [tracks, setTracks] = useState<GuestTrackChoice>({});

  const revision = guestRoom?.selection_revision ?? null;
  const inPlayback =
    guestRoom?.phase === "playing" && !guestRoom.up_next && title?.selection_revision === revision;
  const canStart = inPlayback && guestRoom.can_start && !held;
  if (playing !== null && (!inPlayback || playing !== revision)) setPlaying(null);
  else if (playing === null && canStart && closed !== revision) setPlaying(revision);

  useEffect(() => {
    if (!held) return;
    const wait = held.room === guestRoom ? RESTART_WITHOUT_NEWS_MS : RESTART_AFTER_MS;
    const timer = window.setTimeout(
      () => setHeld(null),
      Math.max(0, held.since + wait - Date.now()),
    );
    return () => window.clearTimeout(timer);
  }, [held, guestRoom]);

  const guestRoomRef = useRef(guestRoom);
  useEffect(() => {
    guestRoomRef.current = guestRoom;
  }, [guestRoom]);
  const handleRefused = useCallback(
    (error: PartyGuestError) => {
      const reason = seatEndReason(error);
      if (reason) {
        onEnded(reason);
        return;
      }
      if (
        error.type === "watch_party_guest_not_ready" ||
        (error.type === "playback_session_ended" && error.reason === "watch_party")
      ) {
        // The party moved on. Wait in the lobby and follow the room from there.
        setHeld({ since: Date.now(), room: guestRoomRef.current });
        setPlaying(null);
      }
    },
    [onEnded],
  );

  if (connection.replacementReason) {
    return (
      <GuestCard title={connection.replacementReason}>
        <Button type="button" className="w-full" onClick={connection.rejoinRoom}>
          {t("web.partyGuest.useHere")}
        </Button>
      </GuestCard>
    );
  }
  if (playing !== null && playing === revision && inPlayback) {
    return (
      <GuestPlayer
        key={`${playing}:${attempt}`}
        pass={pass}
        title={title}
        connection={connection}
        tracks={tracks}
        onTracksChange={(change) => setTracks((current) => ({ ...current, ...change }))}
        subtitleAppearance={{ value: subtitleAppearance, onChange: setSubtitleAppearance }}
        onRefused={handleRefused}
        onRetry={() => setAttempt((count) => count + 1)}
        onExit={() => {
          setClosed(playing);
          setPlaying(null);
        }}
      />
    );
  }
  return (
    <GuestLobby
      connection={connection}
      onRejoin={canStart && closed === revision ? () => setClosed(null) : undefined}
      onLeave={onLeave}
    />
  );
}
