import { v2Problem } from "@/api/v2/problems.test-support";
import { setGuideColumnWidth } from "@/lib/tv/guideColumn";
import { rememberGuideView } from "@/lib/tv/guideView";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactElement } from "react";
import { MemoryRouter } from "react-router";
import {
  RealtimeConnectionStateContext,
  type RealtimeConnectionState,
} from "@/components/realtimeEventsContext";
import { expect, vi } from "vitest";
import type {
  TVChannel,
  TVGuidePage,
  TVGuidePageQuery,
  TVOnNowItem,
  TVOnNowPage,
  TVOnNowPageQuery,
  TVProgramSummary,
} from "@/api/v2/tv";

// jsdom has no carousel layout. Keep the real shelf queries and card actions.
vi.mock("embla-carousel-react", () => ({ default: () => [vi.fn(), undefined] }));

/** A collection as the fake holds it: its channels, and whether it follows a source's group. */
type FakeCollection = {
  id: string;
  name: string;
  channel_ids: string[];
  hidden: boolean;
  linked?: boolean;
};

/**
 * The harness of the Live TV page's tests: the server it talks to and the app
 * around it. A test file mocks each module with the factory exported here,
 * imported inside its `vi.mock` call (the calls are hoisted above the file's
 * own imports), and resets the state before each test. Nothing here imports
 * the page or a module the tests mock.
 */

export const MINUTE = 60_000;
export const HOUR = 60 * MINUTE;
export const iso = (ms: number) => new Date(ms).toISOString();

// ---------------------------------------------------------------------------
// The server and the app around the page
// ---------------------------------------------------------------------------

export const server = {
  /** The state of the events socket the page is given. */
  connection: "live" as RealtimeConnectionState,
  /** The pages On Now answers, first page first. */
  onNow: [] as unknown[][],
  onNowQueries: [] as unknown[],
  /** The rows the grid was asked to bring on screen, by index. */
  scrolledToRows: [] as number[],
  /** Held open to keep an On Now read from answering. */
  onNowGate: null as Promise<void> | null,
  /** Holds one list read back, by its query: null lets it through. */
  onNowHold: null as null | ((query: TVOnNowPageQuery) => Promise<void> | null),
  /** Fails one list read, by its query: what it fails with, or null. */
  onNowFail: null as null | ((query: TVOnNowPageQuery) => unknown),
  /** Holds back every channel's own On Now read. */
  channelGate: null as Promise<void> | null,
  /** What every channel's own On Now read fails with, when set. */
  channelError: null as unknown,
  /** Thrown by the next On Now reads while set. */
  onNowError: null as unknown,
  /** The profile's collections. */
  collections: [] as unknown[],
  /** The channel this device watched last. */
  lastChannel: null as string | null,
  /** The setting is still being read: it says the default meanwhile. */
  lastChannelPending: false,
  /** How many channels the channel list says it holds, when the test says; else those it lists. */
  channelTotal: null as number | null,
  /** What the channel list answers a read opened around a channel, when the test says. */
  channelsAround: null as null | ((channelId: string) => unknown),
  /** Channels of the lineup past the ones On Now lists a page of: a search finds them, a plain read does not. */
  beyond: [] as TVOnNowItem[],
  /** The lineup's groups, as the server lists them, and how often they were read. */
  groups: [] as { name: string; channel_count: number }[],
  groupReads: 0,
  /** Every channel-list read asked for. */
  listQueries: [] as { group?: string }[],
  /** Programs the server's search finds by their title, by channel: what `matched` says of it. */
  found: new Map<string, TVSearchMatch>(),
  lineupRevision: "rev",
  searchRevision: undefined as string | undefined,
  searchPartial: false,
  /** The profile the page is opened as. */
  profileId: "profile-1",
  /** Whether the profile may watch TV channels at all. */
  allowed: true,
  personal: false,
  visibility: false,
  /** What one channel's own On Now read answers; a lineup's item for the channel otherwise. */
  channelOnNow: new Map<string, () => TVOnNowItem>(),
  /** Every one-channel On Now read asked for. */
  channelQueries: [] as TVOnNowPageQuery[],
  /** The page's query client, for a test that delivers an event to it. */
  queryClient: null as QueryClient | null,
  /** What a tune answers, by channel id. */
  tunes: new Map<string, unknown>(),
  tuneCalls: [] as string[],
  /** What one programme's own read answers, by id, and every such read asked for. */
  programs: new Map<string, unknown>(),
  programReads: [] as string[],
  guideQueries: [] as unknown[],
  guide: null as unknown,
  setFavorite: vi.fn(),
  setHidden: vi.fn(),
  toastSuccess: vi.fn(),
  toastError: vi.fn(),
};

export const sonnerMock = () => ({
  toast: { success: server.toastSuccess, error: server.toastError, dismiss: vi.fn() },
});
/** The server's channel search: every word in the channel's name, or at the start of its number. */
function channelFound(channel: TVChannel, q: string | undefined): boolean {
  const words = (q ?? "").toLowerCase().split(/\s+/).filter(Boolean);
  return words.every(
    (word) => channel.name.toLowerCase().includes(word) || (channel.number ?? "").startsWith(word),
  );
}

type TVSearchMatch = NonNullable<TVChannel["matched"]>;
/** What a search found a channel by: its name first, else a program of `server.found`. */
function matchOf(channel: TVChannel, q: string | undefined): TVSearchMatch | undefined {
  if (channelFound(channel, q)) return { by: "channel" };
  const match = server.found.get(channel.id);
  const words = (q ?? "").toLowerCase().split(/\s+/).filter(Boolean);
  const title = match?.program_title?.toLowerCase() ?? "";
  // As the server answers: a program that has ended is never found.
  const over = Date.parse(match?.program_end_at ?? "") <= Date.now();
  return match && !over && words.every((word) => title.includes(word)) ? match : undefined;
}
/** The items a search keeps, each channel saying what it was found by. */
const matching = <T extends { channel: TVChannel }>(items: readonly T[], q: string): T[] =>
  items.flatMap((item) => {
    const matched = matchOf(item.channel, q);
    return matched ? [{ ...item, channel: { ...item.channel, matched } }] : [];
  });

export const tvApiMock = async (importOriginal: () => Promise<unknown>) => ({
  ...((await importOriginal()) as typeof import("@/api/v2/tv")),
  readTVCapabilities: async () => ({
    revision: "r",
    state: "available",
    allowed: server.allowed,
    ...(server.visibility ? { channel_visibility: true, show_server_channels: false } : {}),
    ...(server.personal
      ? {
          channel_visibility: true,
          show_server_channels: true,
          personal_channels: { can_read: true, can_create: true },
        }
      : {}),
    supported_modes: ["scheduled"],
    timeshift_window_seconds: 0,
  }),
  // As the server answers: a collection's channels counted, and listed
  // unless it follows a source's group (linked); and how many listed
  // channels no collection holds.
  readTVCollections: async () => {
    const collections = server.collections as FakeCollection[];
    const inOne = new Set(collections.flatMap((collection) => collection.channel_ids));
    const listed = [...(server.onNow as TVOnNowItem[][]).flat(), ...server.beyond];
    return {
      items: collections.map(({ linked, ...collection }) => ({
        ...collection,
        channel_ids: linked ? [] : collection.channel_ids,
        channel_count: collection.channel_ids.length,
      })),
      uncollected_count: listed.filter((item) => !inOne.has(item.channel.id)).length,
      lineup_revision: server.lineupRevision,
    };
  },
  readTVChannels: async (
    query: { group?: string; favorites_only?: boolean; q?: string; around?: string } = {},
  ) => {
    server.listQueries.push(query);
    if (query.around && server.channelsAround) return server.channelsAround(query.around);
    const items = (server.onNow as TVOnNowItem[][])
      .flat()
      .map((item) => item.channel)
      // As the server matches a group: by its name, to the letter.
      .filter((item) => !query.group || item.group === query.group)
      .filter((item) => !query.favorites_only || item.favorite)
      .filter((item) => channelFound(item, query.q));
    // The list's length, as the server says it with every page.
    const plain = !query.group && !query.favorites_only && !query.q;
    return {
      items,
      lineup_revision: server.lineupRevision,
      position: { offset: 0, total: plain ? (server.channelTotal ?? items.length) : items.length },
    };
  },
  readTVGroups: async () => {
    server.groupReads += 1;
    return {
      items: server.groups,
      page: { has_more: false },
      lineup_revision: server.lineupRevision,
    };
  },
  readTVOnNowPage: async (query: TVOnNowPageQuery): Promise<TVOnNowPage> => {
    // One channel's own read: its item with what follows, listed or not.
    if (query.channel_id) {
      server.channelQueries.push(query);
      await server.channelGate;
      if (server.channelError) throw server.channelError;
      const own = server.channelOnNow.get(query.channel_id);
      const item =
        own?.() ??
        (server.onNow as TVOnNowItem[][])
          .flat()
          .find((entry) => entry.channel.id === query.channel_id);
      if (!item) throw new Error(`no On Now for ${query.channel_id}`);
      return {
        items: [{ ...item, ...(item.upcoming || !item.next ? {} : { upcoming: [item.next] }) }],
        page: { has_more: false },
        lineup_revision: server.lineupRevision,
        server_time: iso(Date.now()),
        timezone: "UTC",
        utc_offsets: [{ from: iso(Date.now()), utc_offset_seconds: 0 }],
      };
    }
    server.onNowQueries.push(query);
    await server.onNowGate;
    await server.onNowHold?.(query);
    // A collection the profile is not shown is not found, as the server answers.
    if (
      query.collection_id &&
      !(server.collections as { id: string }[]).some((c) => c.id === query.collection_id)
    )
      throw v2Problem(404, "not_found", "TV collection not found.");
    if (server.onNowError) throw server.onNowError;
    const failure = server.onNowFail?.(query);
    if (failure) throw failure;
    const index = query.cursor ? Number(query.cursor) : 0;
    const pages = server.onNow as TVOnNowItem[][];
    const group = query.group;
    // A search with a program index also considers the title on air.
    const words = (query.q ?? "").toLowerCase().split(/\s+/).filter(Boolean);
    const found = (item: TVOnNowItem) =>
      matchOf(item.channel, query.q) !== undefined ||
      (server.searchRevision &&
        !server.searchPartial &&
        words.every((word) => item.now?.program.title.toLowerCase().includes(word)));
    const keep = (item: TVOnNowItem) =>
      // A group keeps its own channels, as the server's filter does; one no channel is in keeps none.
      (!group || item.channel.group === group) &&
      (!query.program_kind || item.now?.program.kind === query.program_kind) &&
      // With a group, the favorites among its channels: the channels in both.
      (!group || !query.favorites_only || item.channel.favorite) &&
      found(item);
    const answer = (items: TVOnNowItem[], offset: number, total: number, more?: string) => ({
      items: items.map((item) => {
        const matched = query.q ? matchOf(item.channel, query.q) : undefined;
        return matched ? { ...item, channel: { ...item.channel, matched } } : item;
      }),
      ...(query.q
        ? { search_revision: server.searchRevision, search_partial: server.searchPartial }
        : {}),
      position: { offset, total },
      page: more ? { has_more: true, next_cursor: more } : { has_more: false },
      lineup_revision: server.lineupRevision,
      server_time: iso(Date.now()),
      timezone: "UTC",
      utc_offsets: [{ from: iso(Date.now()), utc_offset_seconds: 0 }],
    });
    // A cursor this fake gave for a page opened at an offset goes on from its end.
    const fromCursor = query.cursor?.startsWith("o") ? Number(query.cursor.slice(1)) : undefined;
    if (query.cursor !== undefined && fromCursor === undefined) {
      // A cursor goes on from its page, as before; a search ends with its first.
      const listed = words.length > 0 ? [] : pages[index];
      const more = words.length === 0 && index + 1 < pages.length ? String(index + 1) : undefined;
      return answer(
        (listed ?? []).filter(keep),
        0,
        pages.flat().length + server.beyond.length,
        more,
      );
    }
    // A page opened at an offset, of every channel the server lists: the
    // channels past the first pages (beyond) included. Favorites and a
    // collection narrow it as the server does.
    const collections = server.collections as FakeCollection[];
    const shelf = query.collection_id
      ? collections.find((collection) => collection.id === query.collection_id)
      : undefined;
    const inOne = new Set(collections.flatMap((collection) => collection.channel_ids));
    const list = [...pages.flat(), ...server.beyond]
      .filter(keep)
      .filter((item) => group || !query.favorites_only || item.channel.favorite)
      .filter((item) => !shelf || shelf.channel_ids.includes(item.channel.id))
      .filter((item) => !query.uncollected || !inOne.has(item.channel.id));
    const offset = fromCursor ?? query.offset ?? 0;
    const end = Math.min(list.length, offset + query.limit);
    return answer(
      list.slice(offset, end),
      offset,
      list.length,
      end < list.length ? `o${end}` : undefined,
    );
  },
  readTVGuidePage: async (query: TVGuidePageQuery): Promise<TVGuidePage> => {
    server.guideQueries.push(query);
    // A fixture can answer later (a promise): the search filters what it answers.
    const page = await (
      server.guide as (query: TVGuidePageQuery) => TVGuidePage | Promise<TVGuidePage>
    )(query);
    // A search is the server's: it keeps the channels it finds, whatever the guide is.
    return query.q ? { ...page, items: matching(page.items, query.q) } : page;
  },
  tuneTVChannel: async (channelId: string) => {
    server.tuneCalls.push(channelId);
    const answer = server.tunes.get(channelId);
    if (!answer) throw new Error(`no tune answer for ${channelId}`);
    return answer;
  },
  readTVProgram: async (programId: string) => {
    server.programReads.push(programId);
    const program = server.programs.get(programId);
    if (!program) throw new Error(`no program ${programId}`);
    return program;
  },
  setTVFavorite: server.setFavorite,
  setTVCollectionHidden: server.setHidden,
});
/** Tells the pages drawn that the setting of the channel watched last changed. */
const settingListeners = new Set<() => void>();
export function setLastChannel(value: string | null, pending = false) {
  server.lastChannel = value;
  server.lastChannelPending = pending;
  for (const listener of settingListeners) listener();
}
export const settingValuesMock = async () => {
  const { useSyncExternalStore } = await import("react");
  const subscribe = (listener: () => void) => {
    settingListeners.add(listener);
    return () => void settingListeners.delete(listener);
  };
  return {
    useSettingValue: () => {
      const value = useSyncExternalStore(subscribe, () => server.lastChannel);
      const isPending = useSyncExternalStore(subscribe, () => server.lastChannelPending);
      return { value, source: "default", isPending };
    },
  };
};
export const currentProfileMock = () => ({
  useCurrentProfile: () => ({ profile: { id: server.profileId } }),
});
export const tvTimeZoneMock = () => ({
  useTVTimeZone: () => ({ timeZone: "UTC", chosen: null }),
});
export const collectionsDialogMock = () => ({ CollectionsDialog: () => null });
export const timeZoneDialogMock = () => ({ TimeZoneDialog: () => null });
// Every row is rendered: jsdom gives the grid's scroller no height to window against.
export const virtualMock = async () => ({
  ...(await vi.importActual<typeof import("@tanstack/react-virtual")>("@tanstack/react-virtual")),
  defaultRangeExtractor: (range: { startIndex: number; endIndex: number }) =>
    Array.from({ length: range.endIndex - range.startIndex + 1 }, (_, i) => range.startIndex + i),
  useVirtualizer: ({ count }: { count: number }) => ({
    getVirtualItems: () =>
      Array.from({ length: count }, (_, index) => ({ index, key: index, start: index * 64 })),
    getTotalSize: () => count * 64,
    scrollToIndex: (index: number) => void server.scrolledToRows.push(index),
  }),
});

// ---------------------------------------------------------------------------

export function channel(id: string, name: string, number: string, extra: Partial<TVChannel> = {}) {
  return {
    id,
    name,
    number,
    mode: "scheduled" as const,
    tags: [],
    favorite: false,
    listed: true,
    ...extra,
  };
}

export function slot(
  title: string,
  startMs: number,
  endMs: number,
  summary?: Partial<TVProgramSummary>,
): NonNullable<TVOnNowItem["now"]> {
  const mediaItemId = `item-${title}`;
  return {
    program: {
      id: `${title}@${startMs}`,
      channel_id: "ch",
      title,
      media_item_id: mediaItemId,
      start_at: iso(startMs),
      end_at: iso(endMs),
      categories: [],
      is_live: false,
      is_new: false,
    },
    ...(summary
      ? {
          summary: {
            media_item_id: mediaItemId,
            type: "movie" as const,
            title,
            genres: [],
            ...summary,
          },
        }
      : {}),
  };
}

/** A drama half an hour into an hour-long episode, a film channel, and one with nothing on. */
export function lineup(now = Date.now()): TVOnNowItem[] {
  return [
    {
      channel: channel("ch-1", "Cinema One", "1", { color: "indigo" }),
      now: slot("The Glass Horizon", now - 45 * MINUTE, now + 80 * MINUTE, {
        runtime: 125,
        content_rating: "PG-13",
        genres: ["Science Fiction", "Thriller"],
        overview: "An orbital weather array records echoes from the future.",
      }),
      next: slot("Velvet Meridian", now + 80 * MINUTE, now + 185 * MINUTE),
    },
    {
      channel: channel("ch-2", "Prestige Drama", "2"),
      now: slot("Harbor of Salt", now - 30 * MINUTE, now + 30 * MINUTE, {
        type: "episode",
        title: "The Lighthouse",
        series_title: "Harbor of Salt",
        season_number: 2,
        episode_number: 6,
        content_rating: "TV-MA",
      }),
    },
    { channel: channel("ch-3", "Quiet Signal", "3"), reason: "no_program" },
  ];
}

/** The page under test, inside the providers it needs. */
export function renderLiveTV(page: ReactElement, entry = "/live") {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  server.queryClient = queryClient;
  return render(
    // The events socket is up, as in the app, unless a test says otherwise.
    <RealtimeConnectionStateContext.Provider value={server.connection}>
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={[entry]}>{page}</MemoryRouter>
      </QueryClientProvider>
    </RealtimeConnectionStateContext.Provider>,
  );
}

export const card = async (heading: string) =>
  (await screen.findByRole("article", { name: heading })) as HTMLElement;

export function resetLiveTVHarness() {
  localStorage.clear();
  // Most of these tests are about On Now: their profiles picked it. One about
  // the view a new profile opens in clears this.
  for (const profile of ["profile-1", "profile-2"]) rememberGuideView(profile, "on-now");
  // The channel column these tests' arithmetic was written for.
  setGuideColumnWidth(208);
  server.onNow = [lineup()];
  server.onNowQueries = [];
  server.scrolledToRows = [];
  server.onNowGate = null;
  server.onNowHold = null;
  server.onNowFail = null;
  server.channelGate = null;
  server.channelError = null;
  server.onNowError = null;
  server.collections = [{ id: "col-1", name: "Movies", channel_ids: ["ch-1"], hidden: false }];
  server.lastChannel = null;
  server.lastChannelPending = false;
  server.channelsAround = null;
  server.channelTotal = null;
  server.connection = "live";
  server.allowed = true;
  server.personal = false;
  server.visibility = false;
  server.tunes = new Map();
  server.profileId = "profile-1";
  server.beyond = [];
  server.groups = [];
  server.groupReads = 0;
  server.listQueries = [];
  server.found.clear();
  server.lineupRevision = "rev";
  server.searchRevision = undefined;
  server.searchPartial = false;
  server.programs = new Map();
  server.programReads = [];
  server.tuneCalls = [];
  server.channelOnNow = new Map();
  server.channelQueries = [];
  server.guideQueries = [];
  server.guide = () => {
    throw new Error("no guide in this test");
  };
  server.setFavorite.mockReset().mockResolvedValue(undefined);
  server.setHidden.mockReset().mockResolvedValue(undefined);
  server.toastSuccess.mockReset();
  server.toastError.mockReset();
}

export function cleanupLiveTVHarness() {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
}

/** The collection or group the one control for both says is in use, by its name; null when none is. */
export const inUse = () =>
  screen.queryByTestId("group-chip")?.querySelector("span")?.textContent ?? null;

/**
 * Picks a collection or a group as a viewer does: opens the one control for
 * both, presses the entry, and waits for the list to close.
 */
export async function pickInControl(name: RegExp | string) {
  const control = await waitFor(() => {
    const found = document.querySelector<HTMLElement>("[data-groups-control]");
    if (!found) throw new Error("the page has no control for collections and groups");
    return found;
  });
  fireEvent.click(control);
  const list = await screen.findByRole("listbox", { name: /^Collections( and groups)?$/ });
  fireEvent.click(within(list).getByRole("option", { name }));
  await waitFor(() =>
    expect(screen.queryByRole("listbox", { name: /^Collections( and groups)?$/ })).toBeNull(),
  );
}
