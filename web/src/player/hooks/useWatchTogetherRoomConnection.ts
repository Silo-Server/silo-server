import {
  fallbackRoomSource,
  type SourceFallbackRequest,
} from "@/api/v2/watchTogetherSourceFallback";
import { useOptionalAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";
import {
  mintRoomSocketTicket,
  roomSocketURL,
  writePickerVisibility,
} from "@/api/v2/watchTogetherSocket";
import type { SuggestionCreationDraft } from "@/api/v2/watchTogetherSuggestionCreate";
import { V2ProblemError, type V2OperationKey } from "@/api/v2/request";
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import {
  addRoomClockSample,
  roomClockOffsetMs,
  roomClockPingDelayMs,
  roomClockSample,
  roomClockStepped,
  type RoomClockSample,
} from "../utils/roomClock";
import {
  ApiClientError,
  StaleApiRequestContextError,
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
} from "@/api/client";
import {
  closeWatchTogetherRoom,
  createWatchTogetherSuggestion,
  deleteWatchTogetherSuggestion,
  type GuestControlPolicy,
  type PartyActivity,
  getWatchTogetherRoom,
  listWatchTogetherSuggestions,
  promoteWatchTogetherSuggestion,
  selectWatchTogetherRoomItem,
  stageWatchTogetherRoomItem,
  startWatchTogetherRoomPlayback,
  stopWatchTogetherRoomPlayback,
  updateWatchTogetherRoomSelectionMode,
  type SelectWatchTogetherRoomItemInput,
  type WatchTogetherSelectionMode,
  unvoteWatchTogetherSuggestion,
  updateWatchTogetherRoomPolicy,
  voteWatchTogetherSuggestion,
  type WatchTogetherTransportCommand,
  type WatchTogetherRoomSnapshot,
  type WatchTogetherSuggestion,
} from "@/lib/watchTogether";

export type WatchTogetherConnectionState = "disconnected" | "connecting" | "connected";

interface UseWatchTogetherRoomConnectionOptions {
  roomId?: string | null;
  roomToken?: string | null;
  partyUpgrades?: boolean;
}

interface SendRoomMessageResult {
  ok: boolean;
}

export interface WatchTogetherRoomConnectionResult {
  partyUpgrades?: boolean;
  activities?: PartyActivity[];
  setPickerHidden?: (
    type: "hide_personal" | "hide_together",
    contentId: string,
    hidden: boolean,
  ) => Promise<boolean | null>;
  connectionState: WatchTogetherConnectionState;
  room: WatchTogetherRoomSnapshot | null;
  suggestions: WatchTogetherSuggestion[];
  closedReason: string | null;
  replacementReason: string | null;
  rejoinRoom: () => void;
  transportCommand: WatchTogetherTransportCommand | null;
  serverTimeOffsetMs: number;
  sendRoomMessage: (message: Record<string, unknown>) => SendRoomMessageResult;
  updatePolicy: (policy: GuestControlPolicy) => Promise<WatchTogetherRoomSnapshot | null>;
  selectItem: (
    input: SelectWatchTogetherRoomItemInput,
  ) => Promise<WatchTogetherRoomSnapshot | null>;
  fallbackSource: (input: SourceFallbackRequest) => Promise<WatchTogetherRoomSnapshot | null>;
  /** Stages content in a host-pick lobby; nothing plays until startPlayback. */
  stageItem: (input: SelectWatchTogetherRoomItemInput) => Promise<WatchTogetherRoomSnapshot | null>;
  /** Starts the staged content for everyone. */
  startPlayback: () => Promise<WatchTogetherRoomSnapshot | null>;
  /** Stops playback for everyone; the room returns to the lobby, still staged. */
  stopPlayback: () => Promise<WatchTogetherRoomSnapshot | null>;
  /** Switches a lobby between host picks and voting. */
  updateSelectionMode: (
    mode: WatchTogetherSelectionMode,
  ) => Promise<WatchTogetherRoomSnapshot | null>;
  /** Marks this member ready (or not) in the lobby. Sent over the socket and shared across API servers. */
  setLobbyReady: (ready: boolean) => SendRoomMessageResult;
  closeRoom: () => Promise<void>;
  createSuggestion: (draft: SuggestionCreationDraft) => Promise<void>;
  deleteSuggestion: (suggestionId: string) => Promise<void>;
  vote: (suggestionId: string) => Promise<void>;
  unvote: (suggestionId: string) => Promise<void>;
  promoteSuggestion: (suggestionId: string) => Promise<WatchTogetherRoomSnapshot | null>;
}

const reconnectDelays = [500, 1_000, 2_000, 5_000];

// A 409 from the room read means the room has ended.
const ROOM_READ: V2OperationKey = "GET /api/v2/watch-together/rooms/{room_id}";

/**
 * Maps a room-fetch failure to a terminal closed reason. Returns null for
 * transient errors (network, 5xx) so the reconnect loop keeps retrying.
 */
function closedReasonFromRoomFetchError(error: unknown): string | null {
  if (!(error instanceof ApiClientError) && !(error instanceof V2ProblemError)) {
    return null;
  }
  switch (error.status) {
    case 404:
      return "not_found";
    case 410:
      return "ended";
    case 409:
      return error instanceof V2ProblemError && error.operationId === ROOM_READ ? "ended" : null;
    case 403:
      return "forbidden";
    default:
      return null;
  }
}

export function useWatchTogetherRoomConnection({
  roomId,
  roomToken,
  partyUpgrades = false,
}: UseWatchTogetherRoomConnectionOptions): WatchTogetherRoomConnectionResult {
  const [connectionState, setConnectionState] =
    useState<WatchTogetherConnectionState>("disconnected");
  const [room, setRoom] = useState<WatchTogetherRoomSnapshot | null>(null);
  const [suggestions, setSuggestions] = useState<WatchTogetherSuggestion[]>([]);
  const [closedReason, setClosedReason] = useState<string | null>(null);
  const t = useT();
  // reason is the server's text; null shows the default message.
  const [replacement, setReplacement] = useState<{ scope: string; reason: string | null } | null>(
    null,
  );
  const [rejoinAttempt, setRejoinAttempt] = useState(0);
  const [transportCommand, setTransportCommand] = useState<WatchTogetherTransportCommand | null>(
    null,
  );
  const [serverTimeOffsetMs, setServerTimeOffsetMs] = useState(0);
  // Clock samples outlive a reconnect to the same room: the offset does not
  // change with the socket. Leaving or switching rooms starts over.
  const clockSamplesRef = useRef<{ roomId: string | null; samples: RoomClockSample[] }>({
    roomId: null,
    samples: [],
  });
  const socketRef = useRef<WebSocket | null>(null);
  const [socketEpoch, setSocketEpoch] = useState(0);
  const [activityLog, setActivityLog] = useState<{
    scope: string;
    entries: PartyActivity[];
  } | null>(null);
  // Subscribe to the production AuthProvider so PIN/profile replacement can
  // rebind the socket even when room props remain unchanged.
  useOptionalAuth();
  const renderedAuthority = captureProfileRequestContext();
  // Credential rotation must not let a displaced connection reclaim this profile.
  const replacementScope = JSON.stringify([
    roomId,
    renderedAuthority?.authContextVersion,
    renderedAuthority?.serverOrigin,
    renderedAuthority?.profileId,
  ]);
  const replacementScopeRef = useRef<string | null>(null);
  const replacementReason =
    replacement?.scope === replacementScope
      ? (replacement.reason ?? t("web.player.watchTogether.connectionReplaced"))
      : null;
  const rejoinRoom = useCallback(() => {
    if (replacementScopeRef.current !== replacementScope) return;
    replacementScopeRef.current = null;
    setReplacement(null);
    // A selection may have changed on the winner while this device was away.
    // Let the fresh room read or socket snapshot choose what playback to enter.
    setRoom(null);
    setRejoinAttempt((attempt) => attempt + 1);
  }, [replacementScope]);
  const socketAuthorityRef = useRef<ReturnType<typeof captureProfileRequestContext>>(null);
  const closedReasonRef = useRef<string | null>(null);
  const socketSnapshotVersion = useRef(0);
  // The capability read can finish after the first HTTP or socket snapshot.
  // Newly enabled negotiation must not tear down a connected socket.
  const negotiatingPreparation = useRef(partyUpgrades);
  useLayoutEffect(() => {
    negotiatingPreparation.current = partyUpgrades;
  }, [partyUpgrades]);
  const applyHTTPRoomSnapshot = useCallback(
    (incoming: WatchTogetherRoomSnapshot, socketVersionAtRequest: number) => {
      if (
        closedReasonRef.current ||
        (incoming.preparation_pending && negotiatingPreparation.current)
      )
        return;
      const receivedSocketSnapshot = socketSnapshotVersion.current !== socketVersionAtRequest;
      // Runtime-only changes do not advance generation. Preserve the socket's
      // attachment/readiness when an overlapping HTTP request returns that generation.
      setRoom((current) =>
        current?.room_id === incoming.room_id &&
        (current.generation > incoming.generation ||
          (receivedSocketSnapshot && current.generation === incoming.generation))
          ? current
          : incoming,
      );
    },
    [],
  );

  useEffect(() => {
    closedReasonRef.current = closedReason;
  }, [closedReason]);

  // Sets the ref synchronously (before the state commit) so the reconnect
  // loop can never fire between setState and the ref-syncing effect above.
  const markClosed = useCallback((reason: string) => {
    closedReasonRef.current = reason;
    setClosedReason(reason);
  }, []);

  const currentSocket = useCallback(() => {
    const socket = socketRef.current;
    if (
      !socket ||
      socket.readyState !== WebSocket.OPEN ||
      !socketAuthorityRef.current ||
      !isCapturedProfileAuthorityActive(socketAuthorityRef.current)
    ) {
      return null;
    }
    return socket;
  }, []);

  const sendRoomMessage = useCallback(
    (message: Record<string, unknown>) => {
      const socket = currentSocket();
      if (!socket) return { ok: false };
      socket.send(JSON.stringify(message));
      return { ok: true };
    },
    [currentSocket],
  );

  const setPickerHidden = useCallback<
    NonNullable<WatchTogetherRoomConnectionResult["setPickerHidden"]>
  >(
    async (type, id, hidden) => {
      const socket = currentSocket();
      if (!socket) return false;
      return writePickerVisibility(socket, type, id, hidden);
    },
    [currentSocket],
  );

  // Capabilities and the socket may arrive in either order. Negotiate on
  // each new connection before the mounted player's passive effect sends
  // attach_session. The server rejects that attachment until negotiation.
  useLayoutEffect(() => {
    if (partyUpgrades && connectionState === "connected") {
      sendRoomMessage({ type: "party_features", preparation: true });
    }
  }, [partyUpgrades, connectionState, sendRoomMessage, socketEpoch]);

  useEffect(() => {
    if (!roomId || !roomToken) {
      clockSamplesRef.current = { roomId: null, samples: [] };
      const resetTimer = window.setTimeout(() => {
        setRoom(null);
        setTransportCommand(null);
        setServerTimeOffsetMs(0);
        setClosedReason(null);
        setConnectionState("disconnected");
      }, 0);
      return () => {
        window.clearTimeout(resetTimer);
      };
    }

    let cancelled = false;
    const resetClosedReasonTimer = window.setTimeout(() => {
      if (!cancelled && !closedReasonRef.current) {
        setClosedReason(null);
      }
    }, 0);
    const readAuthority = captureProfileRequestContext();
    const socketVersionAtRequest = socketSnapshotVersion.current;
    void getWatchTogetherRoom(roomId, roomToken, readAuthority)
      .then((response) => {
        if (cancelled || !readAuthority || !isCapturedProfileAuthorityActive(readAuthority)) {
          return;
        }
        applyHTTPRoomSnapshot(response.room, socketVersionAtRequest);
      })
      .catch((error: unknown) => {
        if (cancelled || !readAuthority || !isCapturedProfileAuthorityActive(readAuthority)) {
          return;
        }
        const reason = closedReasonFromRoomFetchError(error);
        if (reason) {
          window.clearTimeout(resetClosedReasonTimer);
          markClosed(reason);
        }
      });

    void listWatchTogetherSuggestions(roomId, roomToken)
      .then((response) => {
        if (cancelled) {
          return;
        }
        setSuggestions(response.suggestions);
      })
      .catch(() => {});

    return () => {
      cancelled = true;
      window.clearTimeout(resetClosedReasonTimer);
    };
  }, [
    applyHTTPRoomSnapshot,
    markClosed,
    roomId,
    roomToken,
    rejoinAttempt,
    renderedAuthority?.authContextVersion,
    renderedAuthority?.serverOrigin,
    renderedAuthority?.profileId,
    renderedAuthority?.profileToken,
  ]);

  useEffect(() => {
    if (!roomId || !roomToken) {
      return;
    }

    const authority = captureProfileRequestContext();
    if (!authority) return;
    if (replacementScopeRef.current === replacementScope) return;
    closedReasonRef.current = null;
    // Another room's samples say nothing about this one; its first sample
    // replaces the offset.
    if (clockSamplesRef.current.roomId !== roomId) {
      clockSamplesRef.current = { roomId, samples: [] };
    }
    let disposed = false;
    const active = () =>
      !disposed &&
      replacementScopeRef.current !== replacementScope &&
      isCapturedProfileAuthorityActive(authority);
    let attempt = 0;
    let reconnectTimer: number | null = null;
    let pingTimer: number | null = null;
    // Samples taken on the current socket; pings come fast until it has enough.
    let connectionSamples = 0;

    const stopPings = () => {
      if (pingTimer !== null) {
        window.clearTimeout(pingTimer);
        pingTimer = null;
      }
    };

    const schedulePing = () => {
      stopPings();
      pingTimer = window.setTimeout(sendPing, roomClockPingDelayMs(connectionSamples));
    };

    function sendPing() {
      pingTimer = null;
      const socket = socketRef.current;
      if (!active() || !socket || socket.readyState !== WebSocket.OPEN) {
        return;
      }
      socket.send(
        JSON.stringify({
          type: "ping",
          client_sent_at: new Date().toISOString(),
        }),
      );
      schedulePing();
    }

    const recordClockSample = (sample: RoomClockSample) => {
      const clock = clockSamplesRef.current;
      const delayBefore = roomClockPingDelayMs(connectionSamples);
      // After a clock step the estimate starts over, and so does the fast
      // cadence that builds it.
      if (roomClockStepped(clock.samples, sample)) connectionSamples = 0;
      connectionSamples += 1;
      clock.samples = addRoomClockSample(clock.samples, sample);
      const offset = roomClockOffsetMs(clock.samples);
      if (offset !== null) setServerTimeOffsetMs(offset);
      // A change of cadence moves the waiting ping instead of letting one
      // more ping run at the old one.
      if (roomClockPingDelayMs(connectionSamples) !== delayBefore) schedulePing();
    };

    const scheduleReconnect = () => {
      if (!active() || closedReasonRef.current) {
        return;
      }
      const delay = reconnectDelays[Math.min(attempt, reconnectDelays.length - 1)];
      attempt += 1;
      reconnectTimer = window.setTimeout(() => void connect(), delay);
    };

    const connect = async () => {
      if (!active()) {
        return;
      }

      setConnectionState("connecting");

      let socket: WebSocket;
      try {
        const ticket = await mintRoomSocketTicket(roomId, roomToken, authority);
        if (!active() || closedReasonRef.current) return;
        socket = new WebSocket(roomSocketURL(roomId), [
          ticket.protocol,
          `silo.ticket.${ticket.ticket}`,
        ]);
      } catch (error) {
        if (!active()) return;
        if (error instanceof V2ProblemError && [401, 403, 404, 409, 422].includes(error.status)) {
          markClosed(
            error.status === 409 ? "ended" : error.status === 404 ? "not_found" : "forbidden",
          );
          return;
        }
        scheduleReconnect();
        return;
      }
      socketAuthorityRef.current = authority;

      socketRef.current = socket;

      socket.addEventListener("open", () => {
        if (!active() || socketRef.current !== socket || socket.protocol !== "silo.room.v2") {
          socket.close();
          return;
        }
        attempt = 0;
        connectionSamples = 0;
        setSocketEpoch((epoch) => epoch + 1);
        setConnectionState("connected");
        sendPing();
      });

      socket.addEventListener("message", (event) => {
        if (!active() || socketRef.current !== socket) return;
        let message: Record<string, unknown>;
        try {
          message = JSON.parse(String(event.data)) as Record<string, unknown>;
        } catch {
          return;
        }

        switch (message.type) {
          case "snapshot": {
            const payload = message.room as WatchTogetherRoomSnapshot | undefined;
            // Until party_features arrives the server projects a countdown
            // as a lobby for older viewers. Keep the prepared player mounted.
            if (payload && !(payload.preparation_pending && negotiatingPreparation.current)) {
              socketSnapshotVersion.current++;
              setRoom((current) =>
                current?.room_id === payload.room_id && current.generation > payload.generation
                  ? current
                  : payload,
              );
            }
            return;
          }
          case "room_activity": {
            const { event_id, action, actor_name, position_seconds } = message;
            if (
              typeof event_id !== "string" ||
              !event_id ||
              typeof actor_name !== "string" ||
              (action !== "joined" &&
                action !== "left" &&
                action !== "play" &&
                action !== "pause" &&
                action !== "seek" &&
                action !== "skip_intro" &&
                action !== "skip_recap")
            )
              return;
            const entry: PartyActivity = {
              event_id,
              action,
              actor_name,
              receivedAt: Date.now(),
              position_seconds:
                typeof position_seconds === "number" && Number.isFinite(position_seconds)
                  ? position_seconds
                  : undefined,
            };
            setActivityLog((previous) => {
              const entries = previous?.scope === replacementScope ? previous.entries : [];
              if (entries.some((item) => item.event_id === entry.event_id)) return previous;
              return { scope: replacementScope, entries: [entry, ...entries].slice(0, 50) };
            });
            return;
          }
          case "suggestions_update": {
            const payload = message.suggestions as WatchTogetherSuggestion[] | undefined;
            if (payload) {
              // Server broadcasts strip voted_by_me (it's relative to the requester).
              // Merge from our local state so each user's votes are preserved.
              setSuggestions((prev) => {
                const prevVotes = new Set(prev.filter((s) => s.voted_by_me).map((s) => s.id));
                return payload.map((s) => ({
                  ...s,
                  voted_by_me: prevVotes.has(s.id),
                }));
              });
            }
            return;
          }
          case "room_closed":
            setRoom(null);
            markClosed(typeof message.reason === "string" ? message.reason : "room_closed");
            socket.close();
            return;
          case "connection_replaced":
            replacementScopeRef.current = replacementScope;
            setReplacement({
              scope: replacementScope,
              reason: typeof message.reason === "string" && message.reason ? message.reason : null,
            });
            if (reconnectTimer !== null) window.clearTimeout(reconnectTimer);
            reconnectTimer = null;
            stopPings();
            socketRef.current = null;
            setTransportCommand(null);
            setConnectionState("disconnected");
            socket.close();
            return;
          case "transport_command": {
            const payload = message.command as WatchTogetherTransportCommand | undefined;
            if (payload) {
              setTransportCommand(payload);
            }
            return;
          }
          case "pong":
            if (
              typeof message.client_sent_at === "string" &&
              typeof message.server_received_at === "string" &&
              typeof message.server_sent_at === "string"
            ) {
              const sample = roomClockSample(
                Date.parse(message.client_sent_at),
                Date.parse(message.server_received_at),
                Date.parse(message.server_sent_at),
                Date.now(),
              );
              if (sample) recordClockSample(sample);
            }
            return;
          case "error": {
            // Defense in depth: some server paths report terminal conditions
            // as an error message instead of (or before) room_closed.
            if (message.code === "not_found" || message.code === "gone") {
              setRoom(null);
              markClosed(message.code === "gone" ? "ended" : "not_found");
              socket.close();
            } else {
              console.warn("[watch-together]", message.code ?? "error", message.message ?? "");
            }
            return;
          }
          default:
        }
      });

      socket.addEventListener("close", () => {
        if (!active() || socketRef.current !== socket) return;
        if (socketRef.current === socket) {
          socketRef.current = null;
        }
        stopPings();
        // A command belongs to the connection that delivered it. Kept, the
        // player would apply it again on reconnect, from a position the room
        // may have left; the server sends a fresh one once the member attaches.
        setTransportCommand(null);
        setConnectionState("disconnected");
        scheduleReconnect();
      });

      socket.addEventListener("error", () => {
        if (!active() || socketRef.current !== socket) return;
        socket.close();
      });
    };

    void connect();

    return () => {
      disposed = true;
      if (reconnectTimer !== null) {
        window.clearTimeout(reconnectTimer);
      }
      stopPings();
      const socket = socketRef.current;
      socketRef.current = null;
      if (
        socket &&
        (socket.readyState === WebSocket.OPEN || socket.readyState === WebSocket.CONNECTING)
      ) {
        socket.close();
      }
      // The close handler ignores a socket this cleanup has already let go,
      // so its command is dropped here, for the same reason.
      setTransportCommand(null);
    };
  }, [
    markClosed,
    roomId,
    roomToken,
    rejoinAttempt,
    replacementScope,
    renderedAuthority?.authContextVersion,
    renderedAuthority?.serverOrigin,
    renderedAuthority?.profileId,
    renderedAuthority?.profileToken,
  ]);

  const policyAuthority = captureProfileRequestContext();
  const policyRun = useRef(0);
  const policyRoom = useRef(roomId);
  const invalidatePolicy = useCallback(() => {
    policyRun.current++;
  }, []);
  useLayoutEffect(() => {
    policyRoom.current = roomId;
    invalidatePolicy();
    return invalidatePolicy;
  }, [roomId, invalidatePolicy]);
  const updatePolicy = useCallback(
    async (policy: GuestControlPolicy) => {
      if (!roomId) return null;
      const run = ++policyRun.current;
      const socketVersionAtRequest = socketSnapshotVersion.current;
      const response = await updateWatchTogetherRoomPolicy(roomId, policy, policyAuthority).catch(
        (error: unknown) => {
          if (policyRoom.current !== roomId || policyRun.current !== run) return null;
          throw error;
        },
      );
      if (!response) return null;
      if (policyRoom.current !== roomId || policyRun.current !== run) return null;
      if (!policyAuthority || !isCapturedProfileAuthorityActive(policyAuthority)) return null;
      applyHTTPRoomSnapshot(response.room, socketVersionAtRequest);
      return response.room;
    },
    [roomId, policyAuthority, applyHTTPRoomSnapshot],
  );

  const selectionAuthority = captureProfileRequestContext();
  const selectionRun = useRef(0);
  const selectionRoom = useRef(roomId);
  const invalidateSelection = useCallback(() => {
    selectionRun.current++;
  }, []);
  useLayoutEffect(() => {
    selectionRoom.current = roomId;
    invalidateSelection();
    return invalidateSelection;
  }, [roomId, invalidateSelection]);
  const selectItem = useCallback(
    async (input: SelectWatchTogetherRoomItemInput) => {
      if (!roomId) return null;
      const run = ++selectionRun.current;
      const socketVersionAtRequest = socketSnapshotVersion.current;
      const response = await selectWatchTogetherRoomItem(
        roomId,
        { ...input },
        selectionAuthority,
      ).catch((error: unknown) => {
        if (selectionRoom.current !== roomId || selectionRun.current !== run) return null;
        throw error;
      });
      if (!response) return null;
      if (selectionRoom.current !== roomId || selectionRun.current !== run) return null;
      if (!selectionAuthority || !isCapturedProfileAuthorityActive(selectionAuthority)) return null;
      applyHTTPRoomSnapshot(response.room, socketVersionAtRequest);
      return response.room;
    },
    [roomId, selectionAuthority, applyHTTPRoomSnapshot],
  );

  // Stage, start and mode switch share the selection fencing: one run counter
  // per action, invalidated when the room changes, and a receipt is published
  // only under the authority it was captured with.
  const lobbyAuthority = captureProfileRequestContext();
  const lobbyRun = useRef(0);
  const lobbyRoom = useRef(roomId);
  const invalidateLobby = useCallback(() => {
    lobbyRun.current++;
  }, []);
  useLayoutEffect(() => {
    lobbyRoom.current = roomId;
    invalidateLobby();
    return invalidateLobby;
  }, [roomId, invalidateLobby]);
  const publishLobbyReceipt = useCallback(
    (run: number, response: { room: WatchTogetherRoomSnapshot } | null) => {
      if (!response) return null;
      if (lobbyRoom.current !== roomId || lobbyRun.current !== run) return null;
      if (!lobbyAuthority || !isCapturedProfileAuthorityActive(lobbyAuthority)) return null;
      if (response.room.preparation_pending && negotiatingPreparation.current) return response.room;
      setRoom((current) =>
        current &&
        current.room_id === response.room.room_id &&
        current.generation > response.room.generation
          ? current
          : response.room,
      );
      return response.room;
    },
    [roomId, lobbyAuthority],
  );
  const stageItem = useCallback(
    async (input: SelectWatchTogetherRoomItemInput) => {
      if (!roomId) return null;
      const run = ++lobbyRun.current;
      const response = await stageWatchTogetherRoomItem(roomId, { ...input }, lobbyAuthority).catch(
        (error: unknown) => {
          if (lobbyRoom.current !== roomId || lobbyRun.current !== run) return null;
          throw error;
        },
      );
      return publishLobbyReceipt(run, response);
    },
    [roomId, lobbyAuthority, publishLobbyReceipt],
  );
  const startPlayback = useCallback(async () => {
    if (!roomId) return null;
    const run = ++lobbyRun.current;
    const response = await startWatchTogetherRoomPlayback(roomId, lobbyAuthority).catch(
      (error: unknown) => {
        if (lobbyRoom.current !== roomId || lobbyRun.current !== run) return null;
        throw error;
      },
    );
    return publishLobbyReceipt(run, response);
  }, [roomId, lobbyAuthority, publishLobbyReceipt]);
  const stopPlayback = useCallback(async () => {
    if (!roomId) return null;
    const run = ++lobbyRun.current;
    const response = await stopWatchTogetherRoomPlayback(roomId, lobbyAuthority).catch(
      (error: unknown) => {
        if (lobbyRoom.current !== roomId || lobbyRun.current !== run) return null;
        throw error;
      },
    );
    return publishLobbyReceipt(run, response);
  }, [roomId, lobbyAuthority, publishLobbyReceipt]);
  const updateSelectionMode = useCallback(
    async (mode: WatchTogetherSelectionMode) => {
      if (!roomId) return null;
      const run = ++lobbyRun.current;
      const response = await updateWatchTogetherRoomSelectionMode(
        roomId,
        mode,
        lobbyAuthority,
      ).catch((error: unknown) => {
        if (lobbyRoom.current !== roomId || lobbyRun.current !== run) return null;
        throw error;
      });
      return publishLobbyReceipt(run, response);
    },
    [roomId, lobbyAuthority, publishLobbyReceipt],
  );
  const setLobbyReady = useCallback(
    (ready: boolean) => sendRoomMessage({ type: "lobby_ready", ready }),
    [sendRoomMessage],
  );

  const closeAuthority = captureProfileRequestContext();
  const closeRoom = useCallback(async () => {
    if (!roomId) {
      return;
    }

    await closeWatchTogetherRoom(roomId, closeAuthority);
  }, [roomId, closeAuthority]);

  const creationRun = useRef(0);
  const creationRoom = useRef(roomId);
  const invalidateCreation = useCallback(() => {
    creationRun.current++;
  }, []);
  useLayoutEffect(() => {
    creationRoom.current = roomId;
    invalidateCreation();
    return invalidateCreation;
  }, [roomId, roomToken, invalidateCreation]);
  const createSuggestion = useCallback(
    async (draft: SuggestionCreationDraft) => {
      if (!roomId || draft.roomId !== roomId || creationRoom.current !== roomId)
        throw new StaleApiRequestContextError();
      const run = ++creationRun.current;
      const response = await createWatchTogetherSuggestion(draft).catch((error: unknown) => {
        if (run !== creationRun.current) return null;
        throw error;
      });
      if (!response || run !== creationRun.current) throw new StaleApiRequestContextError();
      if (!draft.authority || !isCapturedProfileAuthorityActive(draft.authority))
        throw new StaleApiRequestContextError();
      setSuggestions(response.suggestions);
    },
    [roomId],
  );

  const deleteSuggestion = useCallback(
    async (suggestionId: string) => {
      if (!roomId || !roomToken) {
        return;
      }

      const response = await deleteWatchTogetherSuggestion(roomId, roomToken, suggestionId);
      setSuggestions(response.suggestions);
    },
    [roomId, roomToken],
  );

  const vote = useCallback(
    async (suggestionId: string) => {
      if (!roomId || !roomToken) {
        return;
      }

      const response = await voteWatchTogetherSuggestion(roomId, roomToken, suggestionId);
      setSuggestions(response.suggestions);
    },
    [roomId, roomToken],
  );

  const unvote = useCallback(
    async (suggestionId: string) => {
      if (!roomId || !roomToken) {
        return;
      }

      const response = await unvoteWatchTogetherSuggestion(roomId, roomToken, suggestionId);
      setSuggestions(response.suggestions);
    },
    [roomId, roomToken],
  );

  const promotionAuthority = captureProfileRequestContext();
  const promotionRun = useRef(0);
  const promotionRoom = useRef(roomId);
  const invalidatePromotion = useCallback(() => {
    promotionRun.current++;
  }, []);
  useLayoutEffect(() => {
    promotionRoom.current = roomId;
    invalidatePromotion();
    return invalidatePromotion;
  }, [roomId, roomToken, invalidatePromotion]);
  const promoteSuggestion = useCallback(
    async (suggestionId: string) => {
      if (!roomId || !roomToken || promotionRoom.current !== roomId) return null;
      const run = ++promotionRun.current;
      const socketVersionAtRequest = socketSnapshotVersion.current;
      const response = await promoteWatchTogetherSuggestion(
        roomId,
        roomToken,
        suggestionId,
        promotionAuthority,
      ).catch((error: unknown) => {
        if (run !== promotionRun.current) return null;
        throw error;
      });
      if (!response || run !== promotionRun.current) return null;
      if (!promotionAuthority || !isCapturedProfileAuthorityActive(promotionAuthority)) return null;
      applyHTTPRoomSnapshot(response.room, socketVersionAtRequest);
      return response.room;
    },
    [roomId, roomToken, promotionAuthority, applyHTTPRoomSnapshot],
  );

  const fallbackAuthority = captureProfileRequestContext();
  const fallbackContextRef = useRef({ roomId, roomToken });
  useLayoutEffect(() => {
    fallbackContextRef.current = { roomId, roomToken };
    return () => {
      fallbackContextRef.current = { roomId: null, roomToken: null };
    };
  }, [roomId, roomToken]);
  const fallbackSource = useCallback(
    async (input: SourceFallbackRequest) => {
      const context = fallbackContextRef.current;
      if (!roomId || !roomToken || context.roomId !== roomId || context.roomToken !== roomToken)
        return null;
      const socketVersionAtRequest = socketSnapshotVersion.current;
      const response = await fallbackRoomSource(roomId, roomToken, input, fallbackAuthority);
      if (fallbackContextRef.current !== context) return null;
      applyHTTPRoomSnapshot(response.room, socketVersionAtRequest);
      return response.room;
    },
    [roomId, roomToken, fallbackAuthority, applyHTTPRoomSnapshot],
  );

  return {
    partyUpgrades,
    setPickerHidden: partyUpgrades ? setPickerHidden : undefined,
    activities: activityLog?.scope === replacementScope ? activityLog.entries : undefined,
    connectionState,
    room,
    suggestions,
    closedReason,
    replacementReason,
    rejoinRoom,
    transportCommand,
    serverTimeOffsetMs,
    sendRoomMessage,
    updatePolicy,
    selectItem,
    fallbackSource,
    stageItem,
    startPlayback,
    stopPlayback,
    updateSelectionMode,
    setLobbyReady,
    closeRoom,
    createSuggestion,
    deleteSuggestion,
    vote,
    unvote,
    promoteSuggestion,
  };
}
