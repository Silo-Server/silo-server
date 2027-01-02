import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, onTestFinished, vi } from "vitest";

import { AppIntlProvider, createAppIntl } from "@/i18n";
import { makeItemDetail } from "@/pages/ItemDetail/itemDetail.test-support";
import { useDetailWatchTogether } from "./DetailWatchTogether";
import { StartPartySheet } from "./StartPartySheet";

const mocks = vi.hoisted(() => ({
  createRoom: vi.fn(async () => ({
    room: {
      room_id: "room-1",
      code: "ABCD",
      invite_path: "/join/ABCD",
      guest_control_policy: "host_only",
      guests_can_seek: false,
    },
    room_access_token: "proof",
  })),
  stage: vi.fn(async () => ({})),
  replace: vi.fn(async () => ({})),
  phase: null as "lobby" | "playing" | null,
  setPolicy: vi.fn(),
  publicUrl: undefined as string | undefined,
  copyInvite: vi.fn(async () => true),
}));

vi.mock("@/components/watchtogether/usePartyUpgrades", () => ({ usePartyUpgrades: () => true }));
vi.mock("@/api/v2/watchTogetherPolicy", () => ({ updateRoomPolicy: mocks.setPolicy }));
vi.mock("@/hooks/useViewTransition", () => ({ useViewTransitionNavigate: () => vi.fn() }));
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => null }));
vi.mock("@/hooks/queries/settingValues", () => ({
  useSettingValue: () => ({
    value: "host_only",
    isSuccess: true,
    isFetching: false,
    refetch: vi.fn(),
  }),
}));
vi.mock("@/hooks/queries/episodes", () => ({
  useSeasonEpisodes: vi.fn(),
  useSeasons: vi.fn(),
}));
vi.mock("./hooks/useLiveRoomPresence", () => ({
  useLiveRoomPresence: () =>
    mocks.phase
      ? {
          room_id: "r",
          code: "ABCD",
          role: "host",
          phase: mocks.phase,
          selection_mode: "host_pick",
          token: "proof",
        }
      : null,
}));
vi.mock("@/api/v2/watchTogetherSelection", () => ({ selectRoomItem: mocks.replace }));
vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/api/v2/watchTogetherCreate", () => ({
  captureRoomCreationDraft: () => ({ authority: {}, body: {} }),
}));
vi.mock("@/lib/watchTogether", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/watchTogether")>()),
  createWatchTogetherRoom: mocks.createRoom,
}));
vi.mock("@/hooks/queries/serverConnections", () => ({
  usePublicServerURL: () => ({ data: mocks.publicUrl }),
}));
vi.mock("@/api/v2/watchTogetherStage", () => ({ stageRoomItem: mocks.stage }));
vi.mock("@/lib/watchTogetherActions", () => ({ copyWatchTogetherInvite: mocks.copyInvite }));

beforeEach(() => {
  mocks.phase = null;
  mocks.publicUrl = undefined;
  mocks.copyInvite.mockClear();
  mocks.setPolicy.mockClear();
  mocks.replace.mockClear();
  mocks.stage.mockClear();
});
afterEach(cleanup);

const createButton = () => screen.getByRole("button", { name: "Create party & copy invite" });

const expectStaged = (contentId: string) =>
  waitFor(() =>
    expect(mocks.stage).toHaveBeenCalledWith(
      "room-1",
      { content_id: contentId, library_id: undefined },
      expect.anything(),
    ),
  );
function LiveDetails() {
  const { menu, sheet } = useDetailWatchTogether({
    item: makeItemDetail("movie", { title: "Signal" }),
    target: { content_id: "movie", title: "Signal" },
  });
  return (
    <>
      <button type="button" onClick={menu?.liveRoom?.onPlay}>
        Pick
      </button>
      {sheet}
    </>
  );
}
it("requires confirmation before replacing active playback from details", async () => {
  mocks.phase = "playing";
  render(<LiveDetails />);
  fireEvent.click(screen.getByRole("button", { name: "Pick" }));
  expect(mocks.replace).not.toHaveBeenCalled();
  fireEvent.click(await screen.findByRole("button", { name: "Play Signal for everyone" }));
  expect(mocks.replace).toHaveBeenCalledTimes(1);
});

it("names an untitled episode in the host's language", () => {
  const german = createAppIntl("de", {
    "web.detail.episodes.numbered": [
      { type: 0, value: "Folge " },
      { type: 1, value: "episode" },
    ],
  });
  const episode = { content_id: "episode-2", title: "Episode 2", episode_number: 2 };
  render(
    <AppIntlProvider intl={german}>
      <StartPartySheet
        open
        onOpenChange={vi.fn()}
        item={makeItemDetail("episode", episode)}
        defaultTarget={{ ...episode, subtitle: "S1 E2" }}
        seriesId="series"
      />
    </AppIntlProvider>,
  );
  expect(screen.getAllByText(/Folge 2/)).toHaveLength(2);
  expect(screen.queryByText(/Episode 2/)).toBeNull();
});

it("grants seeking only when the host explicitly chooses everyone before creating a room", async () => {
  mocks.setPolicy.mockResolvedValueOnce({
    room: { guest_control_policy: "guest_play_pause", guests_can_seek: true },
  });
  render(
    <StartPartySheet
      open
      onOpenChange={vi.fn()}
      item={makeItemDetail("movie", { title: "Signal" })}
      defaultTarget={{ content_id: "movie", title: "Signal" }}
    />,
  );
  fireEvent.click(screen.getByLabelText("Everyone can play, pause, seek and skip intros"));
  fireEvent.click(createButton());
  await expectStaged("movie");
  expect(mocks.setPolicy).toHaveBeenCalledWith(
    "room-1",
    "guest_play_pause",
    expect.anything(),
    true,
  );
});

it("creates with the page's address until the public URL is known, then lets the host choose", async () => {
  const sheet = () => (
    <StartPartySheet
      open
      onOpenChange={vi.fn()}
      item={makeItemDetail("movie", { title: "Signal" })}
      defaultTarget={{ content_id: "movie", title: "Signal" }}
    />
  );
  const { rerender } = render(sheet());
  fireEvent.click(createButton());
  await waitFor(() =>
    expect(mocks.copyInvite).toHaveBeenLastCalledWith("/join/ABCD", "ABCD", window.location.origin),
  );
  await waitFor(() => expect(createButton()).toBeEnabled());

  mocks.publicUrl = "https://silo.example.com";
  mocks.createRoom.mockClear();
  const button = createButton();
  button.focus();
  rerender(sheet());
  expect(createButton(), "the focused button once the public URL is known").toBe(button);
  fireEvent.click(createButton());
  const items = await screen.findAllByRole("menuitem");
  expect(items.map((item) => item.textContent)).toEqual(["silo.example.com", window.location.host]);
  expect(mocks.createRoom).not.toHaveBeenCalled();
  fireEvent.click(items[0]!);
  await waitFor(() =>
    expect(mocks.copyInvite).toHaveBeenLastCalledWith(
      "/join/ABCD",
      "ABCD",
      "https://silo.example.com",
    ),
  );
  expect(mocks.createRoom).toHaveBeenCalledTimes(1);
});

it("creates one party from a held key or a double click on an address", async () => {
  // jsdom runs no animations, and a menu without one is gone after the first pick.
  const computed = window.getComputedStyle.bind(window);
  const style = vi.spyOn(window, "getComputedStyle").mockImplementation((element, pseudo) => {
    const result = computed(element, pseudo);
    if (element.getAttribute("role") !== "menu") return result;
    return new Proxy(result, {
      get: (target, key) =>
        key === "animationName"
          ? `menu-${element.getAttribute("data-state")}`
          : Reflect.get(target, key, target),
    });
  });
  onTestFinished(() => style.mockRestore());
  mocks.publicUrl = "https://silo.example.com";
  mocks.createRoom.mockClear();
  render(
    <StartPartySheet
      open
      onOpenChange={vi.fn()}
      item={makeItemDetail("movie", { title: "Signal" })}
      defaultTarget={{ content_id: "movie", title: "Signal" }}
    />,
  );
  fireEvent.click(createButton());
  const item = await screen.findByRole("menuitem", { name: "silo.example.com" });
  fireEvent.keyDown(item, { key: "Enter", repeat: true });
  expect(mocks.createRoom, "with the key that opened the menu still held").not.toHaveBeenCalled();
  fireEvent.click(item);
  expect(item.isConnected, "the item while the menu closes").toBe(true);
  fireEvent.click(item);
  await waitFor(() => expect(mocks.copyInvite).toHaveBeenCalled());
  expect(mocks.createRoom).toHaveBeenCalledTimes(1);
});
