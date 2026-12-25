import { screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVGuidePageQuery } from "@/api/v2/tv";
import {
  advance,
  channel,
  iso,
  MINUTE,
  onAir,
  playerFor,
  renderWatch,
  resetWatchHarness,
  server,
} from "./TVWatch.test-support";
import TVWatch from "./TVWatch";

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

const HALF = 30 * MINUTE;
const block = (from: number, to: number, count: number) => ({
  start_at: iso(from),
  end_at: iso(to),
  status: "block",
  block: { start_at: iso(from), end_at: iso(to), program_count: count },
});
/** A row of blocks from the window's start: the channel is inside one now. */
const insideBlocks = (query: TVGuidePageQuery) => {
  const start = Date.parse(query.start);
  return Array.from({ length: 12 }, (_, index) =>
    block(start + index * HALF, start + (index + 1) * HALF, 10 + index),
  );
};
const header = () => within(screen.getByTestId("channel-hud"));

/** Clips of `clipMs` each from `start`, named after the letters the tunes use. */
const clips = (start: number, clipMs: number, names: string[]) =>
  names.map((name, index) => ({
    title: `Program ${name}`,
    startMs: start + (index + 1) * clipMs,
    endMs: start + (index + 2) * clipMs,
  }));

describe("the watch page on a channel of short programs", () => {
  it("names the program that follows, though the guide shows the channel inside a block", async () => {
    server.guideCells.set("ch-2", insideBlocks);
    server.upcoming.set("ch-2", () => [
      { title: "Tin Whistle", startMs: Date.now() + 2 * MINUTE, endMs: Date.now() + 4 * MINUTE },
    ]);
    server.tunes.set("ch-2", [onAir("a", 4217, Date.now() + 2 * MINUTE)]);

    renderPage("/live/watch/ch-2");
    await playerFor("a");

    // Now is the tune's program; next is the channel's own read's, never a block.
    expect(header().getByText("Program a")).toBeInTheDocument();
    expect(await header().findByText("Tin Whistle")).toBeInTheDocument();
    expect(header().getByText("Up next")).toBeInTheDocument();
    expect(header().queryByText(/short programs/)).toBeNull();
    // The guide is not read for it, nor the lineup.
    expect(server.guideQueries).toHaveLength(0);
    expect(server.onNowQueries).toHaveLength(0);
    expect(server.channelQueries).toHaveLength(1);
  });

  it("names what is next on a channel the profile unlisted, with no tune but the player's", async () => {
    server.unlisted.set("ch-hidden", { ...channel("ch-hidden", "Hidden", "9"), listed: false });
    server.upcoming.set("ch-hidden", () => [
      { title: "After Hours", startMs: Date.now() + 2 * MINUTE, endMs: Date.now() + 4 * MINUTE },
    ]);
    server.tunes.set("ch-hidden", [onAir("a", 4217, Date.now() + 2 * MINUTE)]);

    renderPage("/live/watch/ch-hidden");
    await playerFor("a");

    expect(header().getByText("Program a")).toBeInTheDocument();
    expect(await header().findByText("After Hours")).toBeInTheDocument();
    await advance(1_000);
    expect(server.tuneCalls).toEqual(["ch-hidden"]);
  });

  it("steps Up next through the list as twelve-second clips end, with one read", async () => {
    const start = Date.now();
    const clip = 12_000;
    server.tunes.set("ch-2", [
      onAir("a", 4217, start + clip, 0),
      onAir("b", 4218, start + 2 * clip, 0),
      onAir("c", 4219, start + 3 * clip, 0),
      onAir("d", 4220, start + 4 * clip, 0),
    ]);
    // What the channel's read listed while clip a played: the five after it.
    const listed = clips(start, clip, ["b", "c", "d", "e", "f"]);
    server.upcoming.set("ch-2", () => listed);

    renderPage("/live/watch/ch-2");
    await playerFor("a");
    expect(await header().findByText("Up next")).toBeInTheDocument();
    expect(header().getByText("Program b")).toBeInTheDocument();

    // Clip b is on air: what follows it is c, not b itself.
    await advance(clip + 2_000);
    await playerFor("b");
    expect(header().getAllByText("Program b")).toHaveLength(1);
    expect(header().getByText("Program c")).toBeInTheDocument();

    await advance(clip);
    await playerFor("c");
    expect(header().getAllByText("Program c")).toHaveLength(1);
    expect(header().getByText("Program d")).toBeInTheDocument();
    expect(header().queryByText("Program b")).toBeNull();
    // Three clips, one read of the channel, and no read of the lineup or the guide.
    expect(server.channelQueries).toHaveLength(1);
    expect(server.onNowQueries).toHaveLength(0);
    expect(server.guideQueries).toHaveLength(0);
  });

  it("names the program after the one the header shows while the player is a moment behind the schedule", async () => {
    const start = Date.now();
    const clip = 12_000;
    server.tunes.set("ch-2", [
      onAir("a", 4217, start + clip, 0),
      onAir("b", 4218, start + 2 * clip, 0),
    ]);
    server.channelNow.set("ch-2", { id: "a", title: "Program a", year: 2001 });
    server.upcoming.set("ch-2", () => clips(start, clip, ["b", "c", "d", "e", "f"]));

    renderPage("/live/watch/ch-2");
    await playerFor("a");
    expect(await header().findByText("Program a (2001)")).toBeInTheDocument();
    expect(header().getByText("Program b")).toBeInTheDocument();
    const said = screen.getByRole("status").textContent;

    // Clip a has just ended by the schedule; the player has not moved on yet
    // (it tunes a moment after the slot's end, and then loads the file).
    await advance(clip + 200);

    expect(header().getByText("Program a (2001)")).toBeInTheDocument();
    // What follows clip a is clip b, though b has started by the clock.
    expect(header().getByText("Program b")).toBeInTheDocument();
    expect(header().queryByText("Program c")).toBeNull();
    // The title keeps its year, so nothing is announced a second time.
    expect(screen.getByRole("status").textContent).toBe(said);
  });

  it("names nothing when the list has run out before the next read, rather than a wrong title", async () => {
    const start = Date.now();
    const clip = 12_000;
    server.tunes.set("ch-2", [
      onAir("a", 4217, start + clip, 0),
      onAir("b", 4218, start + 2 * clip, 0),
      onAir("c", 4219, start + 3 * clip, 0),
    ]);
    // The read listed one program after clip a, and what it would list now.
    server.upcoming.set("ch-2", () =>
      Date.now() < start + clip ? clips(start, clip, ["b"]) : clips(start, clip, ["b", "c", "d"]),
    );
    // Reads after the first do not come back.
    let hang = false;
    const answer = server.upcoming.get("ch-2")!;
    server.upcoming.set("ch-2", () => {
      if (hang) throw new Error("offline");
      return answer();
    });

    renderPage("/live/watch/ch-2");
    await playerFor("a");
    expect(await header().findByText("Program b")).toBeInTheDocument();
    hang = true;

    await advance(clip + 2_000);
    await playerFor("b");
    // Clip b plays; the list knew nothing after it.
    expect(header().getAllByText("Program b")).toHaveLength(1);
    expect(header().queryByText("Up next")).toBeNull();
  });

  it("reads a channel of twelve-second clips about every fifty seconds, not at each clip's end", async () => {
    const start = Date.now();
    const clip = 12_000;
    server.tunes.set("ch-2", [onAir("a", 4217, start + 10 * MINUTE, 0)]);
    // The schedule: clips end to end; each read lists the five after the one on air.
    server.upcoming.set("ch-2", () => {
      const index = Math.floor((Date.now() - start) / clip);
      return Array.from({ length: 5 }, (_, i) => ({
        title: `Clip ${index + 1 + i}`,
        startMs: start + (index + 1 + i) * clip,
        endMs: start + (index + 2 + i) * clip,
      }));
    });

    renderPage("/live/watch/ch-2");
    await playerFor("a");
    await vi.waitFor(() => expect(server.channelQueries).toHaveLength(1));

    // The fifth listed clip starts a minute in: nothing is read before then.
    await advance(55_000);
    expect(server.channelQueries).toHaveLength(1);
    await advance(4 * MINUTE);
    // Five minutes: 25 clips, and a handful of reads.
    expect(server.channelQueries.length).toBeGreaterThanOrEqual(5);
    expect(server.channelQueries.length).toBeLessThanOrEqual(8);
    expect(server.tuneCalls).toEqual(["ch-2"]);
  });
});
