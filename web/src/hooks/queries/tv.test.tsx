import { QueryClient, QueryClientProvider, useQuery, useQueryClient } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import type {
  TVCapabilities,
  TVGuidePage,
  TVGuidePageQuery,
  TVOnNowPage,
  TVOnNowPageQuery,
} from "@/api/v2/tv";
import {
  applyTVFrame,
  currentLineupRevision,
  onTVScheduleMayHaveChanged,
  readOfLineup,
  reloadGuidesOwed,
  tvKeys,
  useLiveTVAvailable,
  useSetTVCollectionHidden,
  useSetTVFavorite,
  tvGuideBlockQuery,
  useLineupKey,
  useTVOnNowBlocks,
  forgetTVState,
  guideBlockReads,
  useTVListCount,
  useTVRowOf,
} from "./tv";
import { useChannelLineup } from "@/hooks/useChannelLineup";
import { LineupStaleError, lineupKeyOf } from "./tvRevision";
import { guideFilterKey } from "@/lib/tv/guideBlocks";
import { serverClockOffsetMs } from "@/lib/tv/serverClock";

const api = vi.hoisted(() => ({
  capabilities: null as unknown,
  revision: "rev-1",
  favorite: false,
  channelReads: 0,
  guideReads: [] as AbortSignal[],
  guideQueries: [] as unknown[],
  /** What the next guide reads reject with, when set. */
  guideError: null as unknown,
  capabilityReads: 0,
  guideGate: null as Promise<void> | null,
  /** Held back until a test lets it through: every channel list read. */
  channelGate: null as Promise<void> | null,
  /** Runs as a channel list read is answered, after its lineup is chosen. */
  onChannelAnswer: null as null | (() => void),
  /** A lineup served one channel a page, `guidePages` pages long; 0 for the plain answer. */
  guidePages: 0,
  /** Held back until a test lets it through: every guide page after the first. */
  guideLaterPages: null as Promise<void> | null,
  guideLaterFails: false,
  setFavorite: vi.fn(),
  setHidden: vi.fn(),
  /** Every On Now page asked for, by its cursor ("" for a first page). */
  onNowCursors: [] as string[],
  /** What On Now answers a cursor with; a first page names the channel `first-<n>`. */
  onNowPage: null as unknown,
}));
vi.mock("@/api/v2/tv", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/tv")>()),
  readTVCapabilities: async () => {
    api.capabilityReads += 1;
    return api.capabilities;
  },
  readTVChannels: async () => {
    api.channelReads += 1;
    // The lineup the server had when the read was made.
    const revision = api.revision;
    await api.channelGate;
    api.onChannelAnswer?.();
    return {
      items: [
        {
          id: "ch-1",
          name: "One",
          mode: "scheduled",
          tags: [],
          favorite: api.favorite,
          listed: true,
        },
      ],
      lineup_revision: revision,
    };
  },
  readTVGuidePage: async (
    query: { start: string; end: string },
    signal: AbortSignal,
  ): Promise<TVGuidePage> => {
    api.guideReads.push(signal);
    api.guideQueries.push(query);
    // The lineup the server had when the read was made.
    const revision = api.revision;
    await api.guideGate;
    if (api.guideError) throw api.guideError;
    const channelId = (query as TVGuidePageQuery).channel_id;
    if (api.guidePages > 0) {
      const index = Number((query as TVGuidePageQuery).cursor ?? 1);
      if (index > 1) await api.guideLaterPages;
      if (index > 1 && api.guideLaterFails) throw new TypeError("offline");
      return {
        start: query.start,
        end: query.end,
        server_time: new Date().toISOString(),
        timezone: "UTC",
        utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
        lineup_revision: revision,
        items: [
          {
            channel: {
              id: `ch-${index}`,
              name: "One",
              mode: "live",
              tags: [],
              favorite: false,
              listed: true,
            },
            cells: [
              {
                start_at: query.start,
                end_at: query.end,
                status: "unavailable",
                reason: "no_program",
              },
            ],
          },
        ],
        page:
          index < api.guidePages
            ? { has_more: true, next_cursor: String(index + 1) }
            : { has_more: false },
      };
    }
    return {
      start: query.start,
      end: query.end,
      server_time: new Date().toISOString(),
      timezone: "UTC",
      utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
      lineup_revision: revision,
      items: channelId
        ? [
            {
              channel: {
                id: channelId,
                name: "One",
                mode: "scheduled",
                tags: [],
                favorite: false,
                listed: false,
              },
              cells: [
                {
                  start_at: query.start,
                  end_at: query.end,
                  status: "unavailable",
                  reason: "no_program",
                },
              ],
            },
          ]
        : [],
    };
  },
  setTVFavorite: api.setFavorite,
  setTVCollectionHidden: api.setHidden,
  readTVOnNowPage: async (query: TVOnNowPageQuery): Promise<TVOnNowPage> => {
    api.onNowCursors.push(query.cursor ?? "");
    return (api.onNowPage as (query: TVOnNowPageQuery) => TVOnNowPage)(query);
  },
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));

const PROFILE = "profile-1";
/** The first block of the whole lineup over one stretch: what the Full Guide reads. */
const BLOCK = { filterKey: guideFilterKey({}), startMs: 0, endMs: 6 * 60 * 60 * 1000, block: 0 };
/** The block's key under one lineup revision. */
const guideKey = (revision: string) =>
  tvKeys.guideBlock(PROFILE, BLOCK.filterKey, revision, BLOCK.startMs, BLOCK.endMs, 0);
const GUIDE = guideKey("?");
/** The block as the Full Guide reads it: under the lineup the cache holds. */
function useGuideBlock(spec = BLOCK) {
  const queryClient = useQueryClient();
  const revision = useLineupKey();
  return useQuery(tvGuideBlockQuery(queryClient, PROFILE, { ...spec, revision }));
}

beforeEach(() => {
  api.revision = "rev-1";
  api.favorite = false;
  api.channelReads = 0;
  api.guideReads = [];
  api.guideQueries = [];
  api.guideError = null;
  api.capabilityReads = 0;
  api.guideGate = null;
  api.channelGate = null;
  api.onChannelAnswer = null;
  api.guidePages = 0;
  api.guideLaterPages = null;
  api.guideLaterFails = false;
  api.setFavorite.mockReset().mockResolvedValue(undefined);
  api.setHidden.mockReset().mockResolvedValue(undefined);
  api.onNowCursors = [];
  api.onNowPage = onNowReads();
});

/** On Now, one whole page a read: each read names its channel `first-<n>`, the n-th read. */
function onNowReads() {
  let issued = 0;
  const item = (id: string) => ({
    channel: { id, name: id, mode: "scheduled" as const, tags: [], favorite: false, listed: true },
    reason: "no_program" as const,
  });
  return (): TVOnNowPage => {
    issued += 1;
    return {
      lineup_revision: api.revision,
      server_time: new Date().toISOString(),
      timezone: "UTC",
      utc_offsets: [{ from: new Date().toISOString(), utc_offset_seconds: 0 }],
      items: [item(`first-${issued}`)],
      page: { has_more: false },
    };
  };
}

function wrapperFor(queryClient: QueryClient) {
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
}

/** A client holding one lineup list and one guide window, both fresh and unobserved. */
function seededClient() {
  return seededClientFrom(new QueryClient());
}

/** `queryClient` holding a channel list and a guide block, as if just read. */
function seededClientFrom(queryClient: QueryClient) {
  queryClient.setQueryData(tvKeys.listCount(PROFILE, BLOCK.filterKey), 1);
  queryClient.setQueryData(GUIDE, { rows: [] });
  return queryClient;
}

function stale(queryClient: QueryClient) {
  return {
    channels: queryClient.getQueryState(tvKeys.listCount(PROFILE, BLOCK.filterKey))?.isInvalidated,
    guide: queryClient.getQueryState(GUIDE)?.isInvalidated,
  };
}

const event = (name: string, revision: string | null) => ({
  event: name,
  data: revision === null ? null : { lineup_revision: revision },
});

/** A client whose tab already had its first snapshot, holding `rev-1`. */
function connectedClient() {
  const queryClient = seededClient();
  applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
  return queryClient;
}

describe("applyTVFrame", () => {
  it("changes nothing for the first snapshot of a tab", () => {
    const queryClient = seededClient();
    const listener = vi.fn();
    const off = onTVScheduleMayHaveChanged(listener);

    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    off();

    // What it would reload was read moments ago.
    expect(stale(queryClient)).toEqual({ channels: false, guide: false });
    expect(listener).not.toHaveBeenCalled();
  });

  it("forgets the lineup it heard when the cache is cleared: the next snapshot is a first again", () => {
    const queryClient = connectedClient();
    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
    expect(lineupKeyOf(queryClient, PROFILE)).toBe("rev-2");

    // Signed out, or another profile and back: the app clears the cache and forgets this.
    queryClient.clear();
    forgetTVState(queryClient);
    expect(currentLineupRevision(queryClient, PROFILE)).toBeUndefined();
    expect(lineupKeyOf(queryClient, PROFILE)).toBe("?");

    const seeded = seededClientFrom(queryClient);
    const listener = vi.fn();
    const off = onTVScheduleMayHaveChanged(listener);
    applyTVFrame(seeded, PROFILE, "snapshot", { data: { lineup_revision: "rev-2" } });
    off();
    expect(stale(seeded)).toEqual({ channels: false, guide: false });
    expect(listener).not.toHaveBeenCalled();
  });

  it("drops guide pages on tv.guide_changed even when the revision is the same", () => {
    const queryClient = connectedClient();
    const listener = vi.fn();
    const off = onTVScheduleMayHaveChanged(listener);

    applyTVFrame(queryClient, PROFILE, "event", event("tv.guide_changed", "rev-1"));
    off();

    // A schedule rebuild does not move the revision; the lists stay, and a
    // tuned channel is told the slot on air is untouched.
    expect(stale(queryClient)).toEqual({ channels: false, guide: true });
    expect(listener).toHaveBeenCalledExactlyOnceWith({ lineupChanged: false });
  });

  it("reloads channels and collections when the revision differs or is null", () => {
    for (const revision of ["rev-2", null]) {
      const queryClient = connectedClient();
      applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", revision));
      // A new revision re-keys the guide's blocks: they are read under it where
      // they are shown. An unknown one re-keys nothing, so they are read again.
      expect(stale(queryClient)).toEqual({ channels: true, guide: revision === null });
      expect(currentLineupRevision(queryClient, PROFILE)).toBe(revision ?? "rev-1");
    }
  });

  it("tells a tuned channel when the lineup itself changed", () => {
    const queryClient = connectedClient();
    const listener = vi.fn();
    const off = onTVScheduleMayHaveChanged(listener);

    applyTVFrame(queryClient, PROFILE, "event", event("tv.guide_changed", "rev-2"));
    off();

    expect(listener).toHaveBeenCalledExactlyOnceWith({ lineupChanged: true });
  });

  it("tells a tuned channel when a collection edit changed the lineup", () => {
    const queryClient = connectedClient();
    const listener = vi.fn();
    const off = onTVScheduleMayHaveChanged(listener);

    // An administrator took the channel out of the collection this profile was granted.
    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
    off();

    expect(listener).toHaveBeenCalledExactlyOnceWith({ lineupChanged: true });
  });

  it("ignores tv.collections_changed for the revision already held", () => {
    const queryClient = connectedClient();
    const listener = vi.fn();
    const off = onTVScheduleMayHaveChanged(listener);

    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-1"));
    off();

    expect(stale(queryClient)).toEqual({ channels: false, guide: false });
    expect(listener).not.toHaveBeenCalled();
  });

  it("treats a snapshot after a reconnect as a possible schedule and lineup change", () => {
    const queryClient = connectedClient();
    const listener = vi.fn();
    const off = onTVScheduleMayHaveChanged(listener);

    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    off();

    // Events may have been missed while the socket was away.
    expect(stale(queryClient)).toEqual({ channels: false, guide: true });
    expect(listener).toHaveBeenCalledExactlyOnceWith({ lineupChanged: true });
  });

  it("keeps one profile's revision apart from another's", () => {
    const queryClient = connectedClient();
    queryClient.setQueryData(tvKeys.listCount("profile-2", BLOCK.filterKey), 1);

    applyTVFrame(queryClient, "profile-2", "snapshot", { data: { lineup_revision: "other" } });
    applyTVFrame(queryClient, "profile-2", "event", event("tv.collections_changed", "other-2"));

    expect(
      queryClient.getQueryState(tvKeys.listCount("profile-2", BLOCK.filterKey))?.isInvalidated,
    ).toBe(true);
    expect(stale(queryClient)).toEqual({ channels: false, guide: false });
  });
});

describe("the guide under a stream of events", () => {
  it("lets a read in flight finish, then reads once more", async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    let open!: () => void;
    api.guideGate = new Promise<void>((resolve) => {
      open = resolve;
    });
    const guide = renderHook(() => useGuideBlock(), { wrapper: wrapperFor(queryClient) });
    await waitFor(() => expect(api.guideReads).toHaveLength(1));

    // Schedule events keep arriving while the window is still being read.
    for (let count = 0; count < 6; count++) {
      applyTVFrame(queryClient, PROFILE, "event", event("tv.guide_changed", "rev-1"));
    }
    expect(api.guideReads).toHaveLength(1);
    expect(api.guideReads[0]!.aborted).toBe(false);

    api.guideGate = null;
    open();
    await waitFor(() => expect(guide.result.current.isSuccess).toBe(true));
    // The read that started before the events is followed by exactly one more.
    await waitFor(() => expect(api.guideReads).toHaveLength(2));
    await waitFor(() => expect(guide.result.current.isFetching).toBe(false));
    expect(api.guideReads).toHaveLength(2);
    expect(api.guideReads.every((signal) => !signal.aborted)).toBe(true);
  });

  it("waits for a read ahead in flight, which no view shows, before reading once more", async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    let open!: () => void;
    api.guideGate = new Promise<void>((resolve) => {
      open = resolve;
    });
    // A block read ahead: nothing observes it while it is read.
    void queryClient.prefetchQuery(
      tvGuideBlockQuery(queryClient, PROFILE, { ...BLOCK, revision: "?" }),
    );
    await waitFor(() => expect(api.guideReads).toHaveLength(1));
    const invalidate = queryClient.invalidateQueries.bind(queryClient);
    let reloads = 0;
    vi.spyOn(queryClient, "invalidateQueries").mockImplementation((...args) => {
      // The guides' reload picks its reads by a predicate (the event's other
      // invalidations name a key). One that never yields would hang the test:
      // it is stopped here, counted.
      if (typeof args[0]?.predicate === "function" && ++reloads > 50) {
        return new Promise<void>(() => {});
      }
      return invalidate(...args);
    });

    applyTVFrame(queryClient, PROFILE, "event", event("tv.guide_changed", "rev-1"));
    await act(() => new Promise((resolve) => setTimeout(resolve, 20)));
    expect(reloads).toBe(1);

    api.guideGate = null;
    open();
    // Once it is in, one more pass marks it to be read again where it is shown.
    await waitFor(() => expect(queryClient.getQueryState(GUIDE)?.isInvalidated).toBe(true));
    expect(reloads).toBe(2);
    expect(api.guideReads).toHaveLength(1);
  });
});

describe("an answer read under an older lineup", () => {
  it("does not take the revision back, and is read again", async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    let open!: () => void;
    api.guideGate = new Promise<void>((resolve) => {
      open = resolve;
    });
    renderHook(() => useGuideBlock(), { wrapper: wrapperFor(queryClient) });
    await waitFor(() => expect(api.guideReads).toHaveLength(1));

    // The lineup changes while the block is being read; the read answers for the old one.
    api.revision = "rev-2";
    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
    api.guideGate = null;
    open();
    await act(async () => {});

    expect(currentLineupRevision(queryClient, PROFILE)).toBe("rev-2");
    // Read again for the lineup there is now.
    await waitFor(() =>
      expect(
        queryClient.getQueryData<{ lineupRevision: string }>(guideKey("rev-2"))?.lineupRevision,
      ).toBe("rev-2"),
    );
  });
});

describe("a read whose answer is older news", () => {
  it("is made again under the lineup the cache holds, and the cache keeps that lineup", async () => {
    const queryClient = new QueryClient();
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    let calls = 0;
    const { answer, verdict } = await readOfLineup(
      queryClient,
      PROFILE,
      async () => {
        calls += 1;
        if (calls === 1) {
          // The lineup moves while the first read is on its way; it answers the old one.
          applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
          return { revision: "rev-1" };
        }
        return { revision: "rev-2" };
      },
      (read) => read.revision,
    );
    expect(calls).toBe(2);
    expect(answer.revision).toBe("rev-2");
    expect(verdict).toBe("current");
    expect(currentLineupRevision(queryClient, PROFILE)).toBe("rev-2");
  });
});

describe("a read whose answers keep being older news", () => {
  it("gives up with an error, never the old answer, after three in a row", async () => {
    const queryClient = new QueryClient();
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    let calls = 0;
    const read = readOfLineup(
      queryClient,
      PROFILE,
      async () => {
        calls += 1;
        // Each time, the lineup moves on while the read is out.
        applyTVFrame(
          queryClient,
          PROFILE,
          "event",
          event("tv.collections_changed", `rev-${calls + 1}`),
        );
        return { revision: `rev-${calls}` };
      },
      (answer) => answer.revision,
    );
    await expect(read).rejects.toBeInstanceOf(LineupStaleError);
    expect(calls).toBe(3);
    expect(currentLineupRevision(queryClient, PROFILE)).toBe("rev-4");
  });

  it("leaves a list's count an error to try again, not a count of an old lineup", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    let moves = 1;
    api.onChannelAnswer = () => {
      moves += 1;
      api.revision = `rev-${moves}`;
      applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", api.revision));
    };
    const { result } = renderHook(() => useTVListCount({}), { wrapper: wrapperFor(queryClient) });

    // The retry budget also covers stale answers.
    await act(() => vi.advanceTimersByTimeAsync(5_000));
    await waitFor(() => expect(result.current.isError).toBe(true));
    expect(result.current.error).toBeInstanceOf(LineupStaleError);
    expect(result.current.data).toBeUndefined();
    expect(api.channelReads).toBe(3);
    vi.useRealTimers();
  });
});

describe("the row of the channel watched last", () => {
  it("is read again when it answers for a lineup older than the one there is now", async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    let open!: () => void;
    api.channelGate = new Promise<void>((resolve) => {
      open = resolve;
    });
    const { result } = renderHook(() => useTVRowOf({}, "ch-1"), {
      wrapper: wrapperFor(queryClient),
    });
    await waitFor(() => expect(api.channelReads).toBe(1));

    // The lineup changes while the row is being read; the read answers for the old one.
    api.revision = "rev-2";
    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
    api.channelGate = null;
    open();

    await waitFor(() => expect(result.current.data).toBe(0));
    // Read again under the lineup there is now, not kept from the old one.
    expect(api.channelReads).toBe(2);
    expect(currentLineupRevision(queryClient, PROFILE)).toBe("rev-2");
  });
});

describe("the guide in a hidden tab", () => {
  const setVisibility = (state: "hidden" | "visible") =>
    Object.defineProperty(document, "visibilityState", { configurable: true, value: state });
  afterEach(() => {
    Reflect.deleteProperty(document, "visibilityState");
  });

  it("reads nothing for reconnects and schedule events, then reads once on return", async () => {
    const queryClient = new QueryClient();
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    renderHook(() => useGuideBlock(), { wrapper: wrapperFor(queryClient) });
    await waitFor(() => expect(queryClient.getQueryState(GUIDE)?.status).toBe("success"));
    expect(api.guideReads).toHaveLength(1);

    // The socket reconnects every few minutes; each snapshot drops the guides.
    setVisibility("hidden");
    for (let reconnect = 0; reconnect < 6; reconnect++) {
      applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
      applyTVFrame(queryClient, PROFILE, "event", event("tv.guide_changed", "rev-1"));
    }
    await act(async () => {});
    expect(api.guideReads).toHaveLength(1);
    expect(queryClient.getQueryState(GUIDE)?.isInvalidated).toBe(true);

    setVisibility("visible");
    reloadGuidesOwed(queryClient, PROFILE);
    await waitFor(() => expect(api.guideReads).toHaveLength(2));
    // Nothing more is owed.
    reloadGuidesOwed(queryClient, PROFILE);
    await act(async () => {});
    expect(api.guideReads).toHaveLength(2);
  });

  it("reads the lists nothing for a lineup change while hidden, then once on return", async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    renderHook(() => useTVListCount({}), { wrapper: wrapperFor(queryClient) });
    await waitFor(() => expect(api.channelReads).toBe(1));

    setVisibility("hidden");
    api.revision = "rev-2";
    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
    await act(async () => {});
    expect(api.channelReads).toBe(1);
    expect(
      queryClient.getQueryState(tvKeys.listCount(PROFILE, BLOCK.filterKey))?.isInvalidated,
    ).toBe(true);

    setVisibility("visible");
    reloadGuidesOwed(queryClient, PROFILE);
    await waitFor(() => expect(api.channelReads).toBe(2));
  });

  it("reads no guide block on return when only On Now was owed", async () => {
    const queryClient = new QueryClient();
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    setVisibility("hidden");
    // A lineup change alone: the blocks are re-keyed, On Now is owed a read.
    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
    api.revision = "rev-2";
    renderHook(() => useGuideBlock(), { wrapper: wrapperFor(queryClient) });
    await waitFor(() => expect(api.guideReads).toHaveLength(1));

    setVisibility("visible");
    reloadGuidesOwed(queryClient, PROFILE);
    await act(async () => {});
    expect(api.guideReads).toHaveLength(1);
  });
});

describe("favorites and hidden collections", () => {
  function renderLineup() {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    const hooks = renderHook(
      () => ({
        lineup: useChannelLineup("ch-1"),
        guide: useGuideBlock(),
        setFavorite: useSetTVFavorite(),
        setHidden: useSetTVCollectionHidden(),
      }),
      { wrapper: wrapperFor(queryClient) },
    );
    const favorite = () => hooks.result.current.lineup.channel?.favorite;
    return { queryClient, hooks, favorite };
  }

  async function loaded(hooks: ReturnType<typeof renderLineup>["hooks"]) {
    await waitFor(() => expect(hooks.result.current.lineup.channel?.id).toBe("ch-1"));
    await waitFor(() => expect(hooks.result.current.guide.isSuccess).toBe(true));
  }

  it("turns the star at once and reloads the lists and the guide once", async () => {
    const { queryClient, hooks, favorite } = renderLineup();
    await loaded(hooks);
    let finish!: () => void;
    api.setFavorite.mockReturnValue(
      new Promise<void>((resolve) => {
        finish = resolve;
      }),
    );

    act(() => hooks.result.current.setFavorite.mutate({ channelId: "ch-1", favorite: true }));
    // Before the server answered.
    await waitFor(() => expect(favorite()).toBe(true));
    expect(api.channelReads).toBe(1);

    // The write moves the profile's lineup revision.
    api.revision = "rev-2";
    api.favorite = true;
    await act(async () => finish());
    await waitFor(() => expect(hooks.result.current.setFavorite.isSuccess).toBe(true));
    expect(api.setFavorite).toHaveBeenCalledWith("ch-1", true);
    expect(api.channelReads).toBe(2);
    expect(api.guideReads).toHaveLength(2);

    // The server tells this profile about its own write a moment later.
    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
    await act(async () => {});

    expect(api.channelReads).toBe(2);
    expect(api.guideReads).toHaveLength(2);
    expect(favorite()).toBe(true);

    // A schedule rebuild folded into the same moments arrives as
    // tv.guide_changed with the revision the write left: the guide is read
    // again for it, the lists are not.
    applyTVFrame(queryClient, PROFILE, "event", event("tv.guide_changed", "rev-2"));
    await waitFor(() => expect(api.guideReads).toHaveLength(3));
    expect(api.channelReads).toBe(2);
  });

  it("turns the star in On Now's blocks a search read, and sends the write", async () => {
    // The Full Guide's search read On Now for a block of rows.
    api.onNowPage = (query: TVOnNowPageQuery): TVOnNowPage => ({
      items: [
        {
          channel: {
            id: "ch-1",
            name: "One",
            mode: "scheduled",
            tags: [],
            favorite: false,
            listed: true,
          },
          reason: "no_program",
        },
      ],
      page: { has_more: false },
      lineup_revision: api.revision,
      server_time: new Date().toISOString(),
      timezone: "UTC",
      utc_offsets: [{ from: new Date().toISOString(), utc_offset_seconds: 0 }],
      position: { offset: query.offset ?? 0, total: 1 },
    });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const hooks = renderHook(
      () => ({ blocks: useTVOnNowBlocks({}, [0]), setFavorite: useSetTVFavorite() }),
      { wrapper: wrapperFor(queryClient) },
    );
    await waitFor(() => expect(hooks.result.current.blocks.items).toHaveLength(1));

    let finish!: () => void;
    api.setFavorite.mockReturnValue(
      new Promise<void>((resolve) => {
        finish = resolve;
      }),
    );

    act(() => hooks.result.current.setFavorite.mutate({ channelId: "ch-1", favorite: true }));

    // The star turns at once in the blocks, and the write goes out.
    await waitFor(() =>
      expect(hooks.result.current.blocks.items?.[0]?.channel.favorite).toBe(true),
    );
    expect(api.setFavorite).toHaveBeenCalledWith("ch-1", true);
    await act(async () => finish());
    await waitFor(() => expect(hooks.result.current.setFavorite.isSuccess).toBe(true));
  });

  it("does not reload twice when the event arrives before the reload has landed", async () => {
    const { queryClient, hooks } = renderLineup();
    await loaded(hooks);
    api.revision = "rev-2";
    let open!: () => void;
    api.guideGate = new Promise<void>((resolve) => {
      open = resolve;
    });

    act(() => hooks.result.current.setFavorite.mutate({ channelId: "ch-1", favorite: true }));
    await waitFor(() => expect(api.guideReads).toHaveLength(2));
    applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2"));
    api.guideGate = null;
    open();
    await waitFor(() => expect(hooks.result.current.setFavorite.isSuccess).toBe(true));
    await act(async () => {});

    expect(api.channelReads).toBe(2);
    expect(api.guideReads).toHaveLength(2);
  });

  it("turns the star back when the server refuses, and reloads nothing", async () => {
    const { hooks, favorite } = renderLineup();
    await loaded(hooks);
    let refuse!: (error: Error) => void;
    api.setFavorite.mockReturnValue(
      new Promise<void>((_resolve, reject) => {
        refuse = reject;
      }),
    );

    act(() => hooks.result.current.setFavorite.mutate({ channelId: "ch-1", favorite: true }));
    await waitFor(() => expect(favorite()).toBe(true));
    await act(async () => refuse(new Error("refused")));
    await waitFor(() => expect(hooks.result.current.setFavorite.isError).toBe(true));

    expect(favorite()).toBe(false);
    expect(api.channelReads).toBe(1);
  });

  it("reloads once after hiding a collection, and once after showing it again", async () => {
    const { hooks } = renderLineup();
    await loaded(hooks);

    api.revision = "rev-2";
    await act(() =>
      hooks.result.current.setHidden.mutateAsync({ collectionId: "col-1", hidden: true }),
    );
    expect(api.setHidden).toHaveBeenLastCalledWith("col-1", true);
    expect(api.channelReads).toBe(2);

    // Undo.
    api.revision = "rev-3";
    await act(() =>
      hooks.result.current.setHidden.mutateAsync({ collectionId: "col-1", hidden: false }),
    );
    expect(api.setHidden).toHaveBeenLastCalledWith("col-1", false);
    expect(api.channelReads).toBe(3);
    expect(api.guideReads).toHaveLength(3);
  });

  it("reloads the other lists when a response carries a newer lineup revision", async () => {
    const { queryClient, hooks } = renderLineup();
    await loaded(hooks);

    // The lineup changed and no event said so; the guide's next answer does.
    api.revision = "rev-9";
    await act(() => queryClient.refetchQueries({ queryKey: GUIDE }));

    await waitFor(() => expect(api.channelReads).toBe(2));
  });
});

describe("a read that says TV channels are off", () => {
  it("reads the capability again, so the screens that depend on it follow", async () => {
    api.capabilities = { state: "available", allowed: true };
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = wrapperFor(queryClient);
    const capability = renderHook(() => useLiveTVAvailable(), { wrapper });
    await waitFor(() => expect(capability.result.current.available).toBe(true));
    expect(api.capabilityReads).toBe(1);

    // Turned off while the events socket was down: no event said so.
    api.capabilities = { state: "disabled", allowed: true };
    api.guideError = v2Problem(409, "capability_disabled", "TV channels are turned off.");
    renderHook(() => useGuideBlock(), { wrapper });

    await waitFor(() => expect(capability.result.current.available).toBe(false));
    expect(api.capabilityReads).toBe(2);
    api.capabilities = null;
  });
});

describe("useLiveTVAvailable", () => {
  afterEach(() => {
    api.capabilities = null;
  });

  function render() {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return renderHook(() => useLiveTVAvailable(), { wrapper: wrapperFor(queryClient) });
  }
  const document = (patch: Partial<TVCapabilities>): TVCapabilities => ({
    revision: "r",
    state: "available",
    allowed: true,
    supported_modes: ["scheduled"],
    live_hevc: false,
    live_quick_start: false,
    live_stall_reports: false,
    timeshift_window_seconds: 0,
    home_rows: false,
    ...patch,
  });

  it("says the profile may have On Now rows only as the server says, and only with live TV", async () => {
    api.capabilities = document({});
    const none = render();
    await waitFor(() => expect(none.result.current.isPending).toBe(false));
    expect(none.result.current.homeRows).toBe(false);

    api.capabilities = document({ home_rows: true });
    const some = render();
    await waitFor(() => expect(some.result.current.isPending).toBe(false));
    expect(some.result.current.homeRows).toBe(true);

    api.capabilities = document({ home_rows: true, allowed: false });
    const notAllowed = render();
    await waitFor(() => expect(notAllowed.result.current.isPending).toBe(false));
    expect(notAllowed.result.current.homeRows).toBe(false);
  });

  it("is true only when TV channels are on and the profile may use them", async () => {
    api.capabilities = document({});
    const on = render();
    await waitFor(() => expect(on.result.current.isPending).toBe(false));
    expect(on.result.current.available).toBe(true);

    // A child profile that was granted no collection.
    api.capabilities = document({ allowed: false });
    const notAllowed = render();
    await waitFor(() => expect(notAllowed.result.current.isPending).toBe(false));
    expect(notAllowed.result.current.available).toBe(false);

    api.capabilities = document({ state: "disabled" });
    const off = render();
    await waitFor(() => expect(off.result.current.isPending).toBe(false));
    expect(off.result.current.available).toBe(false);
  });

  it("is false while the capability is still unknown", () => {
    api.capabilities = document({});
    expect(render().result.current.available).toBe(false);
  });
});

describe("a block of the guide", () => {
  it("reads the rows of its block and no further, however long the lineup", async () => {
    // A lineup served one channel a page, far longer than a block.
    api.guidePages = 120;
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const guide = renderHook(() => useGuideBlock(), { wrapper: wrapperFor(queryClient) });

    await waitFor(() => expect(guide.result.current.data?.rows).toHaveLength(50));
    // The pages the response limits cut short are continued for the block's rows only.
    expect(api.guideQueries).toHaveLength(50);
    expect(guide.result.current.data?.rows.at(-1)?.channel.id).toBe("ch-50");
  });

  it("keeps no part as the block when the rest of it could not be read", async () => {
    api.guidePages = 3;
    api.guideLaterFails = true;
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const guide = renderHook(() => useGuideBlock(), { wrapper: wrapperFor(queryClient) });
    // The read is tried again a few times before it is given up.
    await waitFor(() => expect(guide.result.current.isError).toBe(true), { timeout: 15_000 });
    expect(guide.result.current.data).toBeUndefined();
  }, 20_000);
});

describe("room made for a block's rows", () => {
  it("is given back when the block's read was stopped before its rows landed", async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    let open!: () => void;
    api.guideGate = new Promise<void>((resolve) => {
      open = resolve;
    });
    void queryClient.prefetchQuery(
      tvGuideBlockQuery(queryClient, PROFILE, { ...BLOCK, revision: "?" }),
    );
    await waitFor(() => expect(api.guideReads).toHaveLength(1));
    // Read ahead and left behind: stopped while its answer is on its way.
    await queryClient.cancelQueries({ queryKey: GUIDE });
    api.guideGate = null;
    open();
    await act(() => new Promise((resolve) => setTimeout(resolve, 20)));

    expect(guideBlockReads(queryClient).landing.size).toBe(0);
  });

  it("is forgotten with the cache on sign-out or a profile switch", () => {
    const queryClient = new QueryClient();
    guideBlockReads(queryClient).landing.set("left", "profile-1");
    guideBlockReads(queryClient).used.set("left", 1);
    forgetTVState(queryClient);
    expect(guideBlockReads(queryClient).landing.size).toBe(0);
    expect(guideBlockReads(queryClient).used.size).toBe(0);
  });
});

describe("On Now", () => {
  const ids = (items: { channel: { id: string } }[] | undefined) =>
    items?.map((item) => item.channel.id);

  function renderOnNow(queryClient = new QueryClient(), blocks: number[] = [0]) {
    return renderHook(() => useTVOnNowBlocks({}, blocks), { wrapper: wrapperFor(queryClient) });
  }

  it("reads the blocks asked for, each opened at its place", async () => {
    const { result } = renderOnNow(undefined, [0, 1]);

    await waitFor(() => expect(ids(result.current.items)).toEqual(["first-1", "first-2"]));
    expect(api.onNowCursors).toEqual(["", ""]);
  });

  it("reads them again on tv.guide_changed, and keeps what is on screen meanwhile", async () => {
    const queryClient = new QueryClient();
    const { result } = renderOnNow(queryClient);
    await waitFor(() => expect(result.current.items).toHaveLength(1));

    act(() => applyTVFrame(queryClient, PROFILE, "event", event("tv.guide_changed", "rev-1")));

    // Nothing leaves the screen while the answer is on its way.
    expect(ids(result.current.items)).toEqual(["first-1"]);
    await waitFor(() => expect(ids(result.current.items)).toEqual(["first-2"]));
    expect(api.onNowCursors).toEqual(["", ""]);
  });

  it("reads them again when a collection change moved the lineup revision", async () => {
    const queryClient = new QueryClient();
    const { result } = renderOnNow(queryClient);
    await waitFor(() => expect(result.current.items).toHaveLength(1));
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });

    // The same revision is no news; a new one is.
    act(() =>
      applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-1")),
    );
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(api.onNowCursors).toHaveLength(1);

    api.revision = "rev-2";
    act(() =>
      applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2")),
    );
    await waitFor(() => expect(ids(result.current.items)).toEqual(["first-2"]));
  });

  /** On Now served by block: `b<block>@<lineup>`, block 0 held while `holdFirst` is set. */
  function onNowByBlock() {
    const held = {
      first: null as Promise<void> | null,
      failFirst: false,
      failSecond: false,
      /** The server cuts each block's page after one channel (its size limit). */
      cut: false,
      /** The blocks read, by offset, in order; a page read by cursor as `c<block>`. */
      reads: [] as string[],
      /** Held back until a test lets it through: every page read by cursor. */
      cursorGate: null as Promise<void> | null,
    };
    api.onNowPage = async (query: TVOnNowPageQuery): Promise<TVOnNowPage> => {
      const revision = api.revision;
      const cursor = query.cursor;
      const block = cursor ? Number(cursor.slice(1)) : (query.offset ?? 0) / 50;
      held.reads.push(cursor ?? String(query.offset ?? 0));
      if (block === 0 && !cursor) await held.first;
      if (cursor) await held.cursorGate;
      if (block === 0 && held.failFirst) throw new Error("offline");
      if (block === 1 && held.failSecond) throw new Error("offline");
      const one = (id: string) => ({
        channel: {
          id,
          name: "",
          mode: "scheduled" as const,
          tags: [],
          favorite: false,
          listed: true,
        },
        reason: "no_program" as const,
      });
      const more = held.cut && !cursor;
      return {
        lineup_revision: revision,
        server_time: new Date().toISOString(),
        timezone: "UTC",
        utc_offsets: [{ from: new Date().toISOString(), utc_offset_seconds: 0 }],
        items: [one(cursor ? `b${block}+@${revision}` : `b${block}@${revision}`)],
        page: more ? { has_more: true, next_cursor: `c${block}` } : { has_more: false },
        position: { offset: block * 50, total: 150 },
      };
    };
    return held;
  }

  it("keeps the blocks of the lineup before, whole, until as many of the new one are in", async () => {
    const held = onNowByBlock();
    const queryClient = new QueryClient();
    applyTVFrame(queryClient, PROFILE, "snapshot", { data: { lineup_revision: "rev-1" } });
    const { result } = renderOnNow(queryClient, [0, 1]);
    await waitFor(() => expect(ids(result.current.items)).toEqual(["b0@rev-1", "b1@rev-1"]));

    // The lineup moves; block 0's read again is slow, block 1's comes in first.
    let release!: () => void;
    held.first = new Promise<void>((resolve) => {
      release = resolve;
    });
    api.revision = "rev-2";
    act(() =>
      applyTVFrame(queryClient, PROFILE, "event", event("tv.collections_changed", "rev-2")),
    );
    await waitFor(() =>
      expect(
        queryClient
          .getQueryCache()
          .findAll({ queryKey: tvKeys.onNows(PROFILE) })
          .some((query) => String(JSON.stringify(query.state.data)).includes("b1@rev-2")),
      ).toBe(true),
    );
    // Never two lineups side by side, and the list does not shrink under the viewer.
    expect(ids(result.current.items)).toEqual(["b0@rev-1", "b1@rev-1"]);

    release();
    await waitFor(() => expect(ids(result.current.items)).toEqual(["b0@rev-2", "b1@rev-2"]));
  });

  it("gives what each block read holds past one that failed, and says which failed", async () => {
    const held = onNowByBlock();
    held.failSecond = true;
    const queryClient = new QueryClient();
    const { result } = renderOnNow(queryClient, [0, 1, 2]);
    await waitFor(() => expect(ids(result.current.readItems)).toEqual(["b0@rev-1", "b2@rev-1"]));
    // The list's own run stops at the block not in.
    expect(ids(result.current.items)).toEqual(["b0@rev-1"]);
    await waitFor(() => expect(result.current.failedBlock).toBe(1), { timeout: 8_000 });

    // Asked again: that block alone, once.
    held.failSecond = false;
    const before = held.reads.length;
    act(() => result.current.retryFailed());
    await waitFor(() =>
      expect(ids(result.current.items)).toEqual(["b0@rev-1", "b1@rev-1", "b2@rev-1"]),
    );
    expect(held.reads.slice(before)).toEqual(["50"]);
  }, 12_000);

  it("is the list's failure when its first block fails, whatever a later one holds", async () => {
    const held = onNowByBlock();
    held.failFirst = true;
    const queryClient = new QueryClient();
    const { result } = renderOnNow(queryClient, [0, 1]);
    await waitFor(() => expect(result.current.isError).toBe(true), { timeout: 8_000 });
    expect(ids(result.current.readItems)).toEqual(["b1@rev-1"]);
    // Nothing to show is not an empty list.
    expect(result.current.items).toBeUndefined();
  }, 12_000);

  it("reads again only the blocks it is asked to", async () => {
    const held = onNowByBlock();
    const queryClient = new QueryClient();
    const { result } = renderOnNow(queryClient, [0, 1, 2]);
    await waitFor(() => expect(result.current.items).toHaveLength(3));
    const before = held.reads.length;

    act(() => result.current.refreshBlocks([1]));
    await waitFor(() => expect(held.reads.length).toBe(before + 1));
    await act(() => new Promise((resolve) => setTimeout(resolve, 30)));
    expect(held.reads.slice(before)).toEqual(["50"]);
    // Which block each channel came from, for the view to say which are on screen.
    expect(result.current.blockOf.get("b2@rev-1")).toBe(2);
  });

  it("takes the server's clock from the block's first page, not when its last arrived", async () => {
    const held = onNowByBlock();
    held.cut = true;
    let rest!: () => void;
    held.cursorGate = new Promise<void>((resolve) => {
      rest = resolve;
    });
    const queryClient = new QueryClient();
    const { result } = renderOnNow(queryClient, [0]);
    await waitFor(() => expect(held.reads).toEqual(["0", "c0"]));
    // The rest of the block comes two seconds later; the server's clock and this one agree.
    await act(() => new Promise((resolve) => setTimeout(resolve, 2_000)));
    act(() => rest());
    await waitFor(() => expect(result.current.items).toHaveLength(2));
    expect(Math.abs(serverClockOffsetMs())).toBeLessThan(500);
  });

  it("reads the rest of a block by its cursor when the server cut the page short", async () => {
    const held = onNowByBlock();
    held.cut = true;
    const queryClient = new QueryClient();
    const { result } = renderOnNow(queryClient, [0]);
    await waitFor(() => expect(ids(result.current.items)).toEqual(["b0@rev-1", "b0+@rev-1"]));
    expect(held.reads).toEqual(["0", "c0"]);
  });
});
