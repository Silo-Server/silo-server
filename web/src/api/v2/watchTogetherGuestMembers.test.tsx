import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { joinWatchTogetherRoom } from "@/lib/watchTogether";
import { memberKey } from "@/pages/watchtogether/room/members";
import { useWatchTogetherRoomConnection } from "@/player/hooks/useWatchTogetherRoomConnection";

vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => null }));

class RoomSocket extends EventTarget {
  static OPEN = 1;
  static last: RoomSocket;
  readyState = 1;
  protocol = "silo.room.v2";
  send = vi.fn();
  constructor() {
    super();
    RoomSocket.last = this;
  }
  close() {}
  message(data: unknown) {
    this.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(data) }));
  }
}

const person = (userId: string, profileId: string, name: string, over: object = {}) => ({
  user_id: userId,
  profile_id: profileId,
  display_name: name,
  is_host: false,
  is_self: false,
  connected: true,
  lobby_ready: true,
  ...over,
});
const host = person("1", "host", "Sam", { is_host: true });
const self = person("2", "member", "Maya", { is_self: true });
const alex = person("0", "guest:7d2f0b7e-0000-4000-8000-000000000001", "Alex", { is_guest: true });
const robin = person("0", "guest:7d2f0b7e-0000-4000-8000-000000000002", "Robin", {
  is_guest: true,
});
type Person = typeof host;

const room = (members: Person[], generation = 1) => ({
  room_id: "room",
  phase: "lobby",
  playback_state: "idle",
  selection_mode: "host_pick",
  selection_revision: 0,
  code: "code",
  guest_control_policy: "host_only",
  is_paused: true,
  anchor_position_seconds: 0,
  anchor_updated_at: "2026-01-01T00:00:00Z",
  generation,
  member_count: members.length,
  host_connected: true,
  self_role: "guest",
  self_can_control_transport: false,
  self_can_manage_room: false,
  self_ignore_wait: false,
  members,
});

let members: Person[];

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("login");
  setProfileId("member");
  setProfileToken(null);
  members = [host, self, alex, robin];
  vi.stubGlobal("WebSocket", RoomSocket);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string) => {
      const body = input.endsWith("/ws-ticket")
        ? { ticket: "a".repeat(43), protocol: "silo.room.v2" }
        : input.includes("/suggestions")
          ? { items: [], page: { has_more: false } }
          : { room: room(members), room_access_token: "proof" };
      return new Response(JSON.stringify(body), {
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("lets a member join a party with two guests and follow it", async () => {
  const joined = await joinWatchTogetherRoom({ code: "code" });
  expect(joined.room.members?.map((member) => member.user_id)).toEqual([1, 2, 0, 0]);

  const view = renderHook(() =>
    useWatchTogetherRoomConnection({ roomId: "room", roomToken: "proof" }),
  );
  const names = () => view.result.current.room?.members?.map((member) => member.display_name);
  // From the read alone: no snapshot has arrived.
  await waitFor(() => expect(names()).toEqual(["Sam", "Maya", "Alex", "Robin"]));
  expect(new Set(view.result.current.room!.members!.map(memberKey)).size).toBe(4);

  await waitFor(() => expect(RoomSocket.last).toBeDefined());
  act(() => {
    RoomSocket.last.dispatchEvent(new Event("open"));
    // Socket frames carry account IDs as numbers.
    const next = room([host, self, robin], 2);
    RoomSocket.last.message({
      type: "snapshot",
      room: { ...next, members: next.members.map((m) => ({ ...m, user_id: Number(m.user_id) })) },
    });
  });
  expect(names()).toEqual(["Sam", "Maya", "Robin"]);
  expect(view.result.current.room?.members?.at(-1)).toMatchObject({
    user_id: 0,
    is_guest: true,
    is_self: false,
  });
});

it("still refuses a member with no account who is not a guest", async () => {
  members = [host, person("0", "member", "Maya")];
  await expect(joinWatchTogetherRoom({ code: "code" })).rejects.toThrow("Invalid room identity.");
});
