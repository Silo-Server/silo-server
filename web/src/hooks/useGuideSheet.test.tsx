import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVGuidePage, TVGuidePageQuery } from "@/api/v2/tv";
import { applyTVFrame, GUIDE_BLOCKS_KEPT, tvKeys } from "@/hooks/queries/tv";
import { GUIDE_HELD_SETTLE_MS, useGuideSheet } from "./useGuideSheet";
import { indexSheet } from "@/lib/tv/guideSheet";
import type { GuideBlock } from "@/lib/tv/guideBlocks";
import { v2Problem } from "@/api/v2/problems.test-support";
import {
  RealtimeConnectionStateContext,
  type RealtimeConnectionState,
} from "@/components/realtimeEventsContext";

/** A server's guide over a lineup of `total` channels, opened at an offset or a cursor. */
const api = vi.hoisted(() => ({
  /** Every guide read, with the lineup it is answered for. */
  queries: [] as (TVGuidePageQuery & {
    offset?: number;
    signal?: AbortSignal;
    revision?: string;
  })[],
  total: 16_000,
  pageLimit: Infinity,
  searchPartial: false,
  /** The order of a search's matches, as each read finds it. */
  searchRevision: () => undefined as string | undefined,
  /** The channels of the one collection. */
  collection: 120,
  revision: "rev",
  /** The lineup a read is answered for, when it is not `revision`: chosen as the read is made. */
  revisionFor: null as null | ((query: TVGuidePageQuery & { offset?: number }) => string | null),
  /**
   * Channels added at the top of the lineup in "rev-2": every channel after
   * them moves down. Negative: that many taken from the top, the rest move up.
   */
  added: 0,
  /** Channels taken from the end of the lineup in "rev-2". */
  cut: 0,
  /** Held back until a test lets it through: the reads that find a channel. */
  channelsGate: null as Promise<void> | null,
  /** How many reads found a channel. */
  channelReads: 0,
  /** The reads that found a channel, as asked. */
  channelQueries: [] as Record<string, unknown>[],
  gate: null as Promise<void> | null,
  /** A wait for some reads alone, by the read and the lineup it is answered for. */
  holdFor: null as
    | null
    | ((query: TVGuidePageQuery & { offset?: number }, revision: string) => Promise<void> | null),
  errorFor: null as null | ((query: TVGuidePageQuery & { offset?: number }) => unknown),
}));
vi.mock("@/api/v2/tv", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/tv")>()),
  readTVGuidePage: async (
    query: TVGuidePageQuery & { offset?: number },
    signal?: AbortSignal,
  ): Promise<TVGuidePage> => {
    const revision = api.revisionFor?.(query) ?? api.revision;
    api.queries.push({ ...query, signal, revision });
    const searchRevision = api.searchRevision();
    await api.gate;
    await api.holdFor?.(query, revision);
    signal?.throwIfAborted();
    const failure = api.errorFor?.(query);
    if (failure) throw failure;
    const added = revision === "rev-2" ? api.added : 0;
    const cut = revision === "rev-2" ? api.cut : 0;
    const total = (query.collection_id ? api.collection : api.total) + added - cut;
    const offset = query.cursor ? Number(query.cursor) : (query.offset ?? 0);
    const end = Math.min(total, offset + Math.min(api.pageLimit, query.limit));
    const items = [];
    for (let at = offset; at < end; at++) {
      const id = query.collection_id ? `col-${at}` : at < added ? `new-${at}` : `ch-${at - added}`;
      items.push({
        channel: {
          id,
          name: `Channel ${at}`,
          mode: "live" as const,
          tags: [],
          favorite: false,
          listed: true,
        },
        cells: [
          {
            start_at: query.start,
            end_at: query.end,
            status: "unavailable" as const,
            reason: "no_program" as const,
          },
        ],
      });
    }
    return {
      start: query.start,
      end: query.end,
      server_time: new Date().toISOString(),
      timezone: "UTC",
      utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
      lineup_revision: revision,
      search_partial: api.searchPartial,
      search_revision: searchRevision,
      items,
      page: end < total ? { has_more: true, next_cursor: String(end) } : { has_more: false },
      position: { offset, total },
    };
  },
  // Where a channel is: a page of one opened around it; a channel gone is not found.
  readTVChannels: async (query: { around?: string; limit?: number }) => {
    api.channelReads += 1;
    api.channelQueries.push({ ...query });
    await api.channelsGate;
    const added = api.revision === "rev-2" ? api.added : 0;
    const cut = api.revision === "rev-2" ? api.cut : 0;
    const at = Number((query.around ?? "ch-0").slice("ch-".length)) + added;
    const total = api.total + added - cut;
    if (at < 0 || at >= total) throw v2Problem(404, "not_found", "No such channel.");
    return {
      items: [
        { id: query.around, name: "", mode: "live", tags: [], favorite: false, listed: true },
      ],
      lineup_revision: api.revision,
      page: { has_more: false },
      position: { offset: at, total },
    };
  },
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));

const HOUR = 60 * 60 * 1000;
const NOW = Date.parse("2026-01-02T18:10:00.000Z");
const iso = (ms: number) => new Date(ms).toISOString();

let queryClient: QueryClient;
/** The events socket's state, as the page's provider gives it. */
let connection: RealtimeConnectionState = "live";
const wrapper = ({ children }: { children: ReactNode }) => (
  <RealtimeConnectionStateContext.Provider value={connection}>
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  </RealtimeConnectionStateContext.Provider>
);
/** Where each read opened: the block's first row. */
const offsets = () =>
  api.queries.filter((query) => !query.cursor).map((query) => query.offset ?? 0);
const starts = () => [...new Set(api.queries.map((query) => query.start))];
/** Lets the view settle and the page go idle, so what is read ahead is read. */
const idle = () => act(() => vi.advanceTimersByTimeAsync(2_000));

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.setSystemTime(NOW);
  // As the app's: nothing is read again on focus by itself.
  queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
  });
  connection = "live";
  api.queries = [];
  api.total = 16_000;
  api.pageLimit = Infinity;
  api.searchPartial = false;
  api.searchRevision = () => undefined;
  api.collection = 120;
  api.revision = "rev";
  api.revisionFor = null;
  api.added = 0;
  api.cut = 0;
  api.channelsGate = null;
  api.channelQueries = [];
  api.channelReads = 0;
  api.gate = null;
  api.holdFor = null;
  api.errorFor = null;
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  Reflect.deleteProperty(document, "visibilityState");
});

type Filter = Parameters<typeof useGuideSheet>[0];
/** A guide opened at 6:10 PM whose lanes show two hours. */
async function open(filter: Filter = {}) {
  const view = renderHook(({ filter: shown }) => useGuideSheet(shown, NOW, 2 * HOUR, null), {
    wrapper,
    initialProps: { filter },
  });
  await waitFor(() => expect(view.result.current.sheet).toBeDefined());
  return view;
}

describe("useGuideSheet", () => {
  it("reads nothing until it knows how much time the screen shows", async () => {
    const view = renderHook(({ span }) => useGuideSheet({}, NOW, span, null), {
      wrapper,
      initialProps: { span: null as number | null },
    });
    await idle();
    expect(api.queries).toHaveLength(0);
    expect(view.result.current.isPending).toBe(true);

    view.rerender({ span: 2 * HOUR });
    await waitFor(() => expect(view.result.current.sheet).toBeDefined());
  });

  it("opens a lineup of 16,000 channels with one request, laid out from its length", async () => {
    const view = await open();

    // The rows on screen: one block of one stretch. Nothing walks the lineup.
    expect(api.queries).toHaveLength(1);
    expect(api.queries[0]).toMatchObject({ limit: 50, start: "2026-01-02T17:00:00.000Z" });
    const sheet = view.result.current.sheet!;
    expect(sheet.total).toBe(16_000);
    expect(indexSheet(sheet).rows).toHaveLength(50);
    expect(indexSheet(sheet).rowAt(49)?.channel.id).toBe("ch-49");
    expect(indexSheet(sheet).rowAt(50)).toBeUndefined();
  });

  it("reads ahead once idle: the block below and the stretch after, and nothing more", async () => {
    await open();
    await idle();

    expect(offsets().sort((a, b) => a - b)).toEqual([0, 0, 50, 100]);
    expect(starts()).toEqual(["2026-01-02T17:00:00.000Z", "2026-01-02T23:00:00.000Z"]);
    // Left open, it reads nothing more.
    const reads = api.queries.length;
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(api.queries).toHaveLength(reads);
  });

  it("reads nothing ahead while the tab is hidden, and reads ahead once it is back", async () => {
    Object.defineProperty(document, "visibilityState", { configurable: true, value: "hidden" });
    try {
      await open();
      await idle();
      expect(api.queries).toHaveLength(1);
    } finally {
      Reflect.deleteProperty(document, "visibilityState");
    }
    act(() => void document.dispatchEvent(new Event("visibilitychange")));
    await idle();
    expect(api.queries.length).toBeGreaterThan(1);
  });

  it("stops what it reads ahead when the guide goes away", async () => {
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    api.holdFor = (query) => ((query.offset ?? 0) > 0 ? held : null);
    const view = await open();
    await idle();
    const ahead = api.queries.filter((query) => (query.offset ?? 0) > 0);
    expect(ahead.length).toBeGreaterThan(0);

    view.unmount();
    release();
    await act(async () => {});
    expect(ahead.every((query) => query.signal?.aborted)).toBe(true);
  });

  it("stops what a search reads ahead when the search is put away", async () => {
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    api.holdFor = (query) => ((query.offset ?? 0) > 0 ? held : null);
    const view = renderHook(
      ({ enabled }) => useGuideSheet({ q: "one" }, NOW, 2 * HOUR, null, { enabled }),
      { wrapper, initialProps: { enabled: true } },
    );
    await waitFor(() => expect(view.result.current.sheet).toBeDefined());
    await idle();
    const ahead = api.queries.filter((query) => (query.offset ?? 0) > 0);
    expect(ahead.length).toBeGreaterThan(0);

    // The page keeps the search's hook, put away.
    view.rerender({ enabled: false });
    release();
    await act(async () => {});
    expect(ahead.every((query) => query.signal?.aborted)).toBe(true);
  });

  it("reads nothing ahead for a list with no channel", async () => {
    api.collection = 0;
    await open({ collectionId: "small" });
    await idle();
    expect(api.queries).toHaveLength(1);
  });

  it("goes to row 8,000 with one read opened at its block, and reads none between", async () => {
    const view = await open();
    await idle();
    act(() => view.result.current.seeRows(1, 11));
    api.queries = [];

    act(() => view.result.current.seeRows(8_000, 8_010));
    await waitFor(() => expect(indexSheet(view.result.current.sheet!).rowAt(8_000)).toBeDefined());

    expect(offsets()).toEqual([8_000]);
    expect(indexSheet(view.result.current.sheet!).rowAt(0)).toBeUndefined();
    expect(indexSheet(view.result.current.sheet!).rowAt(8_000)?.channel.id).toBe("ch-8000");
  });

  it.each([33, 150])(
    "reads where a held key stops, not at every step on the way (a step every %i ms)",
    async (stepMs) => {
      const view = await open();
      await idle();
      api.queries = [];

      // Right arrow held: the view moves half an hour a step, ninety steps.
      for (let step = 1; step <= 90; step++) {
        const fromMs = NOW + step * 30 * 60 * 1000;
        act(() => view.result.current.see({ fromMs, toMs: fromMs + 2 * HOUR }));
        await act(() => vi.advanceTimersByTimeAsync(stepMs));
      }
      await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));

      // Forty-five hours on: the two stretches the screen stopped across, and
      // none of the seven passed on the way.
      expect(starts()).toEqual(["2026-01-04T11:00:00.000Z", "2026-01-04T17:00:00.000Z"]);
    },
  );

  it("does not read a block that left the screen before its turn, and stops one that is being read", async () => {
    const view = await open();
    await idle();
    let release!: () => void;
    api.gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    api.queries = [];

    // Ten places down the lineup, each left before its read is in.
    for (let place = 1; place <= 10; place++) {
      act(() => view.result.current.seeRows(place * 1_000, place * 1_000 + 10));
      await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));
    }
    const sent = api.queries.length;
    api.gate = null;
    release();
    await waitFor(() => expect(indexSheet(view.result.current.sheet!).rowAt(10_000)).toBeDefined());

    // At most a read at a time per place passed, never a walk; every read for
    // a place left behind was stopped.
    expect(sent).toBeLessThanOrEqual(10);
    const left = api.queries.filter((query) => query.offset !== 10_000);
    expect(left.every((query) => query.signal?.aborted)).toBe(true);
  });

  it(`holds the rows of at most ${GUIDE_BLOCKS_KEPT} blocks at any moment, however far it is scrolled`, async () => {
    // The bound is on blocks holding rows; a block asked for and not read yet holds none.
    const holding = () =>
      queryClient
        .getQueryCache()
        .findAll({ queryKey: tvKeys.guideBlocks("profile-1") })
        .filter((query) => query.state.data !== undefined).length;
    let most = 0;
    const stop = queryClient.getQueryCache().subscribe(() => {
      most = Math.max(most, holding());
    });
    const view = await open();
    for (let place = 1; place <= GUIDE_BLOCKS_KEPT + 20; place++) {
      act(() => view.result.current.seeRows(place * 100, place * 100 + 10));
      await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));
      await waitFor(() =>
        expect(indexSheet(view.result.current.sheet!).rowAt(place * 100)).toBeDefined(),
      );
      // Reads ahead too, so blocks no view observes come in as well.
      await idle();
    }
    stop();
    expect(holding()).toBeGreaterThan(GUIDE_BLOCKS_KEPT / 2);
    expect(most).toBeLessThanOrEqual(GUIDE_BLOCKS_KEPT);
  });

  it("reads again only what is on screen when the schedule changes, the rest when next shown", async () => {
    const view = await open();
    act(() => view.result.current.seeRows(8_000, 8_010));
    await waitFor(() => expect(indexSheet(view.result.current.sheet!).rowAt(8_000)).toBeDefined());
    act(() => view.result.current.seeRows(0, 10));
    await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));
    api.queries = [];

    applyTVFrame(queryClient, "profile-1", "snapshot", { data: { lineup_revision: "rev" } });
    applyTVFrame(queryClient, "profile-1", "event", {
      event: "tv.guide_changed",
      data: { lineup_revision: "rev" },
    });
    await waitFor(() => expect(offsets()).toEqual([0]));
    // What is shown meanwhile stays shown.
    expect(indexSheet(view.result.current.sheet!).rowAt(0)).toBeDefined();

    act(() => view.result.current.seeRows(8_000, 8_010));
    await waitFor(() => expect(offsets()).toEqual([0, 8_000]));
  });

  it("never draws blocks of two lineups together", async () => {
    const mixed: string[][] = [];
    const view = renderHook(
      () => {
        const state = useGuideSheet({}, NOW, 2 * HOUR, null);
        const revisions = [...new Set(state.sheet?.blocks.map((block) => block.lineupRevision))];
        if (revisions.length > 1) mixed.push(revisions);
        return state;
      },
      { wrapper },
    );
    await waitFor(() => expect(view.result.current.sheet).toBeDefined());

    // A channel is added at the top: the lineup is another from now on. The
    // first block's read again takes its time.
    api.revision = "rev-2";
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    api.holdFor = (query) => ((query.offset ?? 0) === 0 && !query.cursor ? held : null);
    act(() => view.result.current.seeRows(45, 65));
    await waitFor(() => expect(offsets()).toContain(50));
    await act(() => vi.advanceTimersByTimeAsync(100));
    release();
    await waitFor(() => {
      const index = indexSheet(view.result.current.sheet!);
      expect(index.rowAt(50)).toBeDefined();
      expect(index.rowAt(0)).toBeDefined();
      expect(
        view.result.current.sheet!.blocks.every((block) => block.lineupRevision === "rev-2"),
      ).toBe(true);
    });
    expect(mixed).toEqual([]);
  });

  it("opens another list at its start, not at the row the last one was scrolled to", async () => {
    const view = await open();
    act(() => view.result.current.seeRows(8_000, 8_010));
    await waitFor(() => expect(offsets()).toContain(8_000));
    api.queries = [];

    view.rerender({ filter: { collectionId: "small" } });
    await waitFor(() => expect(view.result.current.sheet?.total).toBe(120));

    expect(offsets()[0]).toBe(0);
    expect(offsets()).not.toContain(8_000);
  });

  it("opens a search shown again at its start", async () => {
    const view = renderHook(
      ({ enabled, q }) => useGuideSheet({ q }, NOW, 2 * HOUR, null, { enabled }),
      { wrapper, initialProps: { enabled: true, q: "one" } },
    );
    await waitFor(() => expect(view.result.current.sheet).toBeDefined());
    act(() => view.result.current.seeRows(250, 260));
    await waitFor(() => expect(offsets()).toContain(250));

    view.rerender({ enabled: false, q: "one" });
    api.queries = [];
    view.rerender({ enabled: true, q: "two" });
    await waitFor(() => expect(view.result.current.sheet).toBeDefined());

    expect(offsets()).toEqual([0]);
  });

  it("shows a list it was on before at once, without reading it again", async () => {
    const view = await open();
    view.rerender({ filter: { collectionId: "small" } });
    await waitFor(() => expect(view.result.current.sheet?.total).toBe(120));
    api.queries = [];

    view.rerender({ filter: {} });

    expect(view.result.current.sheet?.total).toBe(16_000);
    expect(indexSheet(view.result.current.sheet!).rowAt(0)?.channel.id).toBe("ch-0");
    await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));
    expect(api.queries.filter((query) => query.start === "2026-01-02T17:00:00.000Z")).toHaveLength(
      0,
    );
  });

  describe("reading again what holds now", () => {
    const setVisibility = (state: "hidden" | "visible") => {
      Object.defineProperty(document, "visibilityState", { configurable: true, value: state });
      document.dispatchEvent(new Event("visibilitychange"));
    };
    afterEach(() => Reflect.deleteProperty(document, "visibilityState"));
    const nowReads = () =>
      api.queries.filter((query) => query.start === "2026-01-02T17:00:00.000Z");

    it("reads the blocks on screen that hold now when the tab comes back a minute on, and no other", async () => {
      await open();
      await idle();
      api.queries = [];
      setVisibility("hidden");
      await act(() => vi.advanceTimersByTimeAsync(2 * 60 * 1000));
      expect(api.queries).toHaveLength(0);

      act(() => setVisibility("visible"));
      await waitFor(() => expect(nowReads()).toHaveLength(1));
      await act(() => vi.advanceTimersByTimeAsync(1_000));
      // The stretch after, read ahead, does not hold now.
      expect(api.queries).toHaveLength(1);
    });

    it("reads them every five minutes while the events socket is down, and never while it is up or the tab is hidden", async () => {
      connection = "disconnected";
      const view = await open();
      await idle();
      api.queries = [];
      await act(() => vi.advanceTimersByTimeAsync(5 * 60 * 1000 + 61_000));
      expect(nowReads()).toHaveLength(1);

      // A socket that keeps trying to connect is still down: the reads go on.
      api.queries = [];
      for (let step = 0; step < 21; step++) {
        connection = step % 2 === 0 ? "connecting" : "disconnected";
        view.rerender({ filter: {} });
        await act(() => vi.advanceTimersByTimeAsync(20_000));
      }
      expect(nowReads().length).toBeGreaterThanOrEqual(1);

      // Hidden: nothing.
      setVisibility("hidden");
      api.queries = [];
      await act(() => vi.advanceTimersByTimeAsync(20 * 60 * 1000));
      expect(api.queries).toHaveLength(0);

      // The socket is back: events say what changed; the clock reads nothing.
      setVisibility("visible");
      connection = "live";
      view.rerender({ filter: {} });
      await act(() => vi.advanceTimersByTimeAsync(1_000));
      api.queries = [];
      await act(() => vi.advanceTimersByTimeAsync(30 * 60 * 1000));
      expect(api.queries).toHaveLength(0);
    });
  });

  it("keeps the rows it knows when the view goes to another time, its lanes loading", async () => {
    const view = await open();
    let release!: () => void;
    api.gate = new Promise<void>((resolve) => {
      release = resolve;
    });

    const fromMs = NOW + 30 * HOUR;
    act(() => view.result.current.see({ fromMs, toMs: fromMs + 2 * HOUR }));
    await waitFor(() => expect(starts()).toContain("2026-01-03T23:00:00.000Z"));

    // The channels are still known; their time is the old stretch's until the new one is in.
    const sheet = view.result.current.sheet!;
    expect(indexSheet(sheet).rowAt(0)?.channel.id).toBe("ch-0");
    expect(sheet.blocks[0]!.endMs).toBeLessThanOrEqual(fromMs);
    api.gate = null;
    release();
    await waitFor(() =>
      expect(view.result.current.sheet!.blocks[0]!.startMs).toBe(
        Date.parse("2026-01-03T23:00:00.000Z"),
      ),
    );
  });

  it("bounds retries when a guide cursor keeps expiring and retries the whole block on request", async () => {
    api.pageLimit = 25;
    api.errorFor = (query) =>
      query.cursor ? v2Problem(400, "invalid_cursor", "List changed.") : null;
    const view = renderHook(() => useGuideSheet({}, NOW, 2 * HOUR, null), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    await waitFor(() => expect(view.result.current.isError).toBe(true));
    expect(view.result.current.sheet).toBeUndefined();
    expect(api.queries.map(({ cursor }) => cursor)).toEqual([
      undefined,
      "25",
      undefined,
      "25",
      undefined,
      "25",
    ]);
    api.errorFor = null;
    await act(() => vi.advanceTimersByTimeAsync(60_000));
    expect(api.queries).toHaveLength(6);
    act(() => view.result.current.retry());
    await waitFor(() => expect(view.result.current.sheet?.blocks[0]?.rows).toHaveLength(50));
  });

  it("waits for a changed search after validation fails", async () => {
    api.errorFor = (query) =>
      query.q === "one two three four five six seven eight nine"
        ? v2Problem(422, "validation", "Too many words.")
        : null;
    const view = renderHook((q) => useGuideSheet({ q }, NOW, 2 * HOUR, null), {
      wrapper,
      initialProps: "one two three four five six seven eight nine",
    });
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    await waitFor(() => expect(view.result.current.isError).toBe(true));
    await act(() => vi.advanceTimersByTimeAsync(5 * 60_000));
    act(() =>
      applyTVFrame(queryClient, "profile-1", "event", {
        event: "tv.guide_changed",
        data: { lineup_revision: api.revision },
      }),
    );
    await idle();
    expect(api.queries).toHaveLength(1);
    view.rerender("one");
    await waitFor(() => expect(view.result.current.sheet?.total).toBe(16_000));
  });

  it("refreshes partial and completed search results in a quiet connected tab", async () => {
    api.total = 0;
    api.searchPartial = true;
    const view = await open({ q: "news" });
    expect(view.result.current.sheet?.total).toBe(0);
    api.searchPartial = false;
    api.total = 1;
    await act(() => vi.advanceTimersByTimeAsync(10_000));
    await waitFor(() => expect(view.result.current.sheet?.total).toBe(1));
    // The matching title ends while the viewer keeps the same search open.
    api.total = 0;
    await act(() => vi.advanceTimersByTimeAsync(65_000));
    await waitFor(() => expect(view.result.current.sheet?.total).toBe(0));
  });

  it("reads the rows on screen again at once when a search's order changes, and shows the old order until they are in", async () => {
    api.searchRevision = () => "s1";
    const view = await open({ q: "news" });
    // Two blocks on screen, the second read half a minute after the first.
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    act(() => view.result.current.seeRows(40, 60));
    await idle();
    const drawn = () => view.result.current.sheet!.blocks.map((block) => block.offset);
    expect(drawn()).toEqual(expect.arrayContaining([0, 50]));

    // The order changes: the first block's own refresh brings the news.
    api.searchRevision = () => "s2";
    let release = () => {};
    api.holdFor = (query) =>
      query.offset === 50 ? new Promise<void>((resolve) => (release = resolve)) : null;
    const before = api.queries.length;
    await act(() => vi.advanceTimersByTimeAsync(29_000));
    expect(offsets().slice(before)).toEqual([0, 50]);
    expect(drawn()).toEqual(expect.arrayContaining([0, 50]));
    await act(async () => release());
    await idle();
    expect(drawn()).toEqual(expect.arrayContaining([0, 50]));
    expect(view.result.current.isFetching).toBe(false);
  });

  it("does not go on reading a search whose order changes with every answer", async () => {
    let order = 0;
    api.searchRevision = () => `s${order++}`;
    const view = await open({ q: "news" });
    act(() => view.result.current.seeRows(40, 60));
    await act(() => vi.advanceTimersByTimeAsync(20_000));
    const { start } = api.queries[0]!;
    const onScreen = api.queries.filter(
      (query) => query.start === start && (query.offset ?? 0) <= 50,
    );
    // Each block's own read, and once more for the order that moved.
    expect(onScreen).toHaveLength(4);
  });

  it("keeps the grid when a part fails and retries only that part on request", async () => {
    const view = await open();
    const failing = Date.parse("2026-01-03T05:00:00.000Z");
    api.errorFor = (query) =>
      Date.parse(query.start) === failing ? new TypeError("offline") : null;

    act(() => view.result.current.see({ fromMs: failing - HOUR, toMs: failing + HOUR }));
    // A read is tried again twice before it is given up.
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    await waitFor(() => expect(view.result.current.failed).toHaveLength(1));
    expect(view.result.current.failed[0]).toMatchObject({ fromRow: 0, toRow: 50 });
    expect(iso(view.result.current.failed[0]!.span.fromMs)).toBe(iso(failing));
    expect(view.result.current.isError).toBe(false);

    api.errorFor = null;
    act(() => view.result.current.retry());
    await waitFor(() => expect(view.result.current.failed).toHaveLength(0));
  });

  it("is the page's failure only when the first read fails with nothing to show", async () => {
    api.errorFor = () => new TypeError("offline");
    const view = renderHook(() => useGuideSheet({}, NOW, 2 * HOUR, null), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    await waitFor(() => expect(view.result.current.isError).toBe(true));
    expect(view.result.current.sheet).toBeUndefined();
  });
});

describe("a lineup that changes while its blocks are read", () => {
  type Sheet = ReturnType<typeof useGuideSheet>["sheet"];
  const revisionsOf = (sheet: Sheet) => [
    ...new Set(sheet?.blocks.map((block) => block.lineupRevision)),
  ];
  /** The guide opened at `openRow`, with every render's lineups noted: two at once is a mix. */
  function track(openRow: number | null) {
    const mixed: string[][] = [];
    const view = renderHook(
      () => {
        const state = useGuideSheet({}, NOW, 2 * HOUR, openRow);
        const revisions = revisionsOf(state.sheet);
        if (revisions.length > 1) mixed.push(revisions);
        return state;
      },
      { wrapper },
    );
    return { view, mixed };
  }
  const heard = (revision: string) =>
    applyTVFrame(queryClient, "profile-1", "snapshot", { data: { lineup_revision: revision } });
  const rowId = (sheet: Sheet, row: number) => indexSheet(sheet!).rowAt(row)?.channel.id;

  it("A asked at rev answers rev-2, B asked at rev answers rev late: both are drawn of rev-2, never mixed", async () => {
    heard("rev");
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    // A (rows 0-49) reaches a server already on rev-2; B (rows 50-99), first
    // asked, one still on rev, slowly. Asked again, B is answered for rev-2.
    api.revision = "rev-2";
    let firstB = true;
    api.revisionFor = (query) => {
      if ((query.offset ?? 0) !== 50 || !firstB) return null;
      firstB = false;
      return "rev";
    };
    api.holdFor = (query, revision) =>
      (query.offset ?? 0) === 50 && revision === "rev" ? held : null;
    const { view, mixed } = track(49);

    await waitFor(() => expect(rowId(view.result.current.sheet, 50)).toBe("ch-50"));
    release();
    await act(() => vi.advanceTimersByTimeAsync(1_000));

    expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]);
    expect(rowId(view.result.current.sheet, 0)).toBe("ch-0");
    expect(mixed).toEqual([]);
  });

  it("B answers rev first, then A answers rev-2: both are drawn of rev-2, never mixed", async () => {
    heard("rev");
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    api.revisionFor = (query) => ((query.offset ?? 0) === 0 ? "rev-2" : null);
    api.holdFor = (_query, revision) => (revision === "rev-2" ? held : null);
    const { view, mixed } = track(49);
    await waitFor(() => expect(rowId(view.result.current.sheet, 50)).toBe("ch-50"));
    expect(revisionsOf(view.result.current.sheet)).toEqual(["rev"]);

    api.revision = "rev-2";
    api.holdFor = null;
    release();
    await waitFor(() => expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]));
    await waitFor(() => expect(rowId(view.result.current.sheet, 50)).toBe("ch-50"));
    expect(mixed).toEqual([]);
  });

  it("opening cold, a first answer of rev and a second of rev-2: the second is the lineup drawn", async () => {
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    api.revisionFor = (query) => ((query.offset ?? 0) === 50 ? "rev-2" : "rev");
    api.holdFor = (query) => ((query.offset ?? 0) === 50 ? held : null);
    const { view, mixed } = track(49);
    await waitFor(() => expect(view.result.current.sheet).toBeDefined());
    api.revision = "rev-2";
    api.revisionFor = null;
    api.holdFor = null;
    release();

    await waitFor(() => expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]));
    await waitFor(() => expect(rowId(view.result.current.sheet, 0)).toBe("ch-0"));
    expect(rowId(view.result.current.sheet, 50)).toBe("ch-50");
    expect(mixed).toEqual([]);
  });

  it("retries a failed new lineup on request", async () => {
    heard("rev");
    const view = await open();
    api.revision = "rev-2";
    api.errorFor = (query) => ((query.offset ?? 0) === 0 ? new TypeError("offline") : null);
    act(() =>
      applyTVFrame(queryClient, "profile-1", "event", {
        event: "tv.collections_changed",
        data: { lineup_revision: "rev-2" },
      }),
    );
    // Asked twice more by the query itself, then given up: said where it is.
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    await waitFor(() => expect(view.result.current.failed).toHaveLength(1));
    expect(view.result.current.failed[0]).toMatchObject({ fromRow: 0, toRow: 50 });

    api.errorFor = null;
    act(() => view.result.current.retry());
    await waitFor(() => expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]));
    expect(view.result.current.failed).toHaveLength(0);
  });

  it("keeps the viewer on the channel they looked at when channels are added above it", async () => {
    heard("rev");
    const view = await open();
    act(() => view.result.current.seeRows(90, 110));
    await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));
    await waitFor(() => expect(rowId(view.result.current.sheet, 90)).toBe("ch-90"));

    // Thirty channels are added at the top: channel 90 is row 120 now.
    api.revision = "rev-2";
    api.added = 30;
    act(() =>
      applyTVFrame(queryClient, "profile-1", "event", {
        event: "tv.collections_changed",
        data: { lineup_revision: "rev-2" },
      }),
    );

    await waitFor(() => expect(view.result.current.moved?.index).toBe(120));
    await waitFor(() => expect(rowId(view.result.current.sheet, 120)).toBe("ch-90"));
    expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]);
  });

  /** The guide over a lineup of `total`, scrolled to rows `from` to `to`, read. */
  async function scrolledTo(total: number, from: number, to: number) {
    heard("rev");
    api.total = total;
    const view = await open();
    act(() => view.result.current.seeRows(from, to));
    await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));
    await waitFor(() => expect(rowId(view.result.current.sheet, from)).toBe(`ch-${from}`));
    return view;
  }
  const lineupMoves = () => {
    api.revision = "rev-2";
    act(() =>
      applyTVFrame(queryClient, "profile-1", "event", {
        event: "tv.collections_changed",
        data: { lineup_revision: "rev-2" },
      }),
    );
  };
  const readsOf = (revision: string) => api.queries.filter((query) => query.revision === revision);

  it("follows the viewer's channel past the old list's end when the lineup grows above it", async () => {
    // 100 channels, the viewer at rows 80-99; 100 are added on top: channel 80 is row 180.
    const view = await scrolledTo(100, 80, 99);
    api.added = 100;
    lineupMoves();

    await waitFor(() => expect(view.result.current.moved?.index).toBe(180));
    // The rows there are read under the new lineup, though the old one ended at row 99.
    await waitFor(() => expect(rowId(view.result.current.sheet, 180)).toBe("ch-80"));
    expect(view.result.current.sheet?.total).toBe(200);
    expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]);
    expect(readsOf("rev-2").some((query) => query.offset === 150)).toBe(true);
  });

  it("follows the viewer's channel up when channels above it are taken away", async () => {
    // 200 channels, the viewer at rows 180-199; the first 100 go: channel 180 is row 80.
    const view = await scrolledTo(200, 180, 199);
    api.added = -100;
    lineupMoves();

    await waitFor(() => expect(view.result.current.moved?.index).toBe(80));
    await waitFor(() => expect(rowId(view.result.current.sheet, 80)).toBe("ch-180"));
    expect(view.result.current.sheet?.total).toBe(100);
    expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]);
  });

  it("stays at the rows the viewer was at when their channel is taken away", async () => {
    // 200 channels, the viewer at rows 80-99; the first 90 go, channel 80 with them.
    const view = await scrolledTo(200, 80, 99);
    api.added = -90;
    lineupMoves();

    await waitFor(() => expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]));
    expect(view.result.current.moved).toBeNull();
    expect(rowId(view.result.current.sheet, 80)).toBe("ch-170");
    expect(view.result.current.sheet?.total).toBe(110);
  });

  it("shows the list's new end when it shrinks to above the rows the viewer was at", async () => {
    // 200 channels, the viewer at rows 180-199; the last 150 go, the viewer's with them.
    const view = await scrolledTo(200, 180, 199);
    api.cut = 150;
    lineupMoves();

    // The block the viewer was at says the list is 50 long now.
    await waitFor(() => expect(view.result.current.sheet?.total).toBe(50));
    expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]);
    // The grid shows the list's last rows; they are read.
    act(() => view.result.current.seeRows(30, 49));
    await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));
    await waitFor(() => expect(rowId(view.result.current.sheet, 49)).toBe("ch-49"));
  });

  it("reads nothing ahead while the viewer's channel is being found, and keeps the old rows drawn", async () => {
    const view = await scrolledTo(16_000, 100, 119);
    await idle();
    let found!: () => void;
    api.channelsGate = new Promise<void>((resolve) => {
      found = resolve;
    });
    api.added = 30;
    lineupMoves();

    // The read that finds channel 100 takes a second: the page goes idle meanwhile.
    await act(() => vi.advanceTimersByTimeAsync(1_000));
    expect(readsOf("rev-2")).toHaveLength(0);
    expect(revisionsOf(view.result.current.sheet)).toEqual(["rev"]);
    expect(rowId(view.result.current.sheet, 100)).toBe("ch-100");

    found();
    await waitFor(() => expect(rowId(view.result.current.sheet, 130)).toBe("ch-100"));
  });

  it("drops the channel being found when the viewer turns to another list", async () => {
    const view = await scrolledTo(16_000, 100, 119);
    let found!: () => void;
    api.channelsGate = new Promise<void>((resolve) => {
      found = resolve;
    });
    api.added = 30;
    lineupMoves();
    await waitFor(() => expect(api.channelQueries).toHaveLength(1));

    // The viewer turns to a collection while channel 100 is still being found.
    view.rerender({ filter: { collectionId: "small" } });
    found();
    await waitFor(() => expect(rowId(view.result.current.sheet, 0)).toBe("col-0"));
    await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));

    // The collection opens at its start; channel 100 is not looked for in it.
    expect(api.channelQueries).toHaveLength(1);
    expect(api.channelQueries[0]).not.toHaveProperty("collection_id");
    expect(view.result.current.moved).toBeNull();
    expect(rowId(view.result.current.sheet, 0)).toBe("col-0");
  });

  it("reads nothing for a lineup change while the tab is hidden, and follows it once back", async () => {
    const view = await scrolledTo(16_000, 100, 119);
    await idle();
    const before = api.queries.length;
    const setVisibility = (state: "hidden" | "visible") => {
      Object.defineProperty(document, "visibilityState", { configurable: true, value: state });
      act(() => void document.dispatchEvent(new Event("visibilitychange")));
    };
    setVisibility("hidden");
    api.added = 30;
    lineupMoves();

    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(api.queries.length).toBe(before);
    expect(api.channelReads).toBe(0);
    expect(revisionsOf(view.result.current.sheet)).toEqual(["rev"]);

    setVisibility("visible");
    await waitFor(() => expect(rowId(view.result.current.sheet, 130)).toBe("ch-100"));
    expect(api.channelReads).toBe(1);
  });

  it("reads each block once when two asked before a change both answer the new lineup", async () => {
    // The tab heard "rev"; the server is on rev-2 already. Blocks 0 and 1 are asked under "?".
    heard("rev");
    api.revision = "rev-2";
    const { view } = track(49);
    await waitFor(() => expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]));
    await waitFor(() => expect(rowId(view.result.current.sheet, 50)).toBe("ch-50"));
    await act(() => vi.advanceTimersByTimeAsync(1_000));

    // Of the stretch on screen, each block was read once.
    const shown = api.queries[0]!.start;
    const readsAt = (offset: number) =>
      api.queries.filter((query) => query.start === shown && (query.offset ?? 0) === offset);
    expect(readsAt(0)).toHaveLength(1);
    expect(readsAt(50)).toHaveLength(1);
  });

  it("draws the new lineup at once when its blocks were in before the change was heard", async () => {
    heard("rev");
    const view = await open();
    await waitFor(() => expect(rowId(view.result.current.sheet, 0)).toBe("ch-0"));
    // The blocks drawn, as the new lineup has them (thirty added on top), are
    // in before the change is heard: nothing is read for it.
    const root = tvKeys.guideBlocks("profile-1");
    for (const query of queryClient.getQueryCache().findAll({ queryKey: root })) {
      const data = query.state.data as GuideBlock | undefined;
      if (!data) continue;
      // [...root, filterKey, revision, startMs, endMs, block]
      const key = [...query.queryKey];
      key[root.length + 1] = "rev-2";
      queryClient.setQueryData(key, { ...data, lineupRevision: "rev-2" });
    }
    const reads = api.queries.length;
    api.revision = "rev-2";
    act(() =>
      applyTVFrame(queryClient, "profile-1", "event", {
        event: "tv.collections_changed",
        data: { lineup_revision: "rev-2" },
      }),
    );

    await waitFor(() => expect(revisionsOf(view.result.current.sheet)).toEqual(["rev-2"]));
    expect(api.queries.length).toBe(reads);
  });

  it("does not prefetch around the drag-start block during a long scroll and settles quickly after rapid steps", async () => {
    const view = await open();
    await idle();
    api.queries = [];

    // Rapid scrollbar drag from row 0 to row 10,000 in 20 ms steps (600 ms total).
    for (let step = 1; step <= 30; step++) {
      const row = Math.round((10_000 * step) / 30);
      act(() => view.result.current.seeRows(row, row + 10));
      await act(() => vi.advanceTimersByTimeAsync(20));
    }

    // While dragging past 300 ms, no prefetch around the drag-start block (300) should have fired.
    expect(
      offsets().filter((offset) => offset === 250 || offset === 350 || offset === 400),
    ).toEqual([]);

    // Rapid steps settle well before GUIDE_HELD_SETTLE_MS (250 ms) and read the landing block.
    await act(() => vi.advanceTimersByTimeAsync(110));
    await waitFor(() => expect(indexSheet(view.result.current.sheet!).rowAt(10_000)).toBeDefined());
    expect(offsets()).toContain(10_000);
  });

  it("draws a warm cached block immediately on a jump back without waiting for settle", async () => {
    const view = await open();
    await idle();
    // Warm block 150 (row 7,500), then jump away to row 15,550 so block 150 leaves the drawn window.
    act(() => view.result.current.seeRows(7_500, 7_510));
    await waitFor(() => expect(indexSheet(view.result.current.sheet!).rowAt(7_500)).toBeDefined());
    act(() => view.result.current.seeRows(15_550, 15_560));
    await act(() => vi.advanceTimersByTimeAsync(GUIDE_HELD_SETTLE_MS + 10));
    await waitFor(() => expect(indexSheet(view.result.current.sheet!).rowAt(15_550)).toBeDefined());

    // Immediately jump back to the warm block (within GUIDE_QUIET_MS so settle is debounced):
    // cached rows must appear immediately with zero network requests.
    api.queries = [];
    act(() => view.result.current.seeRows(7_500, 7_510));
    expect(indexSheet(view.result.current.sheet!).rowAt(7_500)?.channel.id).toBe("ch-7500");
    expect(api.queries).toHaveLength(0);
  });

  it("defers first-step reads during a scrollbar drag and flushes immediately on release", async () => {
    const view = await open();
    await idle();
    api.queries = [];

    // Starting a scrollbar drag skips the eager quiet-window read on the first movement.
    act(() => {
      view.result.current.setDragging(true);
      view.result.current.seeRows(500, 510);
    });
    expect(api.queries).toHaveLength(0);

    // Dragging through intermediate rows still sends nothing while moving.
    for (const row of [2_000, 5_000, 9_500]) {
      await act(() => vi.advanceTimersByTimeAsync(30));
      act(() => view.result.current.seeRows(row, row + 10));
    }
    expect(api.queries).toHaveLength(0);

    // Releasing the scrollbar flushes immediately without waiting out the settle timer.
    act(() => view.result.current.setDragging(false));
    await waitFor(() => expect(offsets()).toEqual([9_500]));
    await waitFor(() => expect(indexSheet(view.result.current.sheet!).rowAt(9_500)).toBeDefined());
  });
});
