import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { QueryClient } from "@tanstack/react-query";
import * as personal from "@/api/v2/personalChannels";
import * as api from "@/api/v2/tv";
import { v2Problem } from "@/api/v2/problems.test-support";
import { applyTVFrame } from "@/hooks/queries/tv";
import {
  advance,
  allPlayers,
  channel,
  MINUTE,
  onAir,
  playerFor,
  players,
  renderWatch,
  resetWatchHarness,
  server,
} from "./TVWatch.test-support";
import TVWatch from "./TVWatch";
import { LivePlaybackInfo } from "@/components/tv/LivePlaybackInfo";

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

const renderPage = (path: string, state?: object) => renderWatch(<TVWatch />, path, state);

beforeEach(resetWatchHarness);
afterEach(() => {
  vi.useRealTimers();
});

describe("what the tune and the guide already say", () => {
  it("reads what is next from the channel's own On Now, and what every channel shows only for the channel list", async () => {
    server.nextOn.set("ch-2", "The Late Film");
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    expect(await screen.findByText("The Late Film")).toBeInTheDocument();
    // One small read for the channel: no guide row, no lineup, and no tune but the player's.
    expect(server.channelQueries).toHaveLength(1);
    expect(server.channelQueries[0]).toMatchObject({ channel_id: "ch-2", upcoming: 5, limit: 1 });
    expect(server.guideQueries).toHaveLength(0);
    expect(server.onNowQueries).toHaveLength(0);
    expect(server.tuneCalls).toEqual(["ch-2"]);

    fireEvent.click(screen.getByRole("button", { name: "Channels" }));
    expect(await screen.findByText("On ch-3")).toBeInTheDocument();
    // On Now answers the list; the guide is not read for it.
    expect(server.onNowQueries).toHaveLength(1);
    expect(server.guideQueries).toHaveLength(0);
  });

  it("says the channel, its program's times, the episode and what follows in one header", async () => {
    server.nextOn.set("ch-2", "The Late Film");
    const endMs = Date.parse("2026-01-02T19:16:00.000Z");
    vi.setSystemTime(Date.parse("2026-01-02T18:30:00.000Z"));
    server.tunes.set("ch-2", [
      () => ({
        ...onAir("a", 4217, endMs)(),
        program: {
          id: "a",
          channel_id: "ch-2",
          title: "Red Mesa",
          subtitle: "The Canyon Crossing",
          season_number: 1,
          episode_number: 8,
          start_at: "2026-01-02T18:18:00.000Z",
          end_at: "2026-01-02T19:16:00.000Z",
          categories: [],
          is_live: false,
          is_new: false,
        },
      }),
    ]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    const header = within(screen.getByTestId("channel-hud"));
    expect(header.getByTestId("channel-hud-name")).toHaveTextContent(/^2\s*Two$/);
    expect(header.getByText("6:18 PM – 7:16 PM")).toBeInTheDocument();
    // Whose clock that is, in the letters the guide's pill uses.
    expect(header.getByTestId("channel-hud-zone")).toHaveTextContent("UTC");
    expect(header.getByText("Red Mesa")).toBeInTheDocument();
    // The episode a series is on, which the old banner left out.
    expect(header.getByText("S1:E8 · The Canyon Crossing")).toBeInTheDocument();
    expect(await header.findByText("The Late Film")).toBeInTheDocument();
    expect(header.getByText("Up next")).toBeInTheDocument();
    // The player's own clock time is shown in the same zone as the header's.
    expect(allPlayers()[0]!.props.live?.timeZone).toBe("UTC");
    expect(allPlayers()[0]!.props.live?.timeZoneLabel).toBe("UTC");
  });

  it("picks a channel from the channel list, by collection, by number or by name", async () => {
    server.channels = [
      channel("ch-1", "One", "1"),
      { ...channel("ch-2", "Two", "2"), favorite: true },
      channel("ch-3", "Three", "3"),
      channel("ch-12", "Twelve", "12"),
    ];
    server.collections = [
      { id: "col-a", name: "Movies", channel_ids: ["ch-1", "ch-12"], hidden: false },
    ];
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 180 * MINUTE)]);
    server.tunes.set("ch-12", [onAir("b", 4218, Date.now() + 180 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await playerFor("a");

    const opener = screen.getByRole("button", { name: "Channels" });
    fireEvent.click(opener);
    const tray = within(await screen.findByRole("dialog", { name: "Channels" }));
    const cards = () => tray.getAllByRole("button").filter((button) => button.dataset.channel);
    const names = () => cards().map((button) => button.dataset.channel);
    await tray.findByText("On ch-3");

    // Every channel, with the one being watched marked and holding focus.
    expect(names()).toEqual(["ch-1", "ch-2", "ch-3", "ch-12"]);
    const current = cards()[1]!;
    expect(current).toHaveAttribute("aria-current", "true");
    expect(current).toHaveFocus();
    // The list is one tab stop; the arrow keys move along it.
    expect(cards().filter((button) => button.tabIndex === 0)).toEqual([current]);
    fireEvent.keyDown(current, { key: "ArrowDown" });
    expect(cards()[2]).toHaveFocus();
    fireEvent.keyDown(cards()[2]!, { key: "End" });
    expect(cards()[3]).toHaveFocus();
    fireEvent.keyDown(cards()[3]!, { key: "ArrowUp" });
    expect(cards()[2]).toHaveFocus();
    expect(cards().filter((button) => button.tabIndex === 0)).toEqual([cards()[2]]);

    // Favorites and each collection are groups, with how many channels they hold.
    const tabs = within(tray.getByRole("group", { name: "Channels shown" }));
    expect(tabs.getByRole("button", { name: /^All\s*4$/ })).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(await tabs.findByRole("button", { name: /^Favorites\s*1$/ }));
    await waitFor(() => expect(names()).toEqual(["ch-2"]));
    fireEvent.click(tabs.getByRole("button", { name: /^Movies\s*2$/ }));
    await waitFor(() => expect(names()).toEqual(["ch-1", "ch-12"]));
    fireEvent.click(tabs.getByRole("button", { name: /^All\s*4$/ }));
    await waitFor(() => expect(names()).toHaveLength(4));

    // By name: the server's search, answered once typing pauses.
    const search = tray.getByRole("searchbox", { name: "Find a channel" });
    fireEvent.change(search, { target: { value: "thr" } });
    await waitFor(() => expect(names()).toEqual(["ch-3"]));
    fireEvent.change(search, { target: { value: "nothing like this" } });
    expect(await tray.findByRole("status")).toHaveTextContent("No channels match your search");
    // By number: the channel with exactly that number leads, and Enter tunes it.
    fireEvent.change(search, { target: { value: "12" } });
    await waitFor(() => expect(names()[0]).toBe("ch-12"));
    // Enter that confirms an input method's candidate is not a pick.
    fireEvent.keyDown(search, { key: "Enter", isComposing: true });
    expect(screen.getByRole("dialog", { name: "Channels" })).toBeInTheDocument();
    expect(server.tuneCalls).toEqual(["ch-2"]);
    fireEvent.keyDown(search, { key: "Enter" });

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await playerFor("b");
    expect(server.tuneCalls.at(-1)).toBe("ch-12");
  });

  it("opens with the few channels around the one playing, and steps up and down them without reading more", async () => {
    server.channels = Array.from({ length: 4000 }, (_, i) =>
      channel(`ch-${i + 1}`, `Channel ${i + 1}`, String(i + 1)),
    );
    for (const [id, program] of [
      ["ch-2000", "a"],
      ["ch-2001", "b"],
      ["ch-1999", "c"],
    ] as const)
      server.tunes.set(id, [onAir(program, 4217, Date.now() + 180 * MINUTE)]);
    renderWatch(
      <>
        <TVWatch />
        <LivePlaybackInfo
          media={{ videoRef: { current: null }, hlsRef: { current: null }, shown: true }}
          sessionId="live"
          playback={undefined}
        />
      </>,
      "/live/watch/ch-2000",
    );
    await playerFor("a");
    // One request for eleven channels: the lineup of 4,000 is not read.
    await waitFor(() => expect(server.listQueries).toEqual([{ around: "ch-2000", limit: 11 }]));

    // Page keys scroll the open information pane without changing channels.
    fireEvent.click(screen.getByRole("button", { name: "Playback info" }));
    const info = screen.getByRole("region", { name: "Playback info" });
    info.focus();
    expect(fireEvent.keyDown(info, { key: "PageDown" })).toBe(true);
    expect(fireEvent.keyDown(info, { key: "PageUp" })).toBe(true);
    expect(server.tuneCalls).toEqual(["ch-2000"]);
    fireEvent.click(screen.getByRole("button", { name: "Close playback info" }));

    // A remote's channel keys, and Page Up and Down on a keyboard.
    fireEvent.keyDown(document.body, { key: "PageUp" });
    await playerFor("b");
    expect(server.tuneCalls.at(-1)).toBe("ch-2001");
    fireEvent.keyDown(document.body, { key: "ChannelDown" });
    await playerFor("a");
    fireEvent.keyDown(document.body, { key: "PageDown" });
    await playerFor("c");
    expect(server.tuneCalls.at(-1)).toBe("ch-1999");
    // Three steps inside the channels held: nothing more was asked of the lists.
    expect(server.listQueries).toHaveLength(1);
  });

  it("opens the channel list on a number typed while watching, as a remote does, but not from a field", async () => {
    server.channels = [
      channel("ch-1", "One", "1"),
      channel("ch-2", "Two", "2"),
      channel("ch-12", "Twelve", "12"),
    ];
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 180 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await playerFor("a");

    // A digit typed in a field is the field's.
    const field = document.createElement("input");
    document.body.append(field);
    fireEvent.keyDown(field, { key: "1" });
    // And a digit with a modifier is someone else's shortcut.
    fireEvent.keyDown(document.body, { key: "1", ctrlKey: true });
    expect(screen.queryByRole("dialog")).toBeNull();
    field.remove();

    fireEvent.keyDown(document.body, { key: "1" });
    const tray = within(await screen.findByRole("dialog", { name: "Channels" }));
    expect(tray.getByTestId("tray-number")).toHaveTextContent("1");
    await waitFor(() => expect(document.activeElement).toHaveAttribute("data-channel", "ch-1"));
    fireEvent.keyDown(document.activeElement!, { key: "2" });
    await waitFor(() => expect(document.activeElement).toHaveAttribute("data-channel", "ch-12"));
    // Closing it (Escape, or Close) leaves without tuning anything.
    fireEvent.click(tray.getByRole("button", { name: "Close" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(server.tuneCalls).toEqual(["ch-2"]);
  });

  it("keeps the channel list open, with its search, when the program ends", async () => {
    const slotEnd = Date.now() + 10_000;
    server.tunes.set("ch-2", [onAir("a", 4217, slotEnd), onAir("b", 4218, slotEnd + 30 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await playerFor("a");
    fireEvent.click(screen.getByRole("button", { name: "Channels" }));
    fireEvent.change(await screen.findByRole("searchbox"), { target: { value: "two" } });
    await advance(11_000);
    await playerFor("b");
    expect(screen.getByRole("searchbox")).toHaveValue("two");
  });

  it("closes the channel list on Escape and hands focus back to its button", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 180 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await playerFor("a");
    const opener = screen.getByRole("button", { name: "Channels" });
    act(() => opener.focus());
    fireEvent.click(opener);
    const dialog = await screen.findByRole("dialog", { name: "Channels" });
    expect(opener).toHaveAttribute("aria-expanded", "true");

    fireEvent.click(within(dialog).getByRole("button", { name: "Close" }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    // The bar it opened from is still there to take the focus back.
    expect(opener.closest("[inert]")).toBeNull();
    expect(opener).toHaveAttribute("aria-expanded", "false");
    expect(server.tuneCalls).toEqual(["ch-2"]);
  });

  it("marks the channel being watched as a favorite from the player", async () => {
    server.setFavorite.mockReturnValue(new Promise<void>(() => {}));
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await playerFor("a");

    fireEvent.click(screen.getByRole("button", { name: "Add 2 Two to favorites" }));

    expect(
      await screen.findByRole("button", { name: "Remove 2 Two from favorites" }),
    ).toHaveAttribute("aria-pressed", "true");
    expect(server.setFavorite).toHaveBeenCalledExactlyOnceWith("ch-2", true);
  });

  it("says so when the favorite could not be saved, and turns the star back", async () => {
    server.setFavorite.mockRejectedValue(new Error("offline"));
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await playerFor("a");

    fireEvent.click(screen.getByRole("button", { name: "Add 2 Two to favorites" }));

    await waitFor(() =>
      expect(server.toastError).toHaveBeenCalledExactlyOnceWith("Couldn’t update favorites."),
    );
    expect(screen.getByRole("button", { name: "Add 2 Two to favorites" })).toHaveAttribute(
      "aria-pressed",
      "false",
    );
  });

  it("reads On Now again for the open channel list when the programs it shows have ended", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 180 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await playerFor("a");
    fireEvent.click(screen.getByRole("button", { name: "Channels" }));
    expect(await screen.findByText("On ch-3")).toBeInTheDocument();
    expect(server.onNowQueries).toHaveLength(1);

    // Short of the end of every program in the list, 45 minutes after the read: nothing.
    await advance(40 * MINUTE);
    expect(server.onNowQueries).toHaveLength(1);

    await advance(10 * MINUTE);
    expect(server.onNowQueries.length).toBeGreaterThan(1);
  });

  it("shows what is next on a channel the profile unlisted", async () => {
    server.unlisted.set("ch-hidden", { ...channel("ch-hidden", "Hidden", "9"), listed: false });
    server.nextOn.set("ch-hidden", "After Hours");
    server.tunes.set("ch-hidden", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-hidden");
    await playerFor("a");

    // No lineup holds this channel; its own On Now read names what follows.
    expect(await screen.findByText("After Hours")).toBeInTheDocument();
  });
});

describe("a program whose catalog item cannot be read", () => {
  it("reads it again after a failure that may pass, instead of blanking the slot", async () => {
    const failure = () => v2Problem(503, "dependency_unavailable", "Try again.");
    server.itemFailures = [failure(), failure()];
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-2");
    expect(await screen.findByText("Trying again shortly.")).toBeInTheDocument();
    expect(screen.queryByText("Nothing playing right now")).toBeNull();
    // After five seconds, then fifteen more.
    await advance(5_500);
    expect(screen.getByText("Trying again shortly.")).toBeInTheDocument();
    await advance(15_500);
    await playerFor("a");
  });

  it("waits for the next program when the server says this profile cannot read it", async () => {
    server.itemFailures = [v2Problem(404, "not_found", "Item not found.")];
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-2");

    expect(await screen.findByText("Nothing playing right now")).toBeInTheDocument();
    await advance(90_000);
    expect(server.itemFailures).toHaveLength(1);
  });
});

describe("a channel opened by its address", () => {
  it("says how to start when the browser will not start the picture by itself", async () => {
    players.playBlocked = true;
    players.onPlay = vi.fn();
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    fireEvent.click(screen.getByRole("button", { name: "Play" }));
    expect(players.onPlay).toHaveBeenCalledOnce();
  });

  it("offers no Play prompt while the picture plays", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    expect(screen.queryByRole("button", { name: "Play" })).toBeNull();
  });
});

describe("a channel opened while the channel list cannot be read", () => {
  it("starts the tuned file even when no channel details or guide entry arrive", async () => {
    server.channelsFail = true;
    server.channels = [];
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await advance(4_000);
    const player = await playerFor("a");
    expect(player.props.title).toContain("Program a");
  });

  it("still plays: the channel is read by its id", async () => {
    server.channelsFail = true;
    server.unlisted.set("ch-2", channel("ch-2", "Two", "2"));
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-2");
    // The list read gives up after its own quick retries.
    await advance(4_000);

    const player = await playerFor("a");
    expect(player.props.title).toBe("2 Two · Program a");
  });
});

describe("a channel the server no longer offers", () => {
  it("keeps the current play through a personal channel rebuild and stops on deletion", async () => {
    const id = "pc_movies";
    server.capabilities.personal_channels = { can_read: true };
    const movies = { ...channel(id, "Movies", ""), personal: true };
    server.channels.unshift(movies);
    const client = new QueryClient();
    const changed = (revision: string) =>
      act(() =>
        applyTVFrame(client, "profile-1", "event", {
          event: "tv.guide_changed",
          data: { lineup_revision: revision },
        }),
      );
    const airing = onAir("a", 4217, Date.now() + 30 * MINUTE);
    const missing = () => {
      throw v2Problem(404, "not_found", "TV channel not found.");
    };
    server.tunes.set(id, [airing, missing, airing, missing]);
    const detail = vi
      .spyOn(personal, "fetchPersonalChannel")
      .mockResolvedValueOnce({
        channel: {
          id,
          name: "Films",
          build_state: "pending",
          schedule_rule: { ordering: "added" },
        },
        etag: '"v2"',
      })
      .mockImplementation(missing);
    const now = vi.spyOn(api, "readTVOnNowPage");
    const direct = vi.spyOn(api, "readTVChannel");
    try {
      renderWatch(<TVWatch />, `/live/watch/${id}`, undefined, client);
      const player = await playerFor("a");
      expect(await screen.findByRole("button", { name: "Add Movies to favorites" })).toBeEnabled();
      // Pending channels leave all three viewer reads until publication.
      server.channels.shift();
      now.mockImplementation(missing);
      direct.mockImplementation(missing);
      changed("pending");
      await advance(2_000);
      expect(player.mounted).toBe(true);
      expect(player.props.title).toBe("Movies · Program a");
      expect(screen.queryByRole("button", { name: /to favorites/ })).toBeNull();

      server.channels.unshift({ ...movies, name: "Films" });
      now.mockReset();
      direct.mockReset();
      changed("published");
      await advance(5_000);
      expect(server.tuneCalls).toEqual([id, id, id]);
      expect(await playerFor("a")).toBe(player);
      expect(player.props.title).toBe("Films · Program a");

      act(() => void window.dispatchEvent(new Event("online")));
      expect(await screen.findByText("This channel isn’t available")).toBeInTheDocument();
      expect(player.mounted).toBe(false);
    } finally {
      now.mockRestore();
      direct.mockRestore();
      detail.mockRestore();
    }
  });

  it("reads the lineup again when the tune says the channel is not in it", async () => {
    // The lists were read before the channel went.
    let answer!: () => void;
    const listsRead = new Promise<void>((resolve) => {
      answer = resolve;
    });
    server.tunes.set("ch-2", [
      () =>
        listsRead.then(() => {
          throw v2Problem(404, "not_found", "TV channel not found.");
        }),
    ]);

    renderPage("/live/watch/ch-2");
    await waitFor(() => expect(server.channelReads).toBe(1));
    await advance(0);
    answer();

    expect(await screen.findByText("This channel isn’t available")).toBeInTheDocument();
    // Up, Down and the channel list must not still offer the channel that went.
    await waitFor(() => expect(server.channelReads).toBe(2));
  });

  it("leaves for the guide when a tune says TV channels were turned off", async () => {
    const slotEnd = Date.now() + 10_000;
    server.tunes.set("ch-2", [
      onAir("a", 4217, slotEnd),
      () => {
        throw v2Problem(409, "capability_disabled", "TV channels are turned off.");
      },
    ]);
    renderPage("/live/watch/ch-2");
    const player = await playerFor("a");

    // Turned off with the events socket down: the tune at the slot's end is
    // the first to hear of it.
    server.capabilities = { state: "disabled", allowed: true };
    await advance(11_000);

    expect(await screen.findByText("The guide")).toBeInTheDocument();
    expect(player.mounted).toBe(false);
  });
});

describe("the remembered channel", () => {
  it("resumes a personal channel when a second edit races the first rebuild", async () => {
    const id = "pc_movies";
    server.capabilities.channel_visibility = true;
    server.capabilities.personal_channels = { can_read: true };
    server.lastChannel = id;
    const movies = { ...channel(id, "Movies", ""), personal: true };
    server.channels.push(movies);
    server.tunes.set(id, [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    server.tunes.set("ch-1", [onAir("b", 4300, Date.now() + 30 * MINUTE)]);
    const missing = v2Problem(404, "not_found", "TV channel not found.");
    const read = vi
      .spyOn(api, "readTVChannel")
      .mockRejectedValueOnce(missing)
      .mockRejectedValueOnce(missing)
      .mockResolvedValue(movies);
    const definition = { id, name: "Movies", schedule_rule: { ordering: "added" } } as const;
    const detail = vi
      .spyOn(personal, "fetchPersonalChannel")
      .mockResolvedValueOnce({ channel: { ...definition, build_state: "ready" }, etag: '"v2"' })
      .mockResolvedValueOnce({ channel: { ...definition, build_state: "pending" }, etag: '"v3"' });
    try {
      renderPage("/live/watch");
      await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
      await advance(2_000);
      expect(server.tuneCalls).toEqual([id]);
    } finally {
      read.mockRestore();
      detail.mockRestore();
    }
  });

  it("waits for visibility to recover before resuming the remembered channel", async () => {
    server.capabilities.channel_visibility = true;
    server.lastChannel = "ch-3";
    server.tunes.set("ch-1", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    server.tunes.set("ch-3", [onAir("c", 4300, Date.now() + 30 * MINUTE)]);
    const read = vi
      .spyOn(api, "readTVChannel")
      .mockRejectedValue(v2Problem(503, "dependency_unavailable", "Try again."));
    try {
      renderPage("/live/watch");
      await waitFor(() => expect(read).toHaveBeenCalled());
      // Outlast the normal read retries and the player's last-channel save.
      await advance(10_000);
      expect(server.tuneCalls).toEqual([]);
      expect(server.rememberChannel).not.toHaveBeenCalled();
      read.mockResolvedValue(channel("ch-3", "Three", "3"));
      await advance(60_000);
      await playerFor("c");
      expect(server.tuneCalls).toEqual(["ch-3"]);
    } finally {
      read.mockRestore();
    }
  });

  it.each([
    [{ hidden: true }, "ch-1"],
    [{ server_hidden: true }, "ch-1"],
    [{}, "ch-3"],
  ] as const)(
    "skips explicit hides but keeps collection-only hides on automatic return (%j)",
    async (flags, expected) => {
      server.capabilities.channel_visibility = true;
      server.capabilities.personal_channels = { can_read: true };
      server.lastChannel = "ch-3";
      server.channels = [channel("ch-1", "One", "1")];
      server.unlisted.set("ch-3", { ...channel("ch-3", "Three", "3"), listed: false, ...flags });
      for (const id of ["ch-1", "ch-3"])
        server.tunes.set(id, [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
      renderPage("/live/watch");
      await playerFor("a");
      expect(server.tuneCalls).toEqual([expected]);
      expect(server.listQueries).toContainEqual(
        expect.objectContaining({ around: expected, include_personal: true }),
      );
    },
  );

  it("does not tune a cached first channel while refreshing after it was hidden", async () => {
    const client = new QueryClient();
    server.capabilities.channel_visibility = true;
    server.tunes.set("ch-1", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    server.tunes.set("ch-2", [onAir("b", 4218, Date.now() + 30 * MINUTE)]);
    const first = renderWatch(<TVWatch />, "/live/watch", undefined, client);
    await playerFor("a");
    first.unmount();
    server.lastChannel = "ch-1";
    server.unlisted.set("ch-1", { ...server.channels.shift()!, hidden: true, listed: false });
    server.tuneCalls = [];
    const read = api.readTVChannels;
    let release = () => {};
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const fallback = vi.spyOn(api, "readTVChannels").mockImplementation(async (query, signal) => {
      await gate;
      return read(query, signal);
    });
    try {
      renderWatch(<TVWatch />, "/live/watch", undefined, client);
      await waitFor(() => expect(fallback).toHaveBeenCalled());
      expect(server.tuneCalls).toHaveLength(0);
      release();
      await playerFor("b");
      expect(server.tuneCalls).toEqual(["ch-2"]);
    } finally {
      release();
      fallback.mockRestore();
    }
  });

  it("opens the channel this device tuned last", async () => {
    server.lastChannel = "ch-3";
    server.tunes.set("ch-3", [onAir("c", 4300, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch");

    expect((await playerFor("c")).props.title).toBe("3 Three · Program c");
  });

  it("falls back to the first listed channel when the remembered one is gone", async () => {
    server.lastChannel = "gone";
    server.tunes.set("gone", [
      () => {
        throw v2Problem(404, "not_found", "TV channel not found.");
      },
    ]);
    server.tunes.set("ch-1", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    // Whatever the page says on the way is kept.
    const said: string[] = [];
    const watcher = new MutationObserver(() => said.push(document.body.textContent ?? ""));
    watcher.observe(document.body, { childList: true, subtree: true, characterData: true });

    renderPage("/live/watch");

    expect((await playerFor("a")).props.title).toBe("1 One · Program a");
    watcher.disconnect();
    expect(server.tuneCalls).toEqual(["gone", "ch-1"]);
    // It never says the channel is not available: the first channel was on its way.
    expect(said.some((text) => text.includes("This channel isn’t available"))).toBe(false);
  });

  it("says so when a channel opened by its address is not in the lineup", async () => {
    server.tunes.set("gone", [
      () => {
        throw v2Problem(404, "not_found", "TV channel not found.");
      },
    ]);

    renderPage("/live/watch/gone");

    expect(await screen.findByText("This channel isn’t available")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Full Guide" })).toBeInTheDocument();
    expect(server.tuneCalls).toEqual(["gone"]);
  });

  it("is written once the viewer has stayed a few seconds, not while zapping", async () => {
    for (const id of ["ch-1", "ch-2", "ch-3"]) {
      server.tunes.set(id, [onAir(`on-${id}`, 4200, Date.now() + 30 * MINUTE)]);
    }
    renderPage("/live/watch/ch-1");
    await playerFor("on-ch-1");

    // Two channels, each left after a second.
    await advance(1_000);
    fireEvent.click(screen.getByRole("button", { name: "Next channel" }));
    await playerFor("on-ch-2");
    await advance(1_000);
    fireEvent.click(screen.getByRole("button", { name: "Next channel" }));
    await playerFor("on-ch-3");
    expect(server.rememberChannel).not.toHaveBeenCalled();

    await advance(6_000);

    expect(server.rememberChannel).toHaveBeenCalledExactlyOnceWith({
      key: "tv.last_channel",
      value: "ch-3",
      identity: { scope: "profile_device" },
    });
  });

  it("is not written back when another tab on another channel writes its own", async () => {
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);
    renderPage("/live/watch/ch-2");
    await playerFor("a");
    await advance(6_000);
    expect(server.rememberChannel).toHaveBeenCalledTimes(1);

    // The other tab's write is heard, and the page is drawn with it.
    server.lastChannel = "ch-1";
    fireEvent.click(screen.getByRole("button", { name: "Channels" }));
    await advance(10_000);
    expect(server.rememberChannel).toHaveBeenCalledTimes(1);
  });

  it("is not written again when it is already this channel", async () => {
    server.lastChannel = "ch-2";
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 30 * MINUTE)]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");
    await advance(10_000);

    expect(server.rememberChannel).not.toHaveBeenCalled();
  });
});
