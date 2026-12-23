import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, renderHook } from "@testing-library/react";
import { RECENT_ROOMS_KEY, rememberRecentRoom, useRecentRooms } from "./useRecentRooms";

const auth = { user: { id: 1 }, profile: { id: "p1" } };
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => auth }));

const room = (id: string, code = "ROOM") => ({ room_id: id, code, self_role: "host" as const });

beforeEach(() => {
  localStorage.clear();
  auth.user = { id: 1 };
  auth.profile = { id: "p1" };
});
afterEach(cleanup);

describe("useRecentRooms", () => {
  it("filters by account and profile and prunes entries older than a day", () => {
    rememberRecentRoom({ room: room("mine"), token: "t", userId: 1, profileId: "p1" });
    rememberRecentRoom({ room: room("theirs"), token: "t", userId: 2, profileId: "p1" });
    rememberRecentRoom({ room: room("other-profile"), token: "t", userId: 1, profileId: "p2" });
    const stale = {
      ...JSON.parse(localStorage.getItem(RECENT_ROOMS_KEY)!)[0],
      room_id: "stale",
      user_id: 1,
      profile_id: "p1",
      last_seen_at: new Date(Date.now() - 25 * 3600 * 1000).toISOString(),
    };
    localStorage.setItem(
      RECENT_ROOMS_KEY,
      JSON.stringify([...JSON.parse(localStorage.getItem(RECENT_ROOMS_KEY)!), stale]),
    );
    const { result } = renderHook(() => useRecentRooms());
    expect(result.current.map((r) => r.room_id)).toEqual(["mine"]);
  });
});
