import { Route, Routes } from "react-router";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  advance,
  allPlayers,
  channel,
  iso,
  MINUTE,
  mountedPlayers,
  onAir,
  type PlayerInstance,
  playerFor,
  players,
  renderWatch,
  resetWatchHarness,
  server,
} from "./TVWatch.test-support";
import {
  activeRecentRoom,
  rememberRecentRoom,
  RECENT_ROOMS_KEY,
} from "@/pages/watchtogether/hooks/useRecentRooms";
import TVWatch from "./TVWatch";
import type { PlayerStartFailure } from "@/player/types";
import { itemKeys } from "@/hooks/queries/keys";

// The harness is in TVWatch.test-support.tsx; the mocks are declared here
// because vi.mock applies to the file that calls it.
vi.mock("sonner", async () => (await import("./TVWatch.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("./TVWatch.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/queries/items", async () => (await import("./TVWatch.test-support")).itemsMock());
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./TVWatch.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/queries/qualityPreference", async () =>
  (await import("./TVWatch.test-support")).qualityPreferenceMock(),
);
vi.mock("@/hooks/queries/seekPreferences", async () =>
  (await import("./TVWatch.test-support")).seekPreferencesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./TVWatch.test-support")).currentProfileMock(),
);
vi.mock("@/playback/watchPlaybackContext", async () =>
  (await import("./TVWatch.test-support")).watchPlaybackMock(),
);
vi.mock("@/playback/PlaybackConfigProvider", async () =>
  (await import("./TVWatch.test-support")).playerConfigMock(),
);
vi.mock("@/playback/playbackQualitySettings", async () =>
  (await import("./TVWatch.test-support")).qualitySettingsMock(),
);
vi.mock("@/pages/watchRouteHelpers", async () =>
  (await import("./TVWatch.test-support")).watchRouteMock(),
);
vi.mock("@/player/components/WatchPage", async () =>
  (await import("./TVWatch.test-support")).watchPageMock(),
);

const auth = { user: { id: 1 }, profile: { id: "profile-1" } };
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => auth }));

vi.mock("./LiveTV", () => ({
  default: () => (
    <>
      <p>Browse channels</p>
      <input type="search" />
      <div role="grid" />
    </>
  ),
}));

const renderPage = (path: string, state?: object) => renderWatch(<TVWatch />, path, state);

beforeEach(resetWatchHarness);
afterEach(() => {
  vi.useRealTimers();
});

it("keeps the same play while browsing the guide and restoring the picture", async () => {
  server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE, 100)]);
  renderPage("/live/watch/ch-2");
  const player = await playerFor("a");
  const toggle = vi.fn();
  const browse = () => fireEvent.click(screen.getByRole("button", { name: "Full Guide" }));
  players.onPlay = toggle;
  browse();
  expect(await screen.findByText("Browse channels")).toBeVisible();
  expect(player.mounted).toBe(true);
  fireEvent.click(screen.getByRole("button", { name: "Pause" }));
  expect(toggle).toHaveBeenCalledOnce();
  fireEvent.keyDown(document.activeElement!, { key: "PageDown" });
  fireEvent.click(screen.getByRole("button", { name: "Return to player" }));
  expect(screen.queryByText("Browse channels")).toBeNull();
  expect(player.mounted).toBe(true);
  expect(server.tuneCalls).toHaveLength(1);
  browse();
  fireEvent.click(await screen.findByRole("button", { name: "Stop playback" }));
  expect(await screen.findByText("The guide")).toBeVisible();
  expect(player.mounted).toBe(false);
});

it("keeps the same play while the program's details are open, and gives focus back", async () => {
  server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE, 100)]);
  renderPage("/live/watch/ch-2");
  const player = await playerFor("a");
  players.onPlay = vi.fn();
  fireEvent.click(screen.getByRole("button", { name: "Program details" }));
  const details = within(await screen.findByRole("dialog", { name: "Program details" }));
  expect(await details.findByText("About a.")).toBeInTheDocument();
  // A digit tunes nothing and opens no list while they are read.
  fireEvent.keyDown(document.body, { key: "4" });
  expect(screen.queryByRole("dialog", { name: "Channels" })).toBeNull();
  fireEvent.click(details.getByRole("button", { name: "Close" }));
  expect(screen.queryByRole("dialog", { name: "Program details" })).toBeNull();
  expect(screen.getByRole("button", { name: "Program details" })).toHaveFocus();
  expect(player.mounted).toBe(true);
  expect(players.onPlay).not.toHaveBeenCalled();
  expect(server.tuneCalls).toHaveLength(1);
});

it("leaves Page Down and digits to the guide while it is docked, and a remote's channel keys to the player", async () => {
  server.channels = ["1", "2", "3"].map((n) => channel(`ch-${n}`, `Channel ${n}`, n));
  for (const { id } of server.channels as { id: string }[])
    server.tunes.set(id, [onAir(id, 4217, Date.now() + 30 * MINUTE)]);
  renderPage("/live/watch/ch-2?dock=1");
  await playerFor("ch-2");
  const grid = await screen.findByRole("grid");
  Object.defineProperty(grid, "clientHeight", { value: 500 });
  // Focus is on the page, as after a click on the dock's text.
  act(() => (document.activeElement as HTMLElement).blur());
  const user = userEvent.setup();
  await user.keyboard("{PageDown}");
  expect(grid.scrollTop).toBeGreaterThan(400);
  await user.keyboard("12");
  expect(screen.getByRole("searchbox")).toHaveValue("12");
  expect(server.tuneCalls).toEqual(["ch-2"]);
  fireEvent.click(screen.getByRole("button", { name: "Return to player" }));
  expect(screen.queryByRole("dialog")).toBeNull();

  fireEvent.click(screen.getByRole("button", { name: "Full Guide" }));
  fireEvent.keyDown(document.body, { key: "ChannelUp" });
  await playerFor("ch-3");
});

it("prepares only the adjacent item and plays what the boundary tune actually names", async () => {
  const end = Date.now() + 30_000;
  server.tunes.set("ch-2", [onAir("a", 4217, end), onAir("replacement", 4220, end + MINUTE)]);
  server.upcoming.set("ch-2", () => [
    { title: "b", startMs: end, endMs: end + MINUTE },
    { title: "c", startMs: end + MINUTE, endMs: end + 2 * MINUTE },
  ]);
  server.preload.mockResolvedValue({ content_id: "item-b", versions: [{ file_id: 4218 }] });
  renderPage("/live/watch/ch-2");
  const first = await playerFor("a");
  expect(server.preload).not.toHaveBeenCalled();
  await advance(26_000);
  expect(server.preload).toHaveBeenCalledOnce();
  expect(server.preload.mock.calls[0]![0]).toBe("item-b");
  expect(server.queryClient?.getQueryData(itemKeys.watchDetail("item-b", 4218))).toMatchObject({
    content_id: "item-b",
  });
  expect(first.mounted).toBe(true);
  expect(server.tuneCalls).toEqual(["ch-2"]);
  await advance(5_000);
  expect((await playerFor("replacement")).props.fileId).toBe(4220);
  expect(allPlayers()).toHaveLength(2);
});

it("does not put an old profile's late preload back into a cleared cache", async () => {
  const end = Date.now() + 30_000;
  server.tunes.set("ch-2", [onAir("a", 4217, end)]);
  server.upcoming.set("ch-2", () => [{ title: "b", startMs: end, endMs: end + MINUTE }]);
  let finish!: (data: unknown) => void;
  server.preload.mockReturnValue(
    new Promise((resolve) => {
      finish = resolve;
    }),
  );
  renderPage("/live/watch/ch-2");
  await playerFor("a");
  await advance(26_000);
  expect(server.preload).toHaveBeenCalledOnce();
  await act(async () => {
    server.queryClient!.clear();
    finish({ content_id: "item-b", versions: [{ file_id: 4218 }] });
  });
  expect(server.queryClient!.getQueryData(itemKeys.watchDetail("item-b", 4218))).toBeUndefined();
});

describe("opening TV from a Watch Party", () => {
  function join(token: string) {
    rememberRecentRoom({
      room: { room_id: "room", code: "CODE", self_role: "guest", phase: "playing" },
      token,
      userId: 1,
      profileId: auth.profile.id,
    });
  }

  beforeEach(() => {
    join("proof");
    server.libraryRequest = { roomId: "room" };
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE, 100)]);
  });

  afterEach(() => {
    localStorage.removeItem(RECENT_ROOMS_KEY);
    auth.profile.id = "profile-1";
  });

  it("waits for Leave and play before stopping the party and tuning a direct link", async () => {
    renderPage("/live/watch/ch-2");
    const play = await screen.findByRole("button", { name: "Leave and play" });
    expect(server.stopLibraryPlayback).not.toHaveBeenCalled();
    expect(server.tuneCalls).toEqual([]);
    fireEvent.click(play);
    await playerFor("a");
    expect(server.stopLibraryPlayback).toHaveBeenCalledOnce();
    expect(activeRecentRoom(1, "profile-1")).toBeNull();
  });

  it("returns to the guide without leaving the party when a restored tune is canceled", async () => {
    server.lastChannel = "ch-2";
    renderPage("/live/watch");
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    await screen.findByText("The guide");
    expect(server.stopLibraryPlayback).not.toHaveBeenCalled();
    expect(server.tuneCalls).toEqual([]);
    expect(activeRecentRoom(1, "profile-1")).toBeTruthy();
  });

  it("drops the pending tune when another profile takes over", async () => {
    const view = renderPage("/live/watch/ch-2");
    await screen.findByRole("button", { name: "Leave and play" });
    auth.profile.id = "profile-2";
    view.rerender(
      <Routes>
        <Route path="/live/watch/:channelId?" element={<TVWatch />} />
        <Route path="/live" element={<p>The guide</p>} />
      </Routes>,
    );
    await screen.findByText("The guide");
    expect(server.tuneCalls).toEqual([]);
    expect(activeRecentRoom(1, "profile-1")).toBeTruthy();
  });

  it("discards a decision for a replaced room token", async () => {
    renderPage("/live/watch/ch-2");
    const play = await screen.findByRole("button", { name: "Leave and play" });
    join("replacement");
    fireEvent.click(play);
    await screen.findByText("The guide");
    expect(server.tuneCalls).toEqual([]);
    expect(activeRecentRoom(1, "profile-1")?.token).toBe("replacement");
  });
});

describe("a tuned channel", () => {
  it("plays the tuned file in channel mode, at the channel's position", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE, 100)]);

    renderPage("/live/watch/ch-2");
    const player = await playerFor("a");

    expect(player.props).toMatchObject({ fileId: 4217, title: "2 Two · Program a" });
    // Channel mode is the one switch that turns the library's affordances off.
    expect(player.props.live).toBeDefined();
    expect(player.props.onMinimize).toBeUndefined();
    expect(player.props.seriesContext).toBeUndefined();
    expect(player.props.resumeHints).toBeUndefined();
    expect(player.props.live!.livePosition()).toBeGreaterThanOrEqual(100);
    expect(screen.getByRole("status")).toHaveTextContent("Program a on 2 Two");
  });

  it("keeps its position to the end of the version the server plays", async () => {
    server.versions = [
      { file_id: 4217, resolution: "2160p", duration: 3600 },
      { file_id: 4300, resolution: "1080p", duration: 4200 },
    ];
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE, 1800)]);
    renderPage("/live/watch/ch-2");
    const player = await playerFor("a");
    const position = () => Math.floor(player.props.live!.livePosition() / 100) * 100;
    expect(position()).toBe(1800);

    // The device can't play the scheduled file, and the server took the longer one.
    await act(async () =>
      player.props.onPlaybackStateChange?.({
        currentTime: 2400,
        duration: 4200,
        playing: true,
        fileId: 4300,
      }),
    );
    expect(position()).toBe(2400);

    // A new start asks for the scheduled file again.
    await act(async () => player.props.live!.onStartFailed!({ transient: true }));
    await advance(6_000);
    expect(position()).toBe(1800);
  });

  it("moves on with a shorter version that started before its beginning was due", async () => {
    server.versions = [
      { file_id: 4217, resolution: "2160p", duration: 3600 },
      { file_id: 4300, resolution: "1080p", duration: 3000 },
    ];
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 58 * MINUTE, 100)]);
    renderPage("/live/watch/ch-2");
    const player = await playerFor("a");
    await act(async () =>
      player.props.onPlaybackStateChange?.({
        currentTime: 0,
        duration: 3000,
        playing: true,
        fileId: 4300,
      }),
    );
    expect(player.props.live!.livePosition()).toBeLessThan(5);

    await advance(60_000);
    expect(player.props.live!.livePosition()).toBeGreaterThanOrEqual(60);
  });

  it("starts one new player for the next program, and ignores the old file's late end", async () => {
    const slotEnd = Date.now() + 10_000;
    server.tunes.set("ch-2", [
      onAir("a", 4217, slotEnd),
      onAir("b", 4218, slotEnd + 30 * MINUTE, 0),
    ]);
    renderPage("/live/watch/ch-2");
    const first = await playerFor("a");

    await advance(11_000);
    const second = await playerFor("b");
    // The outgoing file's `ended` arrives after the next program is set.
    await act(async () => first.props.onEnded?.());
    await advance(5_000);

    expect(first.mounted).toBe(false);
    expect(second.mounted).toBe(true);
    expect(allPlayers()).toHaveLength(2);
    expect(second.props.playbackRequestKey).not.toBe(first.props.playbackRequestKey);
    expect(server.tuneCalls).toEqual(["ch-2", "ch-2"]);
    expect(screen.queryByText("Nothing playing right now")).toBeNull();
  });

  it("does not keep the program before on screen while the next one's catalog item loads", async () => {
    const slotEnd = Date.now() + 10_000;
    server.tunes.set("ch-2", [
      onAir("a", 4217, slotEnd),
      onAir("b", 4218, slotEnd + 30 * MINUTE, 0),
    ]);
    renderPage("/live/watch/ch-2");
    const first = await playerFor("a");
    server.itemsLoading.add("item-b");

    await advance(11_000);

    // The tuner names b. The player of a would show under b's title and be
    // held to b's position.
    expect(first.mounted).toBe(false);
    expect(mountedPlayers()).toEqual([]);
    expect(screen.getByText("Tuning…")).toBeInTheDocument();

    server.itemsLoading.clear();
    await advance(20_000);
    await playerFor("b");
    expect(allPlayers()).toHaveLength(2);
  });

  it("holds the picture when the file ends a moment before its slot, then moves on once", async () => {
    const slotEnd = Date.now() + 10_000;
    server.tunes.set("ch-2", [
      onAir("a", 4217, slotEnd),
      onAir("b", 4218, slotEnd + 30 * MINUTE, 0),
    ]);
    renderPage("/live/watch/ch-2");
    const first = await playerFor("a");

    await advance(9_700);
    await act(async () => first.props.onEnded?.());
    expect(first.mounted).toBe(true);
    expect(screen.queryByText("Nothing playing right now")).toBeNull();

    await advance(2_000);
    await playerFor("b");
    expect(allPlayers()).toHaveLength(2);
    expect(server.tuneCalls).toHaveLength(2);
  });

  it("says nothing is playing when the file is shorter than its slot, with the channel still usable", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 10 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    const first = await playerFor("a");

    await act(async () => first.props.onEnded?.());

    expect(await screen.findByText("Nothing playing right now")).toBeInTheDocument();
    // The next program's time takes the place of "soon".
    expect(screen.getByText("Up next")).toHaveTextContent("Later on ch-2");
    expect(screen.queryByText("The next program starts soon.")).toBeNull();
    expect(screen.getByText("2 Two")).toBeInTheDocument();
    expect(first.mounted).toBe(false);
    expect(screen.getByRole("button", { name: "Next channel" })).toBeInTheDocument();
  });

  it("does not restart a program whose media ends well before its stored length", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 10 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    const first = await playerFor("a");
    await act(async () =>
      first.props.onPlaybackStateChange?.({
        currentTime: 2900,
        duration: 3000,
        playing: true,
        fileId: 4217,
      }),
    );

    await act(async () =>
      first.props.onEnded?.({ positionSeconds: 3000, mediaEndConfirmed: true }),
    );

    expect(await screen.findByText("Nothing playing right now")).toBeInTheDocument();
    await advance(60_000);
    expect(allPlayers()).toHaveLength(1);
  });

  it("goes back to the page it was opened from on Exit, its search with it, also after a channel change", async () => {
    for (const id of ["ch-1", "ch-2"])
      server.tunes.set(id, [onAir(`on-${id}`, 4200, Date.now() + 30 * MINUTE)]);
    renderPage("/live/watch/ch-1", { browse: "q=news&group=Local" });
    await playerFor("on-ch-1");
    fireEvent.click(screen.getByRole("button", { name: "Next channel" }));
    const player = await playerFor("on-ch-2");
    act(() => player.props.onExit?.());
    expect(screen.getByTestId("guide-search")).toHaveTextContent("?q=news&group=Local");
  });

  it("does not lead back into another profile's search", async () => {
    server.tunes.set("ch-1", [onAir("a", 4200, Date.now() + 30 * MINUTE)]);
    renderPage("/live/watch/ch-1", { browse: "q=private+words", profile: "profile-2" });
    const player = await playerFor("a");
    act(() => player.props.onExit?.());
    expect(screen.getByTestId("guide-search")).toBeEmptyDOMElement();
  });

  it("is live from its first picture, however long the start took, until the viewer falls behind", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 60 * MINUTE, 100)]);
    renderPage("/live/watch/ch-2");
    const player = await playerFor("a");
    const report = (currentTime: number, playing = true) =>
      act(async () =>
        player.props.onPlaybackStateChange?.({ currentTime, duration: 5400, playing }),
      );
    // It loads at the file's start, goes to where the channel is, and only then plays.
    await report(0, false);
    await advance(6_000);
    expect(screen.queryByRole("button", { name: "Go to live" })).toBeNull();
    await report(100);
    await advance(3_000);
    await report(100);
    await report(100.5);
    expect(screen.getByText("Live")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Go to live" })).toBeNull();

    await advance(10_000);
    await report(101, false);
    expect(screen.getByRole("button", { name: "Go to live" })).toBeInTheDocument();
  });

  it("stops a library title that was playing in the bar", async () => {
    server.libraryRequest = { contentId: "movie-1" };
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    expect(server.stopLibraryPlayback).toHaveBeenCalled();
  });

  it("goes back to the guide and tunes nothing when TV channels are off", async () => {
    server.capabilities = { state: "disabled", allowed: true };

    renderPage("/live/watch/ch-2");

    expect(await screen.findByText("The guide")).toBeInTheDocument();
    expect(server.tuneCalls).toEqual([]);
    expect(allPlayers()).toEqual([]);
  });
});

describe("a channel with nothing on", () => {
  const nothingOn = (reason: string) => () => ({
    status: "unavailable",
    mode: "scheduled",
    server_time: iso(Date.now()),
    lineup_revision: "rev",
    reason,
    retry_after_seconds: 300,
  });

  it("names the program it starts with, and its day when that is not today", async () => {
    server.upcoming.set("ch-2", () => [
      {
        title: "Late Feature",
        year: 2019,
        startMs: Date.now() + 24 * 60 * MINUTE,
        endMs: Date.now() + 25 * 60 * MINUTE,
      },
    ]);
    server.tunes.set("ch-2", [nothingOn("no_program")]);
    renderPage("/live/watch/ch-2");

    expect(await screen.findByText("Up next")).toHaveTextContent(
      /^Up next\s?Tomorrow \d+:\d\d\s[AP]M\s?Late Feature \(2019\)$/,
    );
    expect(screen.getByText(/This channel has nothing scheduled/)).toBeInTheDocument();
  });

  it("says so without a next program when none is listed", async () => {
    server.upcoming.set("ch-2", () => []);
    server.tunes.set("ch-2", [nothingOn("no_program")]);
    renderPage("/live/watch/ch-2");

    expect(await screen.findByText(/This channel has nothing scheduled/)).toBeInTheDocument();
    expect(screen.queryByText("Up next")).toBeNull();
  });
});

describe("a play that does not start", () => {
  async function failStart(failure: PlayerStartFailure) {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 2 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    const player = await playerFor("a");
    await act(async () => player.props.live!.onStartFailed!(failure));
    return player;
  }

  function expectChannelCard(detail: string) {
    // The channel's own words, with the channel still usable.
    expect(screen.getByText("This program can’t be played right now")).toBeInTheDocument();
    expect(screen.getByText(detail)).toBeInTheDocument();
    expect(screen.getByText("2 Two")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Next channel" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Previous channel" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Full Guide" })).toBeInTheDocument();
    expect(screen.queryByText("Go Back")).toBeNull();
  }

  it("waits for the next program after a failure that will not pass", async () => {
    const failed = await failStart({ transient: false });

    expectChannelCard("The channel continues with the next program.");
    expect(failed.mounted).toBe(false);
    // The same file would fail the same way: nothing is tried while it is on.
    await advance(90_000);
    expect(allPlayers()).toHaveLength(1);

    server.tunes.set("ch-2", [onAir("b", 4218, Date.now() + 30 * MINUTE, 0)]);
    await advance(40_000);
    await playerFor("b");
    expect(allPlayers()).toHaveLength(2);
  });

  it("says when the next program starts, and what it is", async () => {
    server.upcoming.set("ch-2", () => [
      { title: "Tin Whistle", startMs: Date.now() + 2 * MINUTE, endMs: Date.now() + 9 * MINUTE },
    ]);
    await failStart({ transient: false });

    expect(screen.getByText("Up next")).toHaveTextContent(
      /^Up next.*\d:\d\d\s[AP]M\s?Tin Whistle$/,
    );
  });

  it("names no next program while it tries the same one again", async () => {
    await failStart({ transient: true });

    expectChannelCard("Trying again shortly.");
    expect(screen.queryByText("Up next")).toBeNull();
  });

  it("starts the scheduled file when the version chosen in its place is gone", async () => {
    server.versions = [
      { file_id: 4300, resolution: "2160p", duration: 7200 },
      { file_id: 4217, resolution: "1080p", duration: 7200 },
    ];
    // A 404 for the file: the server made no plan, so it names no reason.
    const failed = await failStart({ transient: false, message: "Gone." });

    await waitFor(() => expect(allPlayers()).toHaveLength(2));
    expect([failed.props.fileId, (await playerFor("a")).props.fileId]).toEqual([4300, 4217]);
  });

  it.each([
    ["only 4K versions", ["2160p", "2160p"], /only available in 4K/],
    ["a smaller version too", ["2160p", "1080p"], /^The server’s reason\.$/],
  ])("says why the server refused a program with %s", async (_name, resolutions, reason) => {
    server.versions = resolutions.map((resolution, index) => ({
      file_id: 4217 + index,
      resolution,
      duration: 3600,
    }));

    await failStart({
      transient: false,
      reason: "no_alternate_version",
      message: "The server’s reason.",
    });

    expect(screen.getByText(reason)).toBeInTheDocument();
    expectChannelCard("The channel continues with the next program.");
  });

  it("tries the same program again after a server error, each time after a longer wait", async () => {
    const failed = await failStart({ transient: true });

    expectChannelCard("Trying again shortly.");
    await advance(4_000);
    expect(allPlayers()).toHaveLength(1);
    await advance(1_500);
    const retry = await playerFor("a");
    expect(retry).not.toBe(failed);
    expect(retry.props.playbackRequestKey).toBe(failed.props.playbackRequestKey);

    // It fails again: the second wait is longer than the first.
    await act(async () => retry.props.live!.onStartFailed!({ transient: true }));
    await advance(10_000);
    expect(allPlayers()).toHaveLength(2);
    await advance(6_000);
    await waitFor(() => expect(allPlayers()).toHaveLength(3));
  });

  it("can still change channel from the failure", async () => {
    await failStart({ transient: false });
    server.tunes.set("ch-3", [onAir("c", 4300, Date.now() + 30 * MINUTE)]);

    fireEvent.click(screen.getByRole("button", { name: "Next channel" }));

    const next = await playerFor("c");
    expect(next.props.title).toBe("3 Three · Program c");
  });
});

describe("a play that stops", () => {
  async function playing() {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    return playerFor("a");
  }

  it("starts again where the channel is when the stream ends short of its file", async () => {
    const player = await playing();
    // Twenty minutes into an hour: the stream closed, the program did not end.
    await act(async () =>
      player.props.onPlaybackStateChange?.({ currentTime: 1200, duration: 3600, playing: true }),
    );

    await act(async () => player.props.onEnded?.());

    expect(screen.queryByText("Nothing playing right now")).toBeNull();
    expect(screen.getByText("Trying again shortly.")).toBeInTheDocument();
    await advance(5_500);
    const again = await playerFor("a");
    expect(again).not.toBe(player);
    // The tuner was never told the program ended: it still names this play.
    expect(again.props.playbackRequestKey).toBe(player.props.playbackRequestKey);
    expect(server.tuneCalls).toEqual(["ch-2"]);
  });

  it("takes the end of the file for the end of the program when the stream reached it", async () => {
    const player = await playing();
    await act(async () =>
      player.props.onPlaybackStateChange?.({ currentTime: 3598, duration: 3600, playing: true }),
    );

    await act(async () => player.props.onEnded?.());

    expect(await screen.findByText("Nothing playing right now")).toBeInTheDocument();
  });

  it("starts again by itself when the picture is lost and the server says it may come back", async () => {
    const player = await playing();

    // Storage that is away: the replan was refused as `retryable`.
    await act(async () => player.props.live!.onPlaybackFailed!({ transient: true }));

    expect(screen.getByText("Trying again shortly.")).toBeInTheDocument();
    expect(screen.queryByText("Go Back")).toBeNull();
    expect(player.mounted).toBe(false);
    await advance(5_500);
    expect((await playerFor("a")).mounted).toBe(true);
    expect(allPlayers()).toHaveLength(2);
  });

  it("waits as long as the server asked before the next try", async () => {
    const player = await playing();

    // A start that answered 503 with `Retry-After: 30`.
    await act(async () =>
      player.props.live!.onStartFailed!({ transient: true, retryAfterSeconds: 30 }),
    );

    await advance(25_000);
    expect(allPlayers()).toHaveLength(1);
    await advance(6_000);
    await waitFor(() => expect(allPlayers()).toHaveLength(2));
  });

  it("asks the channel what is on when the play is refused for good", async () => {
    const player = await playing();
    // The file is gone: the server withdrew the slot, and the next tune says so.
    server.tunes.set("ch-2", [
      () => ({
        status: "unavailable",
        mode: "scheduled",
        server_time: iso(Date.now()),
        lineup_revision: "rev",
        reason: "no_program",
        retry_after_seconds: 300,
      }),
    ]);

    await act(async () => player.props.live!.onStartFailed!({ transient: false }));

    expect(await screen.findByText("Nothing playing right now")).toBeInTheDocument();
    expect(server.tuneCalls).toEqual(["ch-2", "ch-2"]);
  });

  it("backs off when a play breaks again right after each start", async () => {
    const first = await playing();
    const breakNow = (player: PlayerInstance) =>
      act(async () => {
        player.props.onPlaybackStateChange?.({ currentTime: 1200, duration: 3600, playing: true });
        player.props.live!.onPlaybackFailed!({ transient: true });
      });

    await breakNow(first);
    await advance(5_500);
    const second = await playerFor("a");
    // It showed a picture for a moment: that is not a play that settled.
    await breakNow(second);
    await advance(10_000);
    expect(allPlayers()).toHaveLength(2);
    await advance(6_000);
    await waitFor(() => expect(allPlayers()).toHaveLength(3));
  });
});

describe("a paused viewer", () => {
  function setVisibility(state: "hidden" | "visible") {
    Object.defineProperty(document, "visibilityState", { configurable: true, value: state });
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
  }
  afterEach(() => {
    Reflect.deleteProperty(document, "visibilityState");
  });

  async function pausedAt(position: number) {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 60 * MINUTE, position)]);
    renderPage("/live/watch/ch-2");
    const player = await playerFor("a");
    for (const [currentTime, playing] of [
      [position - 0.5, true],
      [position, true],
      [position, false],
    ] as const)
      await act(async () =>
        player.props.onPlaybackStateChange?.({ currentTime, duration: 5400, playing }),
      );
    return player;
  }

  it("is offered Go to live once the channel has moved on, though the player reports nothing", async () => {
    const player = await pausedAt(100);
    expect(screen.getByText("Live")).toBeInTheDocument();

    // Paused: the player's position does not move, so it sends no update.
    await advance(10_000);

    fireEvent.click(screen.getByRole("button", { name: "Go to live" }));
    expect(player.transport.seekTo).toHaveBeenCalledOnce();
    expect(player.transport.seekTo.mock.calls[0]![0]).toBeGreaterThanOrEqual(110);
    // Going to live from a pause plays.
    expect(player.transport.playPause).toHaveBeenCalledOnce();
  });

  it("is offered it after a pause right at the first picture too", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 60 * MINUTE, 100)]);
    renderPage("/live/watch/ch-2");
    const player = await playerFor("a");
    for (const playing of [true, false])
      await act(async () =>
        player.props.onPlaybackStateChange?.({ currentTime: 100, duration: 5400, playing }),
      );
    expect(screen.queryByRole("button", { name: "Go to live" })).toBeNull();
    await advance(MINUTE);
    expect(screen.getByRole("button", { name: "Go to live" })).toBeInTheDocument();
  });

  it("keeps their place across a hidden tab while the program is still on", async () => {
    const player = await pausedAt(100);

    setVisibility("hidden");
    // Longer than any timer gap the old sleep detector allowed.
    await advance(3 * MINUTE);
    setVisibility("visible");
    await advance(2_000);

    // The channel was checked, and the same play goes on where it was.
    expect(server.tuneCalls).toEqual(["ch-2", "ch-2"]);
    expect(player.mounted).toBe(true);
    expect(allPlayers()).toHaveLength(1);
    expect(player.transport.seekTo).not.toHaveBeenCalled();
    expect(player.transport.playPause).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Go to live" })).toBeInTheDocument();
  });

  it("is moved to the next program after a hidden tab only when theirs has ended", async () => {
    const slotEnd = Date.now() + 2 * MINUTE;
    server.tunes.set("ch-2", [
      onAir("a", 4217, slotEnd),
      onAir("b", 4218, slotEnd + 30 * MINUTE, 60),
    ]);
    renderPage("/live/watch/ch-2");
    const first = await playerFor("a");
    await act(async () =>
      first.props.onPlaybackStateChange?.({ currentTime: 100, duration: 220, playing: false }),
    );

    setVisibility("hidden");
    await advance(3 * MINUTE);
    setVisibility("visible");

    const second = await playerFor("b");
    expect(first.mounted).toBe(false);
    expect(second.props.fileId).toBe(4218);
    expect(allPlayers()).toHaveLength(2);
  });
});
