import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ComponentProps } from "react";
import { MemoryRouter, Route, Routes } from "react-router";
import { setAccessToken, setProfileId } from "@/api/client";
import type { WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
import type { WatchTogetherRoomConnectionResult } from "@/player/hooks/useWatchTogetherRoomConnection";
import { WatchPlaybackControllerContext } from "@/playback/watchPlaybackContext";
import type { BrowseShelf } from "./room/browse/BrowseShelf";
import { memberKey, memberTints } from "./room/members";
import WatchTogetherRoomPage from "./WatchTogetherRoomPage";

const state = vi.hoisted(() => ({
  connection: null as unknown as WatchTogetherRoomConnectionResult,
  startPlayback: vi.fn(),
}));
vi.mock("@/player/hooks/useWatchTogetherRoomConnection", () => ({
  useWatchTogetherRoomConnection: () => state.connection,
}));
vi.mock("@/hooks/useDocumentTitle", () => ({ useDocumentTitle: () => {} }));
vi.mock("@/hooks/useAuth", () => ({
  useOptionalAuth: () => ({ user: { id: 1 }, profile: { id: "p1" } }),
}));
vi.mock("@/hooks/queries/catalogRead", () => ({
  useCatalogSeasonEpisodes: () => ({ data: undefined }),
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
vi.mock("./room/browse/BrowseShelf", () => ({
  BrowseShelf: ({ members, onSelect }: ComponentProps<typeof BrowseShelf>) => (
    <button
      type="button"
      onClick={() => onSelect({ card: { content_id: "dune", type: "movie", title: "Dune" } })}
    >
      {`Shelf for ${members.map((member) => member.display_name).join(", ")}`}
    </button>
  ),
}));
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

  it("offers guest links only to a host whose account may invite", async () => {
    const answer = (guest_invites: boolean) =>
      vi.fn(async () => Response.json({ allowed: true, guest_invites }));
    const invite = () => screen.queryAllByRole("button", { name: "Invite a guest" });

    vi.stubGlobal("fetch", answer(false));
    renderPage(connection());
    await waitFor(() => expect(fetch).toHaveBeenCalled());
    expect(invite()).toHaveLength(0);
    cleanup();

    vi.stubGlobal("fetch", answer(true));
    renderPage(connection());
    await waitFor(() => expect(invite().length).toBeGreaterThan(0));
    cleanup();

    renderPage(connection({ room: room({ self_can_manage_room: false }) }));
    await waitFor(() => expect(fetch).toHaveBeenCalledTimes(2));
    expect(invite()).toHaveLength(0);
    vi.unstubAllGlobals();
  });

  it("leaves guests out of what the party has seen, with everyone's colour unchanged", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: string) =>
        input.endsWith("/member-state")
          ? Response.json({
              members: [],
              items: [
                {
                  content_id: "dune",
                  members: ["1", "2"].map((id) => ({
                    user_id: id,
                    profile_id: `p${id}`,
                    state: "watched",
                    on_watchlist: false,
                  })),
                },
              ],
            })
          : Response.json({ allowed: true }),
      ),
    );
    setAccessToken("login");
    setProfileId("p1");
    const guest = member(0, "Alex", { profile_id: "guest:1", is_guest: true });
    const [host, maya] = [member(1, "Nathan"), member(2, "Maya")];
    renderPage(connection({ room: room({ members: [host, guest, maya] }) }));
    fireEvent.click(screen.getByRole("button", { name: "Shelf for Nathan, Maya" }));
    await screen.findByText("a rewatch for everyone");
    expect(memberTints([host, guest, maya]).get(memberKey(maya))).toBe(
      memberTints([host, maya]).get(memberKey(maya)),
    );
    setAccessToken(null);
    vi.unstubAllGlobals();
  });
});
