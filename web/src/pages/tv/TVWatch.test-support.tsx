import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, waitFor } from "@testing-library/react";
import { useCallback, useEffect, useState, type ReactNode } from "react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router";
import { expect, vi, type Mock } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { V2ProblemError } from "@/api/v2/request";
import type { TVChannel, TVGuidePageQuery, TVTune } from "@/api/v2/tv";
import { listServer } from "@/lib/tv/listServer.test-support";
import { PlayerConfigProvider, type PlayerConfig } from "@/player/context/PlayerConfigContext";
import type { PlayerPlaybackTransport, WatchPageProps } from "@/player/types";

/**
 * The harness of the watch page's tests: the server it talks to, the app
 * around it, and the player it mounts. A test file mocks each module with the
 * factory exported here, imported inside its `vi.mock` call (the calls are
 * hoisted above the file's own imports), and resets the state before each test.
 * Nothing here imports the page or a module the tests mock.
 */

export const MINUTE = 60_000;
export const iso = (ms: number) => new Date(ms).toISOString();

// ---------------------------------------------------------------------------
// The server and the app around the page
// ---------------------------------------------------------------------------

export const server = {
  /** The viewer's tv.on_screen_logos. */
  /** The viewer's choice; undefined when it could not be read. */
  logosOnScreen: true as boolean | undefined,
  capabilities: { state: "available", allowed: true } as {
    state: string;
    allowed: boolean;
    live_hevc?: boolean;
    channel_visibility?: boolean;
    personal_channels?: { can_read: boolean };
  },
  channels: [] as unknown[],
  /** What each channel's tune answers, in order; the last answer repeats. */
  tunes: new Map<string, Array<() => unknown>>(),
  tuneCalls: [] as string[],
  channelReads: 0,
  /** Every channel-list request, as it was asked. */
  listQueries: [] as Record<string, unknown>[],
  /** Catalog items whose read has not answered yet. */
  itemsLoading: new Set<string>(),
  /** The channel list cannot be read. */
  channelsFail: false,
  /** Channels the profile hid from its lists: read by id only. */
  unlisted: new Map<string, unknown>(),
  /** Every guide page asked for. */
  guideQueries: [] as unknown[],
  /** Every On Now page asked for. */
  onNowQueries: [] as unknown[],
  /** The profile's collections. */
  collections: [] as unknown[],
  setFavorite: vi.fn(),
  toastError: vi.fn(),
  /** False for a server from before the guide read one channel. */
  channelGuide: true,
  /** What follows on a channel, by channel id, as its guide row shows it. */
  nextOn: new Map<string, string>(),
  /** A channel's whole guide row, in place of the two programs above. */
  guideCells: new Map<string, (query: TVGuidePageQuery) => unknown[]>(),
  /** What On Now names as next on a channel, by channel id. */
  onNowNext: new Map<string, string>(),
  /** Every one-channel On Now read asked for. */
  channelQueries: [] as unknown[],
  /** The programs a channel's own On Now read lists after the one on air. */
  upcoming: new Map<
    string,
    () => { title: string; startMs: number; endMs: number; year?: number }[]
  >(),
  /** The program a channel's own On Now read names as on air, with its year. */
  channelNow: new Map<string, { id: string; title: string; year?: number }>(),
  /** What a guide read answers as its programs' summaries, by catalog item. */
  guideSummaries: {} as Record<string, unknown>,
  /** The year On Now gives the program on a channel, in its summary. */
  onNowYears: new Map<string, number>(),
  /** When that program runs, where a test says: 45 minutes from the read otherwise. */
  onNowNextAt: new Map<string, { startMs: number; endMs: number }>(),
  /** What the next catalog item reads reject with, in order. */
  itemFailures: [] as unknown[],
  /** The versions every catalog item has. */
  versions: [] as unknown[],
  preload: vi.fn(),
  queryClient: undefined as QueryClient | undefined,
  lastChannel: null as string | null,
  rememberChannel: vi.fn(),
  /** The playback settings as far as they are read: undefined until they are. */
  settings: undefined as object | undefined,
  settingsCapabilities: undefined as object | undefined,
  networkTier: "unmetered" as "unmetered" | "cellular",
  /** The bitrate limit those settings come to. */
  maxBitrateKbps: null as number | null,
  libraryRequest: null as object | null,
  stopLibraryPlayback: vi.fn(),
};

export const sonnerMock = () => ({ toast: { error: server.toastError, success: vi.fn() } });
/** The lineup as the server's lists page, search and count it. */
function lists() {
  const list = listServer(server.channels as TVChannel[]);
  for (const collection of server.collections as { id: string; channel_ids: string[] }[])
    list.collections.set(collection.id, collection.channel_ids);
  return list;
}

export const tvApiMock = async (importOriginal: () => Promise<unknown>) => ({
  ...((await importOriginal()) as typeof import("@/api/v2/tv")),
  readTVCapabilities: async () => ({
    revision: "r",
    supported_modes: ["scheduled"],
    timeshift_window_seconds: 0,
    ...server.capabilities,
  }),
  readTVChannels: async (query: Record<string, unknown> = {}) => {
    // A count of a list (one channel asked for) is not a read of the lineup.
    if (query.limit !== 1) server.channelReads += 1;
    server.listQueries.push(query);
    if (server.channelsFail) throw v2Problem(503, "dependency_unavailable", "Try again.");
    return lists().channelList(query);
  },
  readTVCollections: async () => ({
    // As the server answers: each collection's channels counted.
    items: (server.collections as { channel_ids: string[] }[]).map((collection) => ({
      ...collection,
      channel_count: collection.channel_ids.length,
    })),
    uncollected_count: 0,
    lineup_revision: "rev",
  }),
  readTVChannel: async (channelId: string) => {
    const unlisted = server.unlisted.get(channelId);
    if (!unlisted) throw new Error("not listed");
    return unlisted;
  },
  readTVGuidePage: async (query: TVGuidePageQuery) => {
    server.guideQueries.push(query);
    if (query.channel_id && !server.channelGuide) throw unknownChannelParameter();
    // One row per channel asked for: on now until the middle of the window,
    // then what `nextOn` names.
    const startMs = Date.parse(query.start);
    const endMs = Date.parse(query.end);
    const middle = new Date((startMs + endMs) / 2).toISOString();
    const ids = query.channel_id
      ? [query.channel_id]
      : (server.channels as { id: string }[]).map((entry) => entry.id);
    const cell = (title: string, from: string, to: string) => ({
      start_at: from,
      end_at: to,
      status: "program",
      program: {
        id: `${title}@${from}`,
        channel_id: "ch",
        title,
        start_at: from,
        end_at: to,
        categories: [],
        is_live: false,
        is_new: false,
      },
    });
    return {
      start: query.start,
      end: query.end,
      server_time: new Date().toISOString(),
      timezone: "UTC",
      utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
      lineup_revision: "rev",
      items: ids.map((id) => ({
        channel: (server.channels as { id: string }[]).find((entry) => entry.id === id) ?? {
          id,
          name: id,
          mode: "scheduled",
          tags: [],
          favorite: false,
          listed: false,
        },
        cells: server.guideCells.get(id)?.(query) ?? [
          cell(`Now on ${id}`, query.start, middle),
          cell(server.nextOn.get(id) ?? `Later on ${id}`, middle, query.end),
        ],
      })),
      summaries: server.guideSummaries,
    };
  },
  // Every channel shows `On <id>` now, a quarter of the way through.
  readTVOnNowPage: async (query: { channel_id?: string }) => {
    const now = Date.now();
    // One channel's own read: what is on, and the programs after it.
    if (query.channel_id) {
      const id = query.channel_id;
      server.channelQueries.push(query);
      const entry =
        (server.channels as { id: string }[]).find((candidate) => candidate.id === id) ??
        server.unlisted.get(id);
      if (!entry) throw new Error(`no On Now for ${id}`);
      const slot = (
        title: string,
        startMs: number,
        endMs: number,
        year?: number,
        programId?: string,
      ) => ({
        ...(year === undefined
          ? {}
          : {
              summary: { media_item_id: `item-${title}`, type: "movie", title, genres: [], year },
            }),
        program: {
          media_item_id: `item-${title}`,
          id: programId ?? `${title}@${startMs}`,
          channel_id: id,
          title,
          start_at: new Date(startMs).toISOString(),
          end_at: new Date(endMs).toISOString(),
          categories: [],
          is_live: false,
          is_new: false,
        },
      });
      // A test's own list, else one program well after anything a test tunes.
      const upcoming = server.upcoming.get(id)?.() ?? [
        {
          title: server.nextOn.get(id) ?? `Later on ${id}`,
          startMs: now + 4 * 60 * 60_000,
          endMs: now + 5 * 60 * 60_000,
        },
      ];
      const listed = upcoming.map((next) => slot(next.title, next.startMs, next.endMs, next.year));
      // What is on: a test's own program (the one its tune names), else `On <id>`.
      const on = server.channelNow.get(id);
      return {
        items: [
          {
            channel: entry,
            now: on
              ? slot(on.title, now - 15 * 60_000, now + 45 * 60_000, on.year, on.id)
              : slot(`On ${id}`, now - 15 * 60_000, now + 45 * 60_000),
            ...(listed.length > 0 ? { next: listed[0], upcoming: listed } : {}),
          },
        ],
        page: { has_more: false },
        lineup_revision: "rev",
        server_time: new Date(now).toISOString(),
        timezone: "UTC",
        utc_offsets: [{ from: new Date(now).toISOString(), utc_offset_seconds: 0 }],
      };
    }
    server.onNowQueries.push(query);
    // Which channels, and where in the list: as the server's lists answer.
    const listed = await lists().channelList(query);
    return {
      position: listed.position,
      items: listed.items.map((entry) => ({
        channel: entry,
        now: {
          program: {
            id: `on-${entry.id}`,
            channel_id: entry.id,
            title: `On ${entry.id}`,
            start_at: new Date(now - 15 * 60_000).toISOString(),
            end_at: new Date(now + 45 * 60_000).toISOString(),
            categories: [],
            is_live: false,
            is_new: false,
          },
          ...(server.onNowYears.has(entry.id)
            ? {
                summary: {
                  media_item_id: `on-item-${entry.id}`,
                  type: "movie",
                  title: `On ${entry.id}`,
                  genres: [],
                  year: server.onNowYears.get(entry.id),
                },
              }
            : {}),
        },
        ...(server.onNowNext.has(entry.id)
          ? {
              next: {
                program: {
                  id: `next-${entry.id}`,
                  channel_id: entry.id,
                  title: server.onNowNext.get(entry.id),
                  start_at: new Date(
                    server.onNowNextAt.get(entry.id)?.startMs ?? now + 45 * 60_000,
                  ).toISOString(),
                  end_at: new Date(
                    server.onNowNextAt.get(entry.id)?.endMs ?? now + 50 * 60_000,
                  ).toISOString(),
                  categories: [],
                  is_live: false,
                  is_new: false,
                },
              },
            }
          : {}),
      })),
      page: listed.page,
      lineup_revision: "rev",
      server_time: new Date(now).toISOString(),
      timezone: "UTC",
      utc_offsets: [{ from: new Date(now).toISOString(), utc_offset_seconds: 0 }],
    };
  },
  setTVFavorite: server.setFavorite,
  tuneTVChannel: async (channelId: string) => {
    server.tuneCalls.push(channelId);
    const answers = server.tunes.get(channelId) ?? [];
    const answer = answers.length > 1 ? answers.shift()! : answers[0];
    if (!answer) throw new Error(`no tune answer for ${channelId}`);
    return answer();
  },
});
export const itemsMock = () => {
  // One object per item, as a query's data is.
  const details = new Map<string, { content_id: string; versions: unknown[] }>();
  return {
    fetchWatchDetail: server.preload,
    useWatchDetail: function useWatchDetail(id: string | undefined) {
      const [, setReads] = useState(0);
      const refetch = useCallback(() => {
        server.itemFailures.shift();
        setReads((reads) => reads + 1);
      }, []);
      const error = id && server.itemFailures[0];
      if (error) return { data: undefined, isError: true, error, refetch };
      if (id && server.itemsLoading.has(id)) return { data: undefined, isError: false, refetch };
      if (id && details.get(id)?.versions !== server.versions)
        details.set(id, { content_id: id, versions: server.versions });
      return { data: id ? details.get(id) : undefined, isError: false, refetch };
    },
  };
};
export const settingValuesMock = () => ({
  useSettingValue: (key: string) =>
    key === "tv.last_channel"
      ? { value: server.lastChannel, source: "profile_device", isPending: false }
      : key === "tv.on_screen_logos"
        ? {
            value: server.logosOnScreen ?? true,
            source: "profile",
            isPending: false,
            // A read that failed has the default for a value, and no setting.
            setting:
              server.logosOnScreen === undefined ? undefined : { value: server.logosOnScreen },
          }
        : { value: "UTC", source: "profile", isPending: false },
  useSetSettingValue: () => ({ mutate: server.rememberChannel }),
  useEffectiveSettings: () => ({ data: server.settings }),
  useSettingsCapabilities: () => ({ data: server.settingsCapabilities }),
  settingsCapabilitiesSupportKey: () => false,
});
export const qualityPreferenceMock = () => ({ usePlaybackNetworkTier: () => server.networkTier });
export const seekPreferencesMock = () => ({
  useSeekPreferences: () => ({ skipBack: 10, skipForward: 30 }),
});
export const currentProfileMock = () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
});
export const watchPlaybackMock = () => ({
  useWatchPlaybackController: () => ({
    state: { request: server.libraryRequest },
    stopPlayback: server.stopLibraryPlayback,
  }),
});
const playerConfig: PlayerConfig = {
  apiBaseUrl: "/api/v2",
  getAccessToken: () => "token",
  getProfileId: () => "profile-1",
  getProfileToken: () => null,
  getDeviceHeaders: () => ({}),
};
export const playerConfigMock = () => ({
  PlaybackConfigProvider: ({ children }: { children: ReactNode }) => (
    <PlayerConfigProvider config={playerConfig}>{children}</PlayerConfigProvider>
  ),
});
export const qualitySettingsMock = () => ({
  playbackQualitySettings: () => ({
    qualityPreference: "auto",
    maxBitrateKbps: server.maxBitrateKbps,
  }),
});
export const watchRouteMock = () => ({
  createWatchRouteRequest: (request: object) => request,
  buildWatchPageProps: ({ request }: { request: { contentId: string; fileId: number } }) => ({
    contentId: request.contentId,
    fileId: request.fileId,
    versions: [],
    subtitles: [],
  }),
});

/** What a server from before `channel_id` answers a guide read that sends it. */
function unknownChannelParameter() {
  return new V2ProblemError("getTVGuide", {
    type: "https://siloserver.org/docs/api/v2/problems/validation_failed",
    title: "Validation failed",
    status: 422,
    detail: "unknown query parameter",
    instance: "urn:silo:request:test",
    errors: [
      {
        location: "query.channel_id",
        code: "unknown_parameter",
        detail: "unknown query parameter",
      },
    ],
  });
}

// ---------------------------------------------------------------------------
// The player: every instance the page mounts, and what it was handed
// ---------------------------------------------------------------------------

export interface PlayerInstance {
  props: WatchPageProps;
  mounted: boolean;
  transport: { [K in keyof PlayerPlaybackTransport]: Mock<PlayerPlaybackTransport[K]> };
}
export const players = {
  all: [] as unknown[],
  /** The browser would not start the picture without a press. */
  playBlocked: false,
  onPlay: (() => {}) as () => void,
  controlsVisible: true,
  /** Seconds into the file, as the player tells its overlay. */
  position: 0,
};
export const allPlayers = () => players.all as PlayerInstance[];
export const mountedPlayers = () => allPlayers().filter((player) => player.mounted);

export const watchPageMock = () => ({
  WatchPage: function FakeWatchPage(props: WatchPageProps) {
    // One record per mounted instance; its props stay current.
    useEffect(() => {
      const instance: PlayerInstance = {
        props,
        mounted: true,
        transport: {
          playPause: vi.fn(),
          seekBy: vi.fn(),
          skipBack: vi.fn(),
          skipForward: vi.fn(),
          seekTo: vi.fn(),
          togglePictureInPicture: vi.fn(),
        },
      };
      players.all.push(instance);
      props.onPlaybackTransportReady?.(instance.transport);
      return () => {
        instance.mounted = false;
      };
      // eslint-disable-next-line react-hooks/exhaustive-deps -- once per mounted instance
    }, []);
    useEffect(() => {
      const instance = (players.all as PlayerInstance[]).filter((player) => player.mounted).at(-1);
      if (instance) instance.props = props;
    });
    return (
      <div data-testid="player" data-play={props.playbackRequestKey}>
        {props.live?.renderHeader?.()}
        {props.live?.renderLiveAction?.()}
        {props.live?.renderOverlay?.({
          controlsVisible: players.controlsVisible,
          position: players.position,
          pictureAspect: 16 / 9,
          videoFit: "contain",
          playing: !players.playBlocked,
          playBlocked: players.playBlocked,
          onPlayPause: players.onPlay,
        })}
      </div>
    );
  },
});

// ---------------------------------------------------------------------------

export function channel(id: string, name: string, number: string): TVChannel {
  return { id, name, number, mode: "scheduled", tags: [], favorite: false, listed: true };
}

export function onAir(
  programId: string,
  fileId: number,
  slotEndMs: number,
  position = 100,
  extra: Partial<TVTune> = {},
): () => TVTune {
  return () => ({
    ...extra,
    status: "on_air",
    mode: "scheduled",
    server_time: iso(Date.now()),
    lineup_revision: "rev",
    file_id: String(fileId),
    // Each program plays the catalog item named after it.
    media_item_id: `item-${programId}`,
    start_position_seconds: position,
    slot_end_at: iso(slotEndMs),
    program: {
      id: programId,
      channel_id: "ch",
      title: `Program ${programId}`,
      start_at: iso(Date.now() - position * 1000),
      end_at: iso(slotEndMs),
      categories: [],
      is_live: false,
      is_new: false,
    },
  });
}

function GuideStandIn() {
  return (
    <>
      <p>The guide</p>
      <p data-testid="guide-search">{useLocation().search}</p>
    </>
  );
}

/** Renders the watch page `page` at `path`, beside a stand-in for the guide. */
export function renderWatch(
  page: ReactNode,
  path: string,
  state?: object,
  queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } }),
) {
  server.queryClient = queryClient;
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={[state ? { pathname: path, state } : path]}>
        {children}
      </MemoryRouter>
    </QueryClientProvider>
  );
  return render(
    <Routes>
      <Route path="/live/watch/:channelId?" element={page} />
      <Route path="/live" element={<GuideStandIn />} />
    </Routes>,
    { wrapper },
  );
}

/** Lets the page's timers and the requests they start run for `ms`. */
export const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

export async function playerFor(programId: string): Promise<PlayerInstance> {
  await waitFor(() =>
    expect(mountedPlayers().map((player) => player.props.contentId)).toEqual([`item-${programId}`]),
  );
  return mountedPlayers()[0]!;
}

/** Puts the server, the app and the player back to their starting state, on fake timers. */
// jsdom lays nothing out: the channel list's scroll box is given a height
// (and room to scroll), so its virtual list draws the rows that fit and
// opens on the playing channel, as a browser would.
const TRAY_HEIGHT_PX = 640;
for (const name of ["offsetHeight", "clientHeight", "scrollHeight"] as const) {
  const base = Object.getOwnPropertyDescriptor(HTMLElement.prototype, name);
  Object.defineProperty(HTMLElement.prototype, name, {
    configurable: true,
    get(this: HTMLElement) {
      if (this.dataset.trayScroll !== undefined)
        return name === "scrollHeight" ? 1e9 : TRAY_HEIGHT_PX;
      return (base?.get?.call(this) as number | undefined) ?? 0;
    },
  });
}

export function resetWatchHarness() {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  server.capabilities = { state: "available", allowed: true };
  server.channels = [
    channel("ch-1", "One", "1"),
    channel("ch-2", "Two", "2"),
    channel("ch-3", "Three", "3"),
  ];
  server.tunes = new Map();
  server.tuneCalls = [];
  server.channelReads = 0;
  server.listQueries = [];
  server.channelsFail = false;
  server.onNowQueries = [];
  server.collections = [];
  server.setFavorite.mockReset().mockResolvedValue(undefined);
  server.toastError.mockReset();
  server.itemsLoading = new Set();
  server.unlisted = new Map();
  server.guideQueries = [];
  server.channelGuide = true;
  server.nextOn = new Map();
  server.guideCells = new Map();
  server.onNowNext = new Map();
  server.channelQueries = [];
  server.upcoming = new Map();
  server.channelNow = new Map();
  server.onNowNextAt = new Map();
  server.guideSummaries = {};
  server.onNowYears = new Map();
  server.itemFailures = [];
  server.versions = [];
  server.preload.mockReset();
  players.playBlocked = false;
  players.onPlay = () => {};
  players.controlsVisible = true;
  players.position = 0;
  server.logosOnScreen = true;
  server.lastChannel = null;
  server.rememberChannel.mockReset();
  server.settings = undefined;
  server.settingsCapabilities = undefined;
  server.networkTier = "unmetered";
  server.maxBitrateKbps = null;
  server.libraryRequest = null;
  server.stopLibraryPlayback.mockReset();
  players.all = [];
}
