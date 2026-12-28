import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  GUEST_SOCKET_PROTOCOL,
  mintGuestSocketTicket,
  openGuestSocket,
  partyGuestEndReason,
  readGuestSession,
  seatEndReason,
  type PartyGuestEndReason,
  type PartyGuestRoom,
  type PartyGuestTitle,
} from "@/api/v2/partyGuest";
import { t } from "@/i18n";
import type { WatchTogetherRoomSnapshot, WatchTogetherTransportCommand } from "@/lib/watchTogether";
import type {
  WatchTogetherConnectionState,
  WatchTogetherRoomConnectionResult,
} from "@/player/hooks/useWatchTogetherRoomConnection";
import {
  addRoomClockSample,
  roomClockOffsetMs,
  roomClockPingDelayMs,
  roomClockSample,
  roomClockStepped,
  type RoomClockSample,
} from "@/player/utils/roomClock";

const RECONNECT_DELAYS_MS = [500, 1_000, 2_000, 5_000];
const TITLE_RETRY_MS = 2_000;

export interface GuestRoomConnection extends WatchTogetherRoomConnectionResult {
  guestRoom: PartyGuestRoom | null;
  /** What the party plays or is about to; null until read, or when nothing is chosen. */
  title: PartyGuestTitle | null;
}

/**
 * Whether both show the same title. Only a start gives a selection its own
 * revision: in the lobby the host changes what is next under the old one.
 */
function sameSelection(a: PartyGuestRoom, b: PartyGuestRoom): boolean {
  return (
    a.selection_revision === b.selection_revision &&
    (a.generation === b.generation || (a.phase === "playing" && b.phase === "playing"))
  );
}

/** The room as the player's room hooks know it, for a member who may change nothing. */
function memberView(room: PartyGuestRoom): WatchTogetherRoomSnapshot {
  return {
    room_id: room.room_id,
    phase: room.phase,
    playback_state: room.playback_state,
    selection_mode: "host_pick",
    selection_revision: room.selection_revision,
    code: "",
    guest_control_policy: "host_only",
    is_paused: room.is_paused,
    anchor_position_seconds: room.anchor_position_seconds,
    anchor_updated_at: room.anchor_updated_at,
    generation: room.generation,
    member_count: room.members.length,
    host_connected: room.host_connected,
    self_role: "guest",
    self_can_control_transport: false,
    self_can_manage_room: false,
    self_can_seek: false,
    up_next: room.up_next && {
      transition_id: "",
      starts_at: room.up_next.starts_at,
      ready_count: 0,
      participant_count: 0,
    },
    self_ignore_wait: room.self_ignore_wait,
    attached_session_id: room.attached_session_id,
    members: room.members.map((member, index) => ({
      user_id: 0,
      profile_id: String(index),
      connected: true,
      ...member,
    })),
  };
}

const refuseHostAction = () => Promise.reject(new Error("Only the host can do this"));

const HOST_ACTIONS = {
  updatePolicy: refuseHostAction,
  selectItem: refuseHostAction,
  fallbackSource: refuseHostAction,
  stageItem: refuseHostAction,
  startPlayback: refuseHostAction,
  stopPlayback: refuseHostAction,
  updateSelectionMode: refuseHostAction,
  setLobbyReady: () => ({ ok: false }),
  closeRoom: refuseHostAction,
  createSuggestion: refuseHostAction,
  deleteSuggestion: refuseHostAction,
  vote: refuseHostAction,
  unvote: refuseHostAction,
  promoteSuggestion: refuseHostAction,
};

/**
 * A guest's live connection to the party, in the shape the player's room hooks
 * use for members. `onEnded` hears once that the guest's place is gone.
 */
export function useGuestRoomConnection(
  pass: string,
  onEnded: (reason: PartyGuestEndReason) => void,
): GuestRoomConnection {
  const [connectionState, setConnectionState] =
    useState<WatchTogetherConnectionState>("disconnected");
  const [guestRoom, setGuestRoom] = useState<PartyGuestRoom | null>(null);
  const [title, setTitle] = useState<PartyGuestTitle | null>(null);
  const [replaced, setReplaced] = useState(false);
  const [rejoinAttempt, setRejoinAttempt] = useState(0);
  const [transportCommand, setTransportCommand] = useState<WatchTogetherTransportCommand | null>(
    null,
  );
  const [serverTimeOffsetMs, setServerTimeOffsetMs] = useState(0);
  const socketRef = useRef<WebSocket | null>(null);
  const clockSamplesRef = useRef<RoomClockSample[]>([]);
  const onEndedRef = useRef(onEnded);
  useEffect(() => {
    onEndedRef.current = onEnded;
  }, [onEnded]);

  useEffect(() => {
    let disposed = false;
    let attempt = 0;
    let connectionSamples = 0;
    let reconnectTimer: number | undefined;
    let pingTimer: number | undefined;
    let titleTimer: number | undefined;
    // The newest room seen, and the one whose title was last asked for.
    let newest: PartyGuestRoom | null = null;
    let titleFor: PartyGuestRoom | null = null;

    const stop = () => {
      disposed = true;
      window.clearTimeout(reconnectTimer);
      window.clearTimeout(pingTimer);
      window.clearTimeout(titleTimer);
      const socket = socketRef.current;
      socketRef.current = null;
      socket?.close();
      setTransportCommand(null);
      setConnectionState("disconnected");
    };

    const end = (reason: PartyGuestEndReason) => {
      if (disposed) return;
      stop();
      onEndedRef.current(reason);
    };

    const applyRoom = (room: PartyGuestRoom) => {
      if (newest && newest.generation > room.generation) return;
      newest = room;
      setGuestRoom(room);
      if (!titleFor || !sameSelection(titleFor, room)) void readTitle();
    };

    // The snapshot names only the selection; what it is comes from the session.
    async function readTitle() {
      window.clearTimeout(titleTimer);
      const asked = newest;
      titleFor = asked;
      try {
        const session = await readGuestSession(pass);
        if (disposed) return;
        // A later selection's read owns the title by now.
        if (titleFor !== asked) return;
        if (
          newest &&
          newest.generation > session.room.generation &&
          !sameSelection(newest, session.room)
        ) {
          // Another server answered from before the change; ask again shortly.
          titleTimer = window.setTimeout(() => void readTitle(), TITLE_RETRY_MS);
          return;
        }
        titleFor = session.room;
        setTitle(session.title ?? null);
        applyRoom(session.room);
      } catch (error) {
        if (disposed) return;
        const reason = seatEndReason(error);
        if (reason) {
          end(reason);
          return;
        }
        titleTimer = window.setTimeout(() => void readTitle(), TITLE_RETRY_MS);
      }
    }

    const schedulePing = () => {
      window.clearTimeout(pingTimer);
      pingTimer = window.setTimeout(sendPing, roomClockPingDelayMs(connectionSamples));
    };

    function sendPing() {
      const socket = socketRef.current;
      if (disposed || socket?.readyState !== WebSocket.OPEN) return;
      socket.send(JSON.stringify({ type: "ping", client_sent_at: new Date().toISOString() }));
      schedulePing();
    }

    const recordClockSample = (sample: RoomClockSample) => {
      const delayBefore = roomClockPingDelayMs(connectionSamples);
      if (roomClockStepped(clockSamplesRef.current, sample)) connectionSamples = 0;
      connectionSamples += 1;
      clockSamplesRef.current = addRoomClockSample(clockSamplesRef.current, sample);
      const offset = roomClockOffsetMs(clockSamplesRef.current);
      if (offset !== null) setServerTimeOffsetMs(offset);
      if (roomClockPingDelayMs(connectionSamples) !== delayBefore) schedulePing();
    };

    const scheduleReconnect = () => {
      if (disposed) return;
      const delay = RECONNECT_DELAYS_MS[Math.min(attempt, RECONNECT_DELAYS_MS.length - 1)];
      attempt += 1;
      reconnectTimer = window.setTimeout(() => void connect(), delay);
    };

    async function connect() {
      setConnectionState("connecting");
      let socket: WebSocket;
      try {
        const { ticket } = await mintGuestSocketTicket(pass);
        if (disposed) return;
        socket = openGuestSocket(ticket);
      } catch (error) {
        if (disposed) return;
        const reason = seatEndReason(error);
        if (reason) end(reason);
        else scheduleReconnect();
        return;
      }
      socketRef.current = socket;
      const current = () => !disposed && socketRef.current === socket;

      socket.addEventListener("open", () => {
        if (!current() || socket.protocol !== GUEST_SOCKET_PROTOCOL) {
          socket.close();
          return;
        }
        attempt = 0;
        connectionSamples = 0;
        setConnectionState("connected");
        sendPing();
      });

      socket.addEventListener("message", (event) => {
        if (!current()) return;
        let message: Record<string, unknown>;
        try {
          message = JSON.parse(String(event.data)) as Record<string, unknown>;
        } catch {
          return;
        }
        switch (message.type) {
          case "snapshot":
            if (message.room) applyRoom(message.room as PartyGuestRoom);
            return;
          case "transport_command":
            if (message.command) {
              setTransportCommand(message.command as WatchTogetherTransportCommand);
            }
            return;
          case "guest_ended":
            end(partyGuestEndReason(message.reason));
            return;
          case "connection_replaced":
            stop();
            setReplaced(true);
            return;
          case "room_closed":
            // The next ticket request says how this guest's place ended.
            socket.close();
            return;
          case "pong": {
            const sample = roomClockSample(
              Date.parse(String(message.client_sent_at)),
              Date.parse(String(message.server_received_at)),
              Date.parse(String(message.server_sent_at)),
              Date.now(),
            );
            if (sample) recordClockSample(sample);
            return;
          }
          case "error":
            console.warn("[watch-party]", message.code ?? "error", message.message ?? "");
            return;
          default:
        }
      });

      socket.addEventListener("close", () => {
        if (!current()) return;
        socketRef.current = null;
        window.clearTimeout(pingTimer);
        // A command belongs to the connection that delivered it; the server
        // sends a fresh one once the player attaches again.
        setTransportCommand(null);
        setConnectionState("disconnected");
        scheduleReconnect();
      });
      socket.addEventListener("error", () => {
        if (current()) socket.close();
      });
    }

    void readTitle();
    void connect();
    return stop;
  }, [pass, rejoinAttempt]);

  const sendRoomMessage = useCallback((message: Record<string, unknown>) => {
    const socket = socketRef.current;
    if (socket?.readyState !== WebSocket.OPEN) return { ok: false };
    socket.send(JSON.stringify(message));
    return { ok: true };
  }, []);

  const rejoinRoom = useCallback(() => {
    setReplaced(false);
    // The party may have moved on while the other tab had the place.
    setGuestRoom(null);
    setTitle(null);
    setRejoinAttempt((attempt) => attempt + 1);
  }, []);

  const room = useMemo(() => guestRoom && memberView(guestRoom), [guestRoom]);

  return useMemo(
    () => ({
      ...HOST_ACTIONS,
      guestRoom,
      title,
      connectionState,
      room,
      suggestions: [],
      closedReason: null,
      replacementReason: replaced ? t("web.partyGuest.replaced") : null,
      rejoinRoom,
      transportCommand,
      serverTimeOffsetMs,
      sendRoomMessage,
    }),
    [
      connectionState,
      guestRoom,
      rejoinRoom,
      replaced,
      room,
      sendRoomMessage,
      serverTimeOffsetMs,
      title,
      transportCommand,
    ],
  );
}
