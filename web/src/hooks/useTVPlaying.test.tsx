import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import type { TVOnNowPage, TVOnNowPageQuery } from "@/api/v2/tv";
import { tvKeys, useSetTVFavorite } from "@/hooks/queries/tv";
import { noteServerClockOffset, serverClockOffsetMs } from "@/lib/tv/serverClock";
import { PLAYING_REFRESH_FLOOR_MS, useTVPlaying } from "./useTVPlaying";

const api = vi.hoisted(() => ({
  queries: [] as unknown[],
  /** How long each program runs. */
  clipMs: 10_000,
  /** How many programs after the one on air the answer lists. */
  listed: 5,
  /** The program on air is one the profile may not play. */
  withheld: false,
  /** The channel is one the profile unlisted. */
  unlisted: false,
  /** What the next reads reject with, when set. */
  error: null as unknown,
  /** How long a read takes to answer. */
  latencyMs: 0,
  tuneCalls: 0,
  setFavorite: vi.fn(),
}));
vi.mock("@/api/v2/tv", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/tv")>()),
  readTVOnNowPage: async (query: TVOnNowPageQuery): Promise<TVOnNowPage> => {
    api.queries.push(query);
    if (api.latencyMs > 0) await new Promise((resolve) => setTimeout(resolve, api.latencyMs));
    if (api.error) throw api.error;
    // The schedule is clips end to end from the epoch: the one on air is the
    // one this instant falls in, as on a real channel.
    const now = Date.now();
    const index = Math.floor(now / api.clipMs);
    const clip = (n: number) => ({
      program: {
        id: `clip-${n}`,
        channel_id: "ch-1",
        title: `Clip ${n}`,
        start_at: new Date(n * api.clipMs).toISOString(),
        end_at: new Date((n + 1) * api.clipMs).toISOString(),
        categories: [],
        is_live: false,
        is_new: false,
      },
    });
    const upcoming = Array.from({ length: api.listed }, (_, i) => clip(index + 1 + i));
    return {
      items: [
        {
          channel: {
            id: "ch-1",
            name: "One",
            mode: "scheduled",
            tags: [],
            favorite: false,
            listed: !api.unlisted,
          },
          ...(api.withheld ? { reason: "no_program" as const } : { now: clip(index) }),
          ...(upcoming.length > 0 ? { next: upcoming[0], upcoming } : {}),
        },
      ],
      page: { has_more: false },
      lineup_revision: "rev",
      server_time: new Date(now).toISOString(),
      timezone: "UTC",
      utc_offsets: [{ from: new Date(now).toISOString(), utc_offset_seconds: 0 }],
    };
  },
  setTVFavorite: api.setFavorite,
  readTVChannels: async () => ({ items: [], lineup_revision: "rev" }),
  readTVCollections: async () => ({ items: [], lineup_revision: "rev" }),
  tuneTVChannel: async () => {
    api.tuneCalls += 1;
    throw new Error("a tune is the player's to send");
  },
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));

let queryClient: QueryClient;
const wrapper = ({ children }: { children: ReactNode }) => (
  <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
);
const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));
const setVisibility = (state: "hidden" | "visible") => {
  Object.defineProperty(document, "visibilityState", { configurable: true, value: state });
  act(() => void document.dispatchEvent(new Event("visibilitychange")));
};
const reads = () => api.queries.length;
/** The clip the schedule has on air at this instant. */
const onAir = () => `Clip ${Math.floor(Date.now() / api.clipMs)}`;

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  // On a clip's start, so the arithmetic below reads easily.
  vi.setSystemTime(Date.parse("2026-01-02T18:00:00.000Z"));
  queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  api.queries = [];
  api.clipMs = 10_000;
  api.listed = 5;
  api.withheld = false;
  api.unlisted = false;
  api.error = null;
  api.latencyMs = 0;
  api.tuneCalls = 0;
  noteServerClockOffset(0);
});
afterEach(() => {
  Reflect.deleteProperty(document, "visibilityState");
  vi.useRealTimers();
});

const playing = () => renderHook(() => useTVPlaying("ch-1", { enabled: true }), { wrapper });

describe("useTVPlaying", () => {
  it("asks the channel's own read for five programs ahead, and neither the lineup nor a tune", async () => {
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));

    expect(api.queries).toHaveLength(1);
    expect(api.queries[0]).toMatchObject({ channel_id: "ch-1", upcoming: 5, limit: 1 });
    expect(api.queries[0]).not.toHaveProperty("collection_id");
    expect(view.result.current.now?.program.title).toBe(onAir());
    expect(view.result.current.upcoming).toHaveLength(5);
    expect(api.tuneCalls).toBe(0);
  });

  it("walks ten-second clips by the clock: each one is on air in its turn with no request", async () => {
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));
    const first = Math.floor(Date.now() / api.clipMs);

    for (let step = 1; step <= 3; step++) {
      await advance(10_000);
      expect(view.result.current.now?.program.title).toBe(`Clip ${first + step}`);
      expect(view.result.current.upcoming[0]?.program.title).toBe(`Clip ${first + step + 1}`);
      // What follows is what the schedule has next, every time.
      expect(view.result.current.now?.program.title).toBe(onAir());
    }
    expect(reads()).toBe(1);
  });

  it("reads a channel of ten-second clips again as its list is about to run out: about every forty seconds", async () => {
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));

    // The fifth listed clip starts at 50 s: nothing is read before it does.
    await advance(49_000);
    expect(reads()).toBe(1);
    await advance(2_500);
    expect(reads()).toBe(2);
    // From then on the last listed clip starts 41 s after each read.
    await advance(5 * 60_000);
    expect(reads()).toBeGreaterThanOrEqual(8);
    expect(reads()).toBeLessThanOrEqual(10);
    // And the program named was the one on air all along.
    expect(view.result.current.now?.program.title).toBe(onAir());
    expect(view.result.current.upcoming.length).toBeGreaterThan(0);
  });

  it("never reads more often than the floor, however fast the list runs out", async () => {
    // Two-second clips, and one listed after the one on air (the rest withheld).
    api.clipMs = 2_000;
    api.listed = 1;
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));

    await advance(60_000);
    const perMinute = reads() - 1;
    expect(perMinute).toBeLessThanOrEqual(60_000 / PLAYING_REFRESH_FLOOR_MS);
    expect(perMinute).toBeGreaterThanOrEqual(10);
  });

  it("says nothing once its list has run out and no read has answered", async () => {
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));
    api.error = new Error("offline");

    // The clip on air and the five after it have all ended.
    await advance(61_000);
    expect(view.result.current.now).toBeUndefined();
    expect(view.result.current.upcoming).toEqual([]);

    // The reads come back: the program on air is named again.
    api.error = null;
    await advance(PLAYING_REFRESH_FLOOR_MS + 1_500);
    await waitFor(() => expect(view.result.current.now?.program.title).toBe(onAir()));
  });

  it("reads a channel of long programs every five minutes, and at no other time", async () => {
    api.clipMs = 2 * 60 * 60_000;
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));

    await advance(4 * 60_000);
    expect(reads()).toBe(1);
    await advance(60_000 + 500);
    expect(reads()).toBe(2);
  });

  it("shares one read between everything on the page that asks about the channel", async () => {
    const first = playing();
    const second = playing();
    await waitFor(() => expect(first.result.current.known).toBe(true));
    await waitFor(() => expect(second.result.current.known).toBe(true));
    expect(reads()).toBe(1);

    await advance(52_000);
    expect(reads()).toBe(2);
  });

  it("reads nothing in a hidden tab, and once when it is back", async () => {
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));

    setVisibility("hidden");
    await advance(10 * 60_000);
    expect(reads()).toBe(1);

    setVisibility("visible");
    await advance(500);
    expect(reads()).toBe(2);
    expect(view.result.current.now?.program.title).toBe(onAir());
  });

  it("answers for a channel the profile unlisted, by the same read", async () => {
    api.unlisted = true;
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));

    expect(view.result.current.channel?.listed).toBe(false);
    expect(view.result.current.now?.program.title).toBe(onAir());
    expect(api.tuneCalls).toBe(0);
  });

  it("names what follows while the program on air is one the profile may not play", async () => {
    api.withheld = true;
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));
    const first = Math.floor(Date.now() / api.clipMs);

    expect(view.result.current.now).toBeUndefined();
    expect(view.result.current.reason).toBe("no_program");
    expect(view.result.current.upcoming[0]?.program.title).toBe(`Clip ${first + 1}`);
    // When it starts, it is what is on.
    await advance(10_000);
    expect(view.result.current.now?.program.title).toBe(`Clip ${first + 1}`);
    expect(view.result.current.reason).toBeUndefined();
  });

  it("reads again soon when nothing the profile may play is listed, not at the idle refresh", async () => {
    // Every one of the ten slots the server looked at is withheld: on a
    // channel of ten-second clips that is under two minutes of schedule.
    api.withheld = true;
    api.listed = 0;
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));
    expect(view.result.current.now).toBeUndefined();
    expect(view.result.current.upcoming).toEqual([]);

    await advance(20_000);
    expect(reads()).toBe(1);
    await advance(12_000);
    expect(reads()).toBe(2);

    // What it may play is listed again: the next read names it.
    api.withheld = false;
    api.listed = 5;
    await advance(31_000);
    expect(view.result.current.now?.program.title).toBe(onAir());
  });

  it("asks a read that keeps failing less and less often, one request at a time", async () => {
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));
    api.error = new Error("offline");
    // The list runs out: the read is made, and fails.
    await advance(52_000);
    const first = reads();
    expect(first).toBe(2);

    // Again after 5 s, then 10 s, then 20 s: three more requests in 36 s, not three every 8 s.
    await advance(36_000);
    expect(reads()).toBe(first + 3);
    // And no more than one a minute from there.
    const later = reads();
    await advance(3 * 60_000);
    expect(reads() - later).toBeLessThanOrEqual(4);
  });

  it("backs off also when no read has ever answered", async () => {
    // With nothing held, each new asking shows as pending for a moment, not as failed.
    api.error = new Error("offline");
    api.latencyMs = 300;
    playing();
    await advance(1_000);
    expect(reads()).toBe(1);

    // 5 s, 10 s, 20 s, 40 s, then a minute apart: not one every five seconds.
    await advance(3 * 60_000);
    expect(reads()).toBeLessThanOrEqual(8);
    expect(reads()).toBeGreaterThanOrEqual(5);
  });

  it("does not ask again for a channel that is gone, nor when TV channels are off", async () => {
    api.error = v2Problem(404, "not_found", "TV channel not found.");
    const gone = playing();
    await waitFor(() => expect(reads()).toBe(1));
    await advance(10 * 60_000);
    expect(reads()).toBe(1);
    expect(gone.result.current.known).toBe(false);
    gone.unmount();

    // "TV channels are off" is news for the capability, as from any TV read.
    queryClient.setQueryData(tvKeys.capabilities("profile-1"), { state: "available" });
    queryClient.removeQueries({ queryKey: tvKeys.onNows("profile-1") });
    api.queries = [];
    api.error = v2Problem(409, "capability_disabled", "TV channels are off.");
    playing();
    await waitFor(() => expect(reads()).toBe(1));
    await waitFor(() =>
      expect(queryClient.getQueryState(tvKeys.capabilities("profile-1"))?.isInvalidated).toBe(true),
    );
    await advance(10 * 60_000);
    expect(reads()).toBe(1);
  });

  it("forgets what a channel plays when it leaves the lineup, though that answer is still held", async () => {
    const view = playing();
    await waitFor(() => expect(view.result.current.known).toBe(true));

    // The channel leaves the profile's lineup: the next read answers not found.
    api.error = v2Problem(404, "not_found", "TV channel not found.");
    await advance(52_000);

    expect(view.result.current.known).toBe(false);
    expect(view.result.current.now).toBeUndefined();
    // And it is not asked again.
    const asked = reads();
    await advance(10 * 60_000);
    expect(reads()).toBe(asked);
  });

  it("measures the server's clock as the answer arrives, not as it was asked for", async () => {
    // The request takes three seconds; the server answers for the instant it is read.
    api.latencyMs = 3_000;
    const view = playing();
    await advance(3_500);
    await waitFor(() => expect(view.result.current.known).toBe(true));

    // The program on air is the schedule's at this instant, not the one three seconds on.
    expect(view.result.current.now?.program.title).toBe(onAir());
    expect(serverClockOffsetMs()).toBeLessThan(500);
    expect(serverClockOffsetMs()).toBeGreaterThan(-500);
  });

  it("asks again at the floor after a read failed for another reason", async () => {
    api.error = new Error("offline");
    const view = playing();
    // The read's own retries, then it rests.
    await advance(4_000);
    const failed = reads();
    expect(failed).toBeGreaterThan(0);
    expect(view.result.current.known).toBe(false);

    api.error = null;
    await advance(PLAYING_REFRESH_FLOOR_MS + 500);
    await waitFor(() => expect(view.result.current.known).toBe(true));
    expect(reads()).toBe(failed + 1);
  });

  it("turns the channel's star at once, and still reads again when its list runs out", async () => {
    // The write has not answered yet: only the star has turned.
    api.setFavorite.mockReturnValue(new Promise<void>(() => {}));
    const view = renderHook(
      () => ({ playing: useTVPlaying("ch-1", { enabled: true }), favorite: useSetTVFavorite() }),
      { wrapper },
    );
    await waitFor(() => expect(view.result.current.playing.known).toBe(true));

    await advance(20_000);
    act(() => view.result.current.favorite.mutate({ channelId: "ch-1", favorite: true }));
    await advance(100);
    expect(view.result.current.playing.channel?.favorite).toBe(true);

    // The fifth listed clip starts 50 s after the read: the next read is then,
    // not put off by the star.
    await advance(28_000);
    expect(reads()).toBe(1);
    await advance(4_000);
    expect(reads()).toBe(2);
  });
});
