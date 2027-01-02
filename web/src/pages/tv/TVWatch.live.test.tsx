// @vitest-environment jsdom
import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import { useContext, type ReactNode } from "react";
import { useLocation } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import type { TVTune } from "@/api/v2/tv";
import type { TVLiveSession, TVLiveSessionStart } from "@/api/v2/tvLive";
import { browser } from "@/lib/tv/liveHevc.test-support";
import { tellTVSessionEnded } from "@/lib/tv/sessionEnded";
import started from "../../../../contracts/api/v2/fixtures/tv_live_session_started.json";
import {
  channel,
  iso,
  MINUTE,
  mountedPlayers,
  onAir,
  renderWatch,
  resetWatchHarness,
  server,
} from "./TVWatch.test-support";
import TVWatch from "./TVWatch";
import { CaptionWishContext } from "@/components/tv/useLiveCaptions";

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
vi.mock("@/player/start-v2", () => ({
  playbackCapabilitiesV2: async () => ({ installation_id: "install-1" }),
}));

/** Channels whose start the server refuses. */
const dead = new Set<string>();
const starts: string[] = [];
/** What each start said the player takes. */
const said: TVLiveSessionStart["client_capabilities"][] = [];
/** Channels whose session the server has ended for a change. */
const released = new Set<string>();
vi.mock("@/api/v2/tvLive", () => {
  const session = (id: string) => ({ ...(started as TVLiveSession), id });
  return {
    startTVLiveSession: async (channelId: string, body: TVLiveSessionStart) => {
      starts.push(channelId);
      said.push(body.client_capabilities);
      if (dead.has(channelId)) throw v2Problem(422, "tv_unsupported_source", "Cannot be played.");
      return { ...session(`s-${channelId}`), channel_id: channelId };
    },
    readTVLiveSession: async (id: string) =>
      released.has(id.slice(2))
        ? { ...session(id), state: "ended", end_reason: "replaced" }
        : session(id),
    heartbeatTVLiveSession: async (id: string) => session(id),
    stopTVLiveSession: async () => {},
  };
});
/** Whether the player stand-in draws the program's header, which names the channel once more. */
const draws = { header: false };
vi.mock("@/components/tv/LivePlayer", () => ({
  LivePlayer: function PlayerStandIn({
    channel,
    header,
    onChannelUp,
    onListOpenChange,
  }: {
    channel: { name: string };
    header: ReactNode;
    onChannelUp?: () => void;
    onListOpenChange: (open: boolean) => void;
  }) {
    const [captions, setCaptions] = useContext(CaptionWishContext)!;
    return (
      <>
        {draws.header ? header : null}
        <button type="button" onClick={onChannelUp}>
          Up from {channel.name}
        </button>
        <button type="button" onClick={() => onListOpenChange(true)}>
          List
        </button>
        <button
          type="button"
          aria-pressed={captions !== null}
          onClick={() => setCaptions({ label: "", number: 1 })}
        >
          Captions
        </button>
      </>
    );
  },
}));
vi.mock("./LiveTV", () => ({
  default: function GuideStandIn() {
    return <p data-testid="docked-guide">{useLocation().search}</p>;
  },
}));

const liveTune = (): TVTune => ({
  status: "session_required",
  mode: "live",
  server_time: iso(Date.now()),
  lineup_revision: "rev",
});
beforeEach(() => {
  resetWatchHarness();
  draws.header = false;
  dead.clear();
  released.clear();
  starts.length = 0;
  said.length = 0;
  server.channels = ["One", "Two", "Three", "Four"].map((name, index) => ({
    ...channel(`ch-${index + 1}`, name, String(index + 1)),
    mode: "live",
  }));
  for (const { id } of server.channels as { id: string }[]) server.tunes.set(id, [liveTune]);
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("asks for HEVC within the viewer's bitrate limit", async () => {
  browser();
  server.capabilities.live_hevc = true;
  server.settings = {};
  server.maxBitrateKbps = 2_000;
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await screen.findByRole("button", { name: "Up from One" });
  expect(said).toMatchObject([{ video_codecs: ["hevc"], max_bitrate: 2_000_000 }]);
});

it.each([
  ["their settings", { settings: undefined }],
  // There the limit is another setting, if the server has it.
  ["whether it keeps one for mobile data", { settings: {}, networkTier: "cellular" as const }],
])("asks for H.264 while %s can't be read", async (_name, known) => {
  browser();
  server.capabilities.live_hevc = true;
  Object.assign(server, known);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await screen.findByRole("button", { name: "Up from One" }, { timeout: 5_000 });
  expect(said).toEqual([{}]);
});

it("opens the guide on every channel at a later program picked from the channel list", async () => {
  Object.assign((server.channels as object[])[2]!, {
    matched: {
      by: "upcoming",
      program_id: "p-1",
      program_title: "Three Lanterns",
      program_start_at: iso(Date.now() + 3 * 60 * MINUTE),
      program_end_at: iso(Date.now() + 4 * 60 * MINUTE),
    },
  });
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  fireEvent.click(await screen.findByRole("button", { name: "List" }));
  fireEvent.change(await screen.findByRole("searchbox"), { target: { value: "three" } });
  const row = await screen.findByRole("button", {
    name: /^3 Three · Show Three Lanterns in the guide, /,
  });
  expect(row).toHaveTextContent(/Three Lanterns\s*\S*\s*\d/);
  fireEvent.click(row);
  const address = new URLSearchParams((await screen.findByTestId("docked-guide")).textContent!);
  expect(address.get("channel")).toBe("ch-3");
  // Named, and empty: the filter the guide was left on is not brought back over it.
  expect(address.get("group")).toBe("");
  // The channel goes on playing: nothing was tuned.
  expect(starts).toEqual(["ch-1"]);
});

it("keeps the player's controls in reach on a channel whose own details can't be read", async () => {
  draws.header = true;
  server.channelsFail = true;
  server.channels = [];
  const { program } = onAir("a", 1, Date.now() + 30 * MINUTE)();
  server.tunes.set("ch-1", [() => ({ ...liveTune(), program })]);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  const up = await screen.findByRole("button", { name: /^Up from/ }, { timeout: 5_000 });
  const details = screen.queryByRole("button", { name: "Program details" });
  if (details) fireEvent.click(details);
  // Details that can't be drawn must not leave the picture waiting behind them.
  expect(up.closest("[inert]")).toBeNull();
});

/** `count` live channels, each beside the next; `dead` ones are refused. */
function lineupOf(count: number, ...refused: number[]) {
  server.channels = Array.from({ length: count }, (_, index) => ({
    ...channel(`ch-${index + 1}`, `N${index + 1}`, String(index + 1)),
    mode: "live",
  }));
  for (const { id } of server.channels as { id: string }[]) server.tunes.set(id, [liveTune]);
  for (const number of refused) dead.add(`ch-${number}`);
}
const press = (key: "PageUp" | "PageDown") => fireEvent.keyDown(document.body, { key });
const playing = (name: string) => screen.findByRole("button", { name: `Up from ${name}` });
const refusedLast = (name: string) =>
  waitFor(() =>
    expect(server.toastError).toHaveBeenLastCalledWith(
      `Couldn’t switch to ${name}`,
      expect.anything(),
    ),
  );

it("counts from the channel refused after several quick presses, however far it is", async () => {
  lineupOf(6, 2, 3, 4);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  for (let presses = 0; presses < 3; presses++) press("PageUp");
  await refusedLast("4 N4");
  await playing("N1");
  press("PageUp");
  await playing("N5");
  expect(starts).toEqual(["ch-1", "ch-4", "ch-5"]);
});

it("loses no press that comes before the page has drawn, or knows, the channel to go to", async () => {
  lineupOf(30);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  // One batch: nothing is drawn between them, and they lead past the channels read so far.
  act(() => {
    for (let presses = 0; presses < 13; presses++) press("PageUp");
  });
  await playing("N14");
  act(() => {
    press("PageDown");
    press("PageDown");
  });
  await playing("N12");
});

it("goes on past a dead channel when the one gone back to does not start again either", async () => {
  lineupOf(6, 2, 3);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  // The server closes it for the change, and its source then refuses it too.
  released.add("ch-1");
  dead.add("ch-1");
  press("PageUp");
  await waitFor(() => expect(starts).toEqual(["ch-1", "ch-2", "ch-1"]));
  press("PageUp");
  await waitFor(() => expect(starts.at(-1)).toBe("ch-3"));
  press("PageUp");
  await playing("N4");
  expect(starts).toEqual(["ch-1", "ch-2", "ch-1", "ch-3", "ch-4"]);
});

it("counts from the channel shown again once another was picked, though nothing plays", async () => {
  lineupOf(8, 2, 7);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  released.add("ch-1");
  dead.add("ch-1");
  press("PageUp");
  await waitFor(() => expect(starts).toEqual(["ch-1", "ch-2", "ch-1"]));
  const pick = async (name: string) => {
    fireEvent.click(await screen.findByRole("button", { name: "Channels" }));
    fireEvent.click((await screen.findAllByText(name)).at(-1)!);
  };
  await pick("N7");
  await waitFor(() => expect(starts.at(-1)).toBe("ch-7"));
  await pick("N1");
  await waitFor(() => expect(starts.at(-1)).toBe("ch-1"));
  press("PageUp");
  await waitFor(() => expect(starts.at(-1)).toBe("ch-2"));
});

it("stops stepping when a held key is let go", async () => {
  lineupOf(30);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  const hold = () => fireEvent.keyDown(document.body, { key: "PageUp", repeat: true });
  // Its repeats come faster than the page can follow: nothing is drawn between them.
  act(() => {
    press("PageUp");
    for (let repeats = 0; repeats < 20; repeats++) hold();
  });
  await playing("N2");
  // Held on, it goes on.
  hold();
  await playing("N3");
  expect(starts.at(-1)).toBe("ch-3");
});

it("rests on a channel picked while steps were still waiting", async () => {
  lineupOf(30);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  fireEvent.click(screen.getByRole("button", { name: "List" }));
  const row = (await screen.findAllByText("N3")).at(-1)!;
  act(() => {
    for (let presses = 0; presses < 8; presses++) press("PageUp");
    fireEvent.click(row);
  });
  await playing("N3");
  await act(() => new Promise((resolve) => setTimeout(resolve, 500)));
  expect(starts.at(-1)).toBe("ch-3");
  expect(await playing("N3")).toBeInTheDocument();
});

it("goes one further when a step after a refusal would land on the channel still playing", async () => {
  lineupOf(8, 6);
  renderWatch(<TVWatch />, "/live/watch/ch-5");
  await playing("N5");
  press("PageUp");
  await refusedLast("6 N6");
  await playing("N5");
  press("PageDown");
  await playing("N4");
});

it("counts from the channel playing again once another was picked from the list, though that is refused too", async () => {
  lineupOf(8, 2, 7);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  press("PageUp");
  await refusedLast("2 N2");
  await playing("N1");
  fireEvent.click(screen.getByRole("button", { name: "List" }));
  // Its logo's initials, and its name.
  fireEvent.click((await screen.findAllByText("N7")).at(-1)!);
  await refusedLast("7 N7");
  await playing("N1");
  dead.clear();
  press("PageUp");
  await playing("N2");
});

it("counts from the channel playing again once that one was picked from the list", async () => {
  lineupOf(4, 2);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  press("PageUp");
  await refusedLast("2 N2");
  await playing("N1");
  fireEvent.click(screen.getByRole("button", { name: "List" }));
  fireEvent.click((await screen.findAllByText("N1")).at(-1)!);
  dead.clear();
  press("PageUp");
  await playing("N2");
});

it("counts from the channel playing again after a minute without a press", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  lineupOf(4, 2);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  press("PageUp");
  await refusedLast("2 N2");
  await playing("N1");
  dead.clear();
  await act(() => vi.advanceTimersByTimeAsync(61_000));
  press("PageUp");
  await playing("N2");
});

/** The scheduled player on screen has a moving picture. */
async function picture() {
  await waitFor(() => expect(mountedPlayers()).toHaveLength(1));
  const { props } = mountedPlayers()[0]!;
  act(() => props.onPlaybackStateChange?.({ playing: true, currentTime: 100, duration: 3_600 }));
}
function schedule(...numbers: number[]) {
  for (const number of numbers) {
    (server.channels as { mode: string }[])[number - 1]!.mode = "scheduled";
    server.tunes.set(`ch-${number}`, [onAir(`p${number}`, number, Date.now() + 30 * MINUTE)]);
  }
}

it.each(["playing", "still loading"])(
  "goes back to a scheduled channel that was %s when a live one is refused, and says why",
  async (was) => {
    lineupOf(3, 2);
    schedule(1);
    renderWatch(<TVWatch />, "/live/watch/ch-1");
    await waitFor(() => expect(mountedPlayers()).toHaveLength(1));
    if (was === "playing") await picture();
    press("PageUp");
    await refusedLast("2 N2");
    // Tuned again, so it plays from where the channel is now.
    await picture();
    expect(server.tuneCalls).toEqual(["ch-1", "ch-2", "ch-1"]);
    press("PageUp");
    await playing("N3");
    expect(starts).toEqual(["ch-2", "ch-3"]);
  },
);

it("goes back to the channel that had the picture, past one that was still loading", async () => {
  lineupOf(3, 3);
  schedule(1, 2);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await picture();
  press("PageUp");
  await waitFor(() => expect(mountedPlayers()[0]?.props.playbackRequestKey).toContain("p2"));
  press("PageUp");
  await refusedLast("3 N3");
  await waitFor(() => expect(server.tuneCalls).toEqual(["ch-1", "ch-2", "ch-3", "ch-1"]));
});

it("shows a channel that had stopped as live once it is a scheduled one", async () => {
  lineupOf(3);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  await act(() => new Promise((resolve) => setTimeout(resolve, 0)));
  act(() => tellTVSessionEnded("s-ch-1", "stopped_by_admin"));
  await screen.findByText("The channel stopped");
  // An administrator changed it, and the page asks again what it shows.
  schedule(1);
  act(() => void window.dispatchEvent(new Event("online")));
  await picture();
  expect(screen.queryByText("The channel stopped")).toBeNull();
});

it("goes back to the guide and says there that the limit was reached when the stream limits stop the channel", async () => {
  lineupOf(3);
  renderWatch(<TVWatch />, "/live/watch/ch-1", { browse: "?view=grid" });
  await playing("N1");
  act(() => tellTVSessionEnded("s-ch-1", "outranked"));
  expect(await screen.findByText("The guide")).toBeInTheDocument();
  expect(screen.getByTestId("guide-search")).toHaveTextContent("?view=grid");
  expect(server.toastError).toHaveBeenCalledTimes(1);
  expect(server.toastError).toHaveBeenCalledWith(
    "The channel stopped",
    expect.objectContaining({ description: expect.stringContaining("limit was reached") }),
  );
  // It is not started again by itself.
  expect(starts).toEqual(["ch-1"]);
});

it("does not go back to a channel that had stopped when the viewer left it", async () => {
  lineupOf(3, 2);
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  await playing("N1");
  act(() => tellTVSessionEnded("s-ch-1", "stopped_by_admin"));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Up from N1" })).toBeNull());
  press("PageUp");
  await waitFor(() => expect(starts).toEqual(["ch-1", "ch-2"]));
  // The refusal stays on the page, with what to do about it.
  expect(await screen.findByText(/in a format this server/)).toBeInTheDocument();
  expect(server.toastError).not.toHaveBeenCalled();
});

it("steps past refused channels round the end of the lineup too", async () => {
  dead.add("ch-1").add("ch-2");
  renderWatch(<TVWatch />, "/live/watch/ch-4");
  for (const name of ["1 One", "2 Two"]) {
    fireEvent.click(await screen.findByRole("button", { name: "Up from Four" }));
    await waitFor(() =>
      expect(server.toastError).toHaveBeenLastCalledWith(
        `Couldn’t switch to ${name}`,
        expect.anything(),
      ),
    );
  }
  fireEvent.click(await screen.findByRole("button", { name: "Up from Four" }));
  expect(await screen.findByRole("button", { name: "Up from Three" })).toBeInTheDocument();
});

it("keeps captions as the viewer has them from channel to channel, and off in a page opened anew", async () => {
  const page = renderWatch(<TVWatch />, "/live/watch/ch-1");
  await screen.findByRole("button", { name: "Up from One" });
  fireEvent.click(screen.getByRole("button", { name: "Captions", pressed: false }));
  fireEvent.click(screen.getByRole("button", { name: "Up from One" }));
  await screen.findByRole("button", { name: "Up from Two" });
  expect(screen.getByRole("button", { name: "Captions", pressed: true })).toBeInTheDocument();
  page.unmount();
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  expect(await screen.findByRole("button", { name: "Captions", pressed: false })).toBeVisible();
});

it("goes back to the channel that was playing when a change is refused, says why, and steps past the dead one next", async () => {
  dead.add("ch-2").add("ch-3");
  renderWatch(<TVWatch />, "/live/watch/ch-1");
  fireEvent.click(await screen.findByRole("button", { name: "Up from One" }));

  await waitFor(() => expect(server.toastError).toHaveBeenCalled());
  expect(server.toastError).toHaveBeenLastCalledWith(
    "Couldn’t switch to 2 Two",
    expect.objectContaining({ description: expect.stringContaining("a format this server") }),
  );
  fireEvent.click(await screen.findByRole("button", { name: "Up from One" }));
  await waitFor(() =>
    expect(server.toastError).toHaveBeenLastCalledWith(
      "Couldn’t switch to 3 Three",
      expect.anything(),
    ),
  );
  fireEvent.click(await screen.findByRole("button", { name: "Up from One" }));
  expect(await screen.findByRole("button", { name: "Up from Four" })).toBeInTheDocument();
  // The channel that was playing went on: it was never started again.
  expect(starts).toEqual(["ch-1", "ch-2", "ch-3", "ch-4"]);
});
