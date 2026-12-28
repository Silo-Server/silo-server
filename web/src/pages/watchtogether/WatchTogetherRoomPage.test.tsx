import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import type { WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
import type { WatchTogetherRoomConnectionResult } from "@/player/hooks/useWatchTogetherRoomConnection";
import { WatchPlaybackControllerContext } from "@/playback/watchPlaybackContext";
import WatchTogetherRoomPage from "./WatchTogetherRoomPage";

const state = vi.hoisted(() => ({
  connection: null as unknown as WatchTogetherRoomConnectionResult,
  startPlayback: vi.fn(),
  publicUrl: null as string | null,
  copied: vi.fn(async (_text: string) => {}),
}));
vi.mock("@/hooks/queries/serverConnections", () => ({
  usePublicServerURL: () => ({ data: state.publicUrl, isLoading: false }),
}));
vi.mock("@/lib/clipboard", () => ({ copyTextToClipboard: state.copied }));
vi.mock("@/player/hooks/useWatchTogetherRoomConnection", () => ({
  useWatchTogetherRoomConnection: () => state.connection,
}));
vi.mock("@/hooks/useDocumentTitle", () => ({ useDocumentTitle: () => {} }));
vi.mock("@/hooks/useAuth", () => ({
  useOptionalAuth: () => ({ user: { id: 1 }, profile: { id: "p1" } }),
}));
vi.mock("@/hooks/queries/catalogRead", () => ({
  useCatalogItemDetail: (id?: string) => ({
    data: id
      ? {
          content_id: id,
          type: "movie",
          title: `Title ${id}`,
          year: 2024,
          runtime: 100,
          genres: [],
        }
      : undefined,
  }),
}));
vi.mock("./room/browse/BrowseShelf", () => ({ BrowseShelf: () => null }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const member = (
  id: number,
  name: string,
  over: Partial<NonNullable<WatchTogetherRoomSnapshot["members"]>[number]> = {},
) => ({
  user_id: id,
  profile_id: `p${id}`,
  display_name: name,
  is_host: id === 1,
  is_self: id === 1,
  connected: true,
  lobby_ready: false,
  ...over,
});

function room(over: Partial<WatchTogetherRoomSnapshot> = {}): WatchTogetherRoomSnapshot {
  return {
    room_id: "room",
    phase: "lobby",
    playback_state: "idle",
    selection_mode: "host_pick",
    selection_revision: 0,
    code: "KX7Q2M",
    guest_control_policy: "host_only",
    is_paused: true,
    anchor_position_seconds: 0,
    anchor_updated_at: "2026-01-01T00:00:00Z",
    generation: 1,
    member_count: 2,
    host_connected: true,
    self_role: "host",
    self_can_control_transport: true,
    self_can_manage_room: true,
    self_ignore_wait: false,
    invite_path: "/rooms/join?token=t",
    members: [member(1, "Nathan"), member(2, "Maya")],
    ...over,
  };
}

function connection(
  over: Partial<WatchTogetherRoomConnectionResult> = {},
): WatchTogetherRoomConnectionResult {
  return {
    connectionState: "connected",
    room: room(),
    suggestions: [],
    closedReason: null,
    replacementReason: null,
    rejoinRoom: vi.fn(),
    transportCommand: null,
    serverTimeOffsetMs: 0,
    sendRoomMessage: vi.fn(() => ({ ok: true })),
    updatePolicy: vi.fn(async () => null),
    selectItem: vi.fn(async () => null),
    stageItem: vi.fn(async () => null),
    startPlayback: vi.fn(async () => room({ phase: "playing", playback_state: "waiting" })),
    stopPlayback: vi.fn(async () => room({ selected_content_id: "dune", selection_revision: 2 })),
    updateSelectionMode: vi.fn(async () => room({ selection_mode: "vote" })),
    setLobbyReady: vi.fn(() => ({ ok: true })),
    closeRoom: vi.fn(async () => {}),
    createSuggestion: vi.fn(async () => {}),
    deleteSuggestion: vi.fn(async () => {}),
    vote: vi.fn(async () => {}),
    unvote: vi.fn(async () => {}),
    promoteSuggestion: vi.fn(async () => null),
    fallbackSource: vi.fn(async () => null),
    ...over,
  };
}

function renderPage(
  conn: WatchTogetherRoomConnectionResult,
  path:
    | string
    | { pathname: string; search: string; state: unknown } = "/rooms/room?room_token=proof",
) {
  state.connection = conn;
  const controller = {
    state: { request: null, mode: "foreground", pictureInPictureActive: false },
    startPlayback: state.startPlayback,
  } as never;
  const queryClient = new QueryClient();
  const page = () => (
    <QueryClientProvider client={queryClient}>
      <WatchPlaybackControllerContext.Provider value={controller}>
        <MemoryRouter initialEntries={[path]}>
          <Routes>
            <Route path="/rooms/:roomId" element={<WatchTogetherRoomPage />} />
            <Route path="/rooms" element={<div>hub</div>} />
          </Routes>
        </MemoryRouter>
      </WatchPlaybackControllerContext.Provider>
    </QueryClientProvider>
  );
  const view = render(page());
  return {
    ...view,
    rerenderConnection(next: WatchTogetherRoomConnectionResult) {
      state.connection = next;
      view.rerender(page());
    },
  };
}

beforeEach(() => {
  localStorage.clear();
  state.startPlayback.mockClear();
  state.publicUrl = null;
  state.copied.mockClear();
});
afterEach(cleanup);

describe("WatchTogetherRoomPage", () => {
  it("auto-enters the player when playback starts, and offers rejoin on the room page", () => {
    const playing = room({
      phase: "playing",
      playback_state: "playing",
      selection_revision: 1,
      selected_content_id: "dune",
    });
    const conn = connection({ room: playing });
    renderPage(conn);
    expect(state.startPlayback).toHaveBeenCalledTimes(1);
    expect(state.startPlayback.mock.calls[0]![0]).toMatchObject({
      contentId: "dune",
      roomId: "room",
      roomToken: "proof",
      restart: true,
    });
    // The room started playing; this viewer pressed nothing, so it is not timed.
    expect(state.startPlayback.mock.calls[0]![1]).toBe("automatic");
    fireEvent.click(screen.getByRole("button", { name: "Rejoin playback" }));
    expect(state.startPlayback).toHaveBeenCalledTimes(2);
    expect(state.startPlayback.mock.calls[1]![1]).toBe("viewer");
    expect(screen.getByText(/After this/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Stop for everyone" }));
    expect(conn.stopPlayback).toHaveBeenCalledTimes(1);
  });

  it("stays in the room after exit when another selection already started, then follows later starts", () => {
    const playing = room({
      phase: "playing",
      playback_state: "playing",
      selection_revision: 3,
      selected_content_id: "arrival",
      selected_file_id: 8,
    });
    const view = renderPage(connection({ room: playing }), {
      pathname: "/rooms/room",
      search: "?room_token=proof",
      state: { suppressAutoStartSelection: { contentId: "dune", fileId: 7 } },
    });
    expect(state.startPlayback).not.toHaveBeenCalled();
    view.rerenderConnection(connection({ room: { ...playing, generation: 2 } }));
    expect(state.startPlayback).not.toHaveBeenCalled();
    view.rerenderConnection(
      connection({ room: { ...playing, phase: "lobby", selection_revision: 4 } }),
    );
    view.rerenderConnection(connection({ room: { ...playing, selection_revision: 5 } }));
    expect(state.startPlayback).toHaveBeenCalledTimes(1);
    expect(state.startPlayback).toHaveBeenCalledWith(
      expect.objectContaining({ contentId: "arrival", fileId: 8 }),
      "automatic",
    );
  });

  it("lets the host copy the public link or the page's own when they differ", async () => {
    state.publicUrl = "https://silo.example.com";
    renderPage(connection());
    const openMenu = () =>
      fireEvent.keyDown(screen.getByRole("button", { name: "Copy invite link" }), {
        key: "Enter",
      });
    openMenu();
    const items = await screen.findAllByRole("menuitem");
    expect(items.map((item) => item.textContent)).toEqual([
      "silo.example.com",
      window.location.host,
    ]);
    fireEvent.click(items[0]!);
    expect(state.copied).toHaveBeenLastCalledWith("https://silo.example.com/rooms/join?token=t");
    await waitFor(() => expect(screen.queryByRole("menu")).toBeNull());
    openMenu();
    fireEvent.click((await screen.findAllByRole("menuitem"))[1]!);
    expect(state.copied).toHaveBeenLastCalledWith(`${window.location.origin}/rooms/join?token=t`);
  });

  it.each([
    null,
    window.location.origin,
    "http://127.0.0.1:8080",
    "https://silo.example.com:99999",
  ])("copies the page's link at once when the public URL is %s", (publicUrl) => {
    state.publicUrl = publicUrl;
    renderPage(connection());
    fireEvent.click(screen.getByRole("button", { name: "Copy invite link" }));
    expect(state.copied).toHaveBeenCalledWith(`${window.location.origin}/rooms/join?token=t`);
  });
});
