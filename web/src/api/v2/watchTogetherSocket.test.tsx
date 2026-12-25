import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import { useWatchTogetherRoomConnection } from "@/player/hooks/useWatchTogetherRoomConnection";
import { getWatchTogetherRoom, type WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => null }));
vi.mock("@/lib/watchTogether", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/watchTogether")>()),
  getWatchTogetherRoom: vi.fn(async (roomId: string) => ({
    room: { room_id: roomId, generation: 1 },
    room_access_token: "room-proof",
  })),
  listWatchTogetherSuggestions: vi.fn(async () => ({ suggestions: [] })),
}));
class RoomSocket extends EventTarget {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSED = 3;
  static all: RoomSocket[] = [];
  readyState = 0;
  protocol = "silo.room.v2";
  send = vi.fn();
  constructor(
    readonly url: string,
    readonly protocols: string[],
  ) {
    super();
    RoomSocket.all.push(this);
  }
  open() {
    this.readyState = 1;
    this.dispatchEvent(new Event("open"));
  }
  close() {
    this.readyState = 3;
    this.dispatchEvent(new Event("close"));
  }
  message(data: unknown) {
    this.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(data) }));
  }
}
const ticket = (letter = "a") =>
  new Response(
    JSON.stringify({
      ticket: letter.repeat(43),
      protocol: "silo.room.v2",
      expires_in: 29,
      max_connection_seconds: 300,
    }),
    { headers: { "Content-Type": "application/json" } },
  );
beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("login");
  setProfileId("profile");
  setProfileToken("pin-A");
  RoomSocket.all = [];
  vi.stubGlobal("WebSocket", RoomSocket);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});
it("mounted socket uses no URL credentials and rebinds replaced same-profile PIN", async () => {
  const fetch = vi.fn().mockImplementation(async () => ticket());
  vi.stubGlobal("fetch", fetch);
  const view = renderHook(() =>
    useWatchTogetherRoomConnection({ roomId: "room", roomToken: "room-proof" }),
  );
  await waitFor(() => expect(RoomSocket.all.length).toBe(1));
  expect(fetch).toHaveBeenCalledTimes(1);
  expect(fetch.mock.calls[0]![0]).toBe("/api/v2/watch-together/rooms/room/ws-ticket");
  expect(fetch.mock.calls[0]![1].method).toBe("POST");
  const originalHeaders = new Headers(fetch.mock.calls[0]![1].headers);
  expect(originalHeaders.get("X-Room-Token")).toBe("room-proof");
  expect(originalHeaders.get("X-Profile-Token")).toBe("pin-A");
  const old = RoomSocket.all[0]!;
  expect(new URL(old.url).pathname).toBe("/api/v2/watch-together/rooms/room/ws");
  expect(new URL(old.url).search).toBe("");
  expect(old.protocols).toEqual(["silo.room.v2", `silo.ticket.${"a".repeat(43)}`]);
  act(() => old.open());
  expect(view.result.current.connectionState).toBe("connected");
  act(() => old.message({ type: "snapshot", room: { room_id: "room", generation: 20 } }));
  expect(view.result.current.room?.generation).toBe(20);
  setProfileToken("pin-B");
  view.rerender();
  await waitFor(() => expect(RoomSocket.all.length).toBe(2));
  expect(old.readyState).toBe(RoomSocket.CLOSED);
  act(() => old.message({ type: "snapshot", room: { room_id: "room", generation: 99 } }));
  expect(view.result.current.room?.generation).not.toBe(99);
  act(() => old.close());
  expect(RoomSocket.all.length).toBe(2);
  const current = RoomSocket.all[1]!;
  act(() => current.open());
  const headers = new Headers(fetch.mock.calls[1]![1].headers);
  expect(headers.get("X-Profile-Token")).toBe("pin-B");
  act(() => {
    expect(view.result.current.sendRoomMessage({ type: "ready", session_id: "session" }).ok).toBe(
      true,
    );
  });
  setProfileToken("pin-C");
  expect(view.result.current.sendRoomMessage({ type: "ready", session_id: "session" }).ok).toBe(
    false,
  );
});
it("estimates the clock from the fastest pong, keeps it across a reconnect, and forgets it on leave", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-09-01T12:00:00Z"));
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => ticket()),
  );
  const view = renderHook(
    ({ roomId }) =>
      useWatchTogetherRoomConnection({ roomId, roomToken: roomId ? "room-proof" : null }),
    { initialProps: { roomId: "room" as string | null } },
  );
  await act(() => vi.advanceTimersByTimeAsync(0));
  const pings = (socket: RoomSocket) =>
    socket.send.mock.calls
      .map(([data]) => JSON.parse(data as string) as Record<string, string>)
      .filter((message) => message.type === "ping");
  // Answers the latest ping after `rttMs`, from a server clock `offsetMs` ahead.
  const pong = async (socket: RoomSocket, rttMs: number, offsetMs: number) => {
    const ping = pings(socket).at(-1)!;
    await act(() => vi.advanceTimersByTimeAsync(rttMs));
    const serverAt = new Date(Date.parse(ping.client_sent_at!) + rttMs / 2 + offsetMs);
    act(() =>
      socket.message({
        type: "pong",
        client_sent_at: ping.client_sent_at,
        server_received_at: serverAt.toISOString(),
        server_sent_at: serverAt.toISOString(),
      }),
    );
  };

  const first = RoomSocket.all[0]!;
  act(() => first.open());
  expect(pings(first)).toHaveLength(1);
  await pong(first, 100, 500);
  expect(view.result.current.serverTimeOffsetMs).toBe(500);
  // Pings come every 2 s until this connection has four samples.
  const fastSamples = [
    [40, 520],
    [300, 560],
    [200, 470],
  ] as const;
  let previousRtt = 100;
  for (const [index, [rtt, offset]] of fastSamples.entries()) {
    await act(() => vi.advanceTimersByTimeAsync(2_000 - previousRtt));
    expect(pings(first)).toHaveLength(index + 2);
    await pong(first, rtt, offset);
    previousRtt = rtt;
  }
  // The fastest round trip wins, not the latest.
  expect(view.result.current.serverTimeOffsetMs).toBe(520);
  await act(() => vi.advanceTimersByTimeAsync(14_000));
  expect(pings(first)).toHaveLength(4);
  await act(() => vi.advanceTimersByTimeAsync(1_000));
  expect(pings(first)).toHaveLength(5);

  // A reconnect to the same room keeps the samples it has.
  act(() => first.close());
  await act(() => vi.advanceTimersByTimeAsync(500));
  const second = RoomSocket.all[1]!;
  act(() => second.open());
  expect(pings(second)).toHaveLength(1);
  await pong(second, 1_000, 400);
  expect(view.result.current.serverTimeOffsetMs).toBe(520);
  // The new connection takes its own fast samples.
  await act(() => vi.advanceTimersByTimeAsync(1_000));
  expect(pings(second)).toHaveLength(2);

  // Leaving forgets them: a slow sample in the next visit stands alone.
  view.rerender({ roomId: null });
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(view.result.current.serverTimeOffsetMs).toBe(0);
  view.rerender({ roomId: "room" });
  await act(() => vi.advanceTimersByTimeAsync(0));
  const third = RoomSocket.all.at(-1)!;
  act(() => third.open());
  await pong(third, 1_000, 300);
  expect(view.result.current.serverTimeOffsetMs).toBe(300);
});
it("drops a transport command with the socket that delivered it", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => ticket()),
  );
  const view = renderHook(() =>
    useWatchTogetherRoomConnection({ roomId: "room", roomToken: "room-proof" }),
  );
  await waitFor(() => expect(RoomSocket.all.length).toBe(1));
  const old = RoomSocket.all[0]!;
  act(() => old.open());
  act(() => old.message({ type: "transport_command", command: { command_id: "old" } }));
  expect(view.result.current.transportCommand?.command_id).toBe("old");

  act(() => old.close());
  expect(view.result.current.transportCommand).toBeNull();

  // The reconnected socket carries only what the server sends on it.
  await waitFor(() => expect(RoomSocket.all.length).toBe(2));
  const current = RoomSocket.all[1]!;
  act(() => current.open());
  expect(view.result.current.connectionState).toBe("connected");
  expect(view.result.current.transportCommand).toBeNull();
  act(() => current.message({ type: "transport_command", command: { command_id: "new" } }));
  expect(view.result.current.transportCommand?.command_id).toBe("new");
});
it("stops replacement reconnects before close, keeps the room, and rejoins only on request", async () => {
  vi.useFakeTimers();
  const fetch = vi.fn(async () => ticket());
  vi.stubGlobal("fetch", fetch);
  const view = renderHook(() =>
    useWatchTogetherRoomConnection({ roomId: "room", roomToken: "room-proof" }),
  );
  await act(() => vi.advanceTimersByTimeAsync(0));
  const old = RoomSocket.all[0]!;
  act(() => old.open());
  act(() =>
    old.message({
      type: "snapshot",
      room: { room_id: "room", generation: 20, phase: "playing", selected_content_id: "old" },
    }),
  );
  const snapshot = view.result.current.room;
  // The server can still be finishing its bounded terminal write. The client
  // stops immediately on the message, without waiting for a close event.
  const close = vi.spyOn(old, "close").mockImplementation(() => {});
  const reason = "This profile joined the Watch Party on another device.";
  act(() => old.message({ type: "connection_replaced", reason }));
  expect(close).toHaveBeenCalledOnce();
  expect(view.result.current.replacementReason).toBe(reason);
  expect(view.result.current.closedReason).toBeNull();
  expect(view.result.current.room).toBe(snapshot);
  expect(view.result.current.connectionState).toBe("disconnected");
  expect(view.result.current.sendRoomMessage({ type: "ping" }).ok).toBe(false);
  act(() => old.dispatchEvent(new Event("close")));
  await act(() => vi.advanceTimersByTimeAsync(300_000));
  expect(fetch).toHaveBeenCalledOnce();
  // PIN refresh must not undo the displacement.
  setProfileToken("pin-B");
  view.rerender();
  await act(() => vi.advanceTimersByTimeAsync(300_000));
  expect(fetch).toHaveBeenCalledOnce();
  act(() => view.result.current.rejoinRoom());
  expect(view.result.current.room).toBeNull();
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(RoomSocket.all).toHaveLength(2);
  const current = RoomSocket.all[1]!;
  act(() => current.open());
  expect(view.result.current.replacementReason).toBeNull();
  expect(view.result.current.connectionState).toBe("connected");
  act(() => {
    old.message({ type: "connection_replaced", reason });
    old.message({ type: "room_closed", reason: "host_left" });
    old.message({ type: "snapshot", room: { room_id: "room", generation: 99 } });
    old.dispatchEvent(new Event("error"));
    old.dispatchEvent(new Event("close"));
  });
  await act(() => vi.advanceTimersByTimeAsync(10_000));
  expect(view.result.current.replacementReason).toBeNull();
  expect(view.result.current.closedReason).toBeNull();
  expect(view.result.current.room?.generation).not.toBe(99);
  expect(view.result.current.connectionState).toBe("connected");
  expect(current.readyState).toBe(RoomSocket.OPEN);
  expect(RoomSocket.all).toHaveLength(2);
});

it("renews a healthy five-minute connection and recovers from a transient network failure", async () => {
  vi.useFakeTimers();
  const fetch = vi.fn(async () => ticket());
  vi.stubGlobal("fetch", fetch);
  const view = renderHook(() =>
    useWatchTogetherRoomConnection({ roomId: "room", roomToken: "room-proof" }),
  );
  await act(() => vi.advanceTimersByTimeAsync(0));
  act(() => RoomSocket.all[0]!.open());
  await act(() => vi.advanceTimersByTimeAsync(300_000));
  expect(RoomSocket.all).toHaveLength(1);
  expect(RoomSocket.all[0]!.send.mock.calls.length).toBeGreaterThan(1);
  // The server's ordinary credential lifetime closes the healthy socket.
  act(() => RoomSocket.all[0]!.close());
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(RoomSocket.all).toHaveLength(2);
  act(() => RoomSocket.all[1]!.open());
  act(() => {
    RoomSocket.all[0]!.message({ type: "connection_replaced" });
    RoomSocket.all[0]!.dispatchEvent(new Event("error"));
    RoomSocket.all[0]!.dispatchEvent(new Event("close"));
  });
  expect(view.result.current.connectionState).toBe("connected");
  expect(view.result.current.replacementReason).toBeNull();
  expect(view.result.current.closedReason).toBeNull();
  fetch.mockRejectedValueOnce(new TypeError("Network unavailable"));
  act(() => RoomSocket.all[1]!.dispatchEvent(new Event("error")));
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(RoomSocket.all).toHaveLength(2);
  await act(() => vi.advanceTimersByTimeAsync(1_000));
  expect(RoomSocket.all).toHaveLength(3);
  act(() => RoomSocket.all[2]!.open());
  expect(view.result.current.connectionState).toBe("connected");
  expect(view.result.current.replacementReason).toBeNull();
  expect(view.result.current.closedReason).toBeNull();
});

it("reconnects with a refreshed login when the access token expires during the party", async () => {
  vi.useFakeTimers();
  setRefreshToken("refresh-1");
  let expired = false;
  const roomProofs: (string | null)[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init: RequestInit) => {
      if (url === "/api/v2/auth/refresh") {
        return new Response(
          JSON.stringify({ access_token: "renewed", refresh_token: "refresh-2", expires_in: 3600 }),
          { headers: { "Content-Type": "application/json" } },
        );
      }
      const headers = new Headers(init.headers);
      if (expired && headers.get("Authorization") !== "Bearer renewed") {
        return new Response(
          JSON.stringify({
            type: "https://siloserver.org/docs/api/v2/problems/authentication_required",
            title: "Authentication required",
            status: 401,
          }),
          { status: 401, headers: { "Content-Type": "application/problem+json" } },
        );
      }
      roomProofs.push(headers.get("X-Room-Token"));
      return ticket();
    }),
  );
  const view = renderHook(() =>
    useWatchTogetherRoomConnection({ roomId: "room", roomToken: "room-proof" }),
  );
  await act(() => vi.advanceTimersByTimeAsync(0));
  act(() => RoomSocket.all[0]!.open());

  // The server ends the socket when the token it was opened with expires.
  expired = true;
  act(() => RoomSocket.all[0]!.close());
  await act(() => vi.advanceTimersByTimeAsync(500));
  expect(RoomSocket.all).toHaveLength(2);
  act(() => RoomSocket.all[1]!.open());
  expect(view.result.current.connectionState).toBe("connected");
  expect(view.result.current.closedReason).toBeNull();
  expect(roomProofs).toEqual(["room-proof", "room-proof"]);
});

it("terminal ticket refusal opens no socket and does not reconnect", async () => {
  const fetch = vi.fn().mockResolvedValue(
    new Response(
      JSON.stringify({
        type: "https://siloserver.org/docs/api/v2/problems/permission_denied",
        title: "Permission denied",
        status: 403,
      }),
      { status: 403, headers: { "Content-Type": "application/problem+json" } },
    ),
  );
  vi.stubGlobal("fetch", fetch);
  const view = renderHook(() =>
    useWatchTogetherRoomConnection({ roomId: "room", roomToken: "room-proof" }),
  );
  await waitFor(() => expect(view.result.current.closedReason).toBe("forbidden"));
  expect(RoomSocket.all.length).toBe(0);
  expect(fetch).toHaveBeenCalledTimes(1);
});

it.each([1, 2, 3])(
  "merges delayed HTTP generation %s after a socket attachment",
  async (generation) => {
    let finish!: (response: Awaited<ReturnType<typeof getWatchTogetherRoom>>) => void;
    vi.mocked(getWatchTogetherRoom).mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    );
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => ticket()),
    );
    const view = renderHook(() =>
      useWatchTogetherRoomConnection({ roomId: "room", roomToken: "proof" }),
    );
    await waitFor(() => expect(RoomSocket.all.length).toBe(1));
    const socket = RoomSocket.all[0]!;
    const attached = {
      room_id: "room",
      generation: 2,
      attached_session_id: "session",
      member_count: 1,
      members: [{ user_id: 1, profile_id: "profile", connected: true, is_ready: true }],
    } as WatchTogetherRoomSnapshot;
    act(() => {
      socket.open();
      socket.message({ type: "snapshot", room: attached });
    });
    const delayed = {
      ...attached,
      generation,
      attached_session_id: undefined,
      members: [],
      member_count: 0,
    };
    await act(async () => finish({ room: delayed, room_access_token: "proof" }));
    expect(view.result.current.room).toEqual(generation > 2 ? delayed : attached);
  },
);
