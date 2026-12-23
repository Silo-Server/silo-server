import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router";
import { createWatchRouteRequest } from "@/pages/watchRouteHelpers";
import {
  usePlayingRoomActivity,
  leaveRecentRoom,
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
  fireEvent.click(screen.getByRole("button", { name: "Play" }));
  expect(start).toHaveBeenCalledWith(solo, "viewer");
  fireEvent.click(screen.getByText("Solo"));
  expect(start).toHaveBeenCalledTimes(3);
  expect(JSON.parse(localStorage.getItem(RECENT_ROOMS_KEY)!)[0]).toMatchObject({
    room_id: "room",
    ended: false,
  });
});
it("prevents direct video links from bypassing the party decision", () => {
  fireEvent.click(screen.getByText("Deep link"));
  expect(sync).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Play" }));
  expect(sync).toHaveBeenCalledWith(solo);
});

it("does not switch rooms after the viewer has already made a different choice", () => {
  fireEvent.click(screen.getByText("Solo"));
  rememberRecentRoom({
    room: { room_id: "new", code: "OTHER", self_role: "guest" },
    token: "next",
    userId: 1,
    profileId: "web",
  });
  fireEvent.click(screen.getByRole("button", { name: "Play" }));
  expect(start).not.toHaveBeenCalled();
  leaveRecentRoom({ room_id: "new", user_id: 1, profile_id: "web" });
  fireEvent.click(screen.getByText("Solo"));
  expect(start).toHaveBeenCalledTimes(1);
});

it("keeps the leave decision during a long movie without reviving a room after leaving", () => {
  vi.useFakeTimers();
  try {
    cleanup();
    render(
      <MemoryRouter>
        <Controls />
      </MemoryRouter>,
    );
    act(() => vi.advanceTimersByTime(45 * 60 * 1000));
    fireEvent.click(screen.getByText("Solo"));
    expect(start).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Play" }));
    act(() => vi.advanceTimersByTime(15 * 60 * 1000));
    fireEvent.click(screen.getByText("Solo"));
    expect(start).toHaveBeenCalledTimes(2);
  } finally {
    vi.useRealTimers();
  }
});

it("honors the open decision when the recent room ages out while the dialog is open", () => {
  fireEvent.click(screen.getByText("Solo"));
  const now = vi.spyOn(Date, "now").mockReturnValue(Date.now() + 31 * 60 * 1000);
  try {
    fireEvent.click(screen.getByRole("button", { name: "Play" }));
    expect(start).toHaveBeenCalledWith(solo, "viewer");
  } finally {
    now.mockRestore();
  }
});
