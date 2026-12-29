import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router";
import { createWatchRouteRequest } from "@/pages/watchRouteHelpers";
import {
  usePlayingRoomActivity,
  rememberRecentRoom,
  RECENT_ROOMS_KEY,
} from "./hooks/useRecentRooms";
import { usePartyPlaybackGuard } from "./hooks/usePartyPlaybackGuard";
const auth = { user: { id: 1 }, profile: { id: "web" } };
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => auth }));
const start = vi.fn(),
  sync = vi.fn();
const solo = createWatchRouteRequest({ contentId: "feature" });
const party = createWatchRouteRequest({ contentId: "episode", roomId: "room", roomToken: "proof" });
function Controls() {
  usePlayingRoomActivity("room", "proof");
  const guard = usePartyPlaybackGuard({ startPlayback: start, syncRouteRequest: sync });
  return (
    <>
      <button onClick={() => guard.startPlayback(solo, "viewer")}>Solo</button>
      <button onClick={() => guard.syncRouteRequest(solo)}>Deep link</button>
      <button onClick={() => guard.startPlayback(party, "automatic")}>Advance</button>
      {guard.dialog}
    </>
  );
}
beforeEach(() => {
  localStorage.clear();
  start.mockClear();
  sync.mockClear();
  rememberRecentRoom({
    room: { room_id: "room", code: "CODE", self_role: "guest" },
    token: "proof",
    userId: 1,
    profileId: "web",
  });
  render(
    <MemoryRouter>
      <Controls />
    </MemoryRouter>,
  );
});
afterEach(cleanup);
it("lets the party advance, keeps it on Cancel, and confirms a solo switch only once", () => {
  fireEvent.click(screen.getByText("Advance"));
  expect(start).toHaveBeenCalledWith(party, "automatic");
  fireEvent.click(screen.getByText("Solo"));
  expect(start).toHaveBeenCalledTimes(1);
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(start).toHaveBeenCalledTimes(1);
  fireEvent.click(screen.getByText("Solo"));
  fireEvent.click(screen.getByRole("button", { name: "Leave and play" }));
  expect(start).toHaveBeenCalledWith(solo, "viewer");
  fireEvent.click(screen.getByText("Solo"));
  expect(start).toHaveBeenCalledTimes(3);
  expect(JSON.parse(localStorage.getItem(RECENT_ROOMS_KEY)!)[0]).toMatchObject({
    room_id: "room",
    ended: false,
  });
});
