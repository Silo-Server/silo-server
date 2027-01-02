import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, waitFor } from "@testing-library/react";
import { createElement, useEffect } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { FileVersion, ItemDetail, Profile, User, WatchDetail } from "@/api/types";
import { catalogKeys } from "@/hooks/queries/keys";
import { takePlaybackIntent } from "@/player/first-frame";
import * as WatchPageModule from "@/player/components/WatchPage";
import type { WatchPageProps } from "@/player/types";
import { useWatchPlaybackController } from "./watchPlaybackContext";
import { buildProvisionalWatchDetail } from "./provisionalWatchDetail";
import { WatchPlaybackHost, WatchPlaybackProvider } from "./WatchPlaybackChrome";
import { createWatchRouteRequest } from "@/pages/watchRouteHelpers";

const watchPageCalls = vi.hoisted(() => ({
  mounts: 0,
  props: [] as WatchPageProps[],
}));

const watchDetailQuery = vi.hoisted(() => ({
  state: {
    data: undefined as WatchDetail | undefined,
    error: null as Error | null,
    isFetching: false,
  },
}));

vi.mock("@/hooks/queries/items", () => ({
  useWatchDetail: () => watchDetailQuery.state,
}));

vi.mock("@/hooks/useAuth", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/useAuth")>();
  const auth = {
    user: {
      id: 1,
      username: "viewer",
      email: "",
      role: "user",
      permissions: [],
      download_allowed: false,
    } as User,
    profile: { id: "profile-1", name: "Main" } as Profile,
  };
  return {
    ...actual,
    useAuth: () => auth,
    useOptionalAuth: () => auth,
  };
});

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({
    profile: {
      id: "profile-1",
      name: "Main",
      subtitle_mode: "auto",
      subtitle_language: "en",
      show_forced_subtitles: true,
      auto_skip_intro: false,
      auto_skip_recap: false,
      quality_preference: "auto",
    } as Profile,
  }),
}));

vi.mock("@/hooks/queries/settingValues", () => ({
  settingsCapabilitiesSupportKey: () => false,
  useSettingsCapabilities: () => ({ data: undefined, isError: false, isPaused: false }),
  useEffectiveSettings: () => ({ data: undefined, isError: false, isPaused: false }),
}));

vi.mock("@/hooks/queries/seekPreferences", () => ({
  useSeekPreferences: () => ({ skipBack: 10, skipForward: 30 }),
}));

vi.mock("@/hooks/queries/qualityPreference", () => ({
  usePlaybackNetworkTier: () => "unmetered",
}));

vi.mock("@/hooks/queries/progress", () => ({
  useContinueWatching: () => ({ items: [] }),
}));

vi.mock("@/player/hooks/useSeriesEpisodes", () => ({
  useSeriesEpisodes: () => ({ episodes: [] }),
}));

vi.mock("@/pages/watchtogether/hooks/useLiveRoomPresence", async () => {
  const React = await import("react");
  return {
    LiveRoomContext: React.createContext(null),
    useLiveRoomPresence: () => null,
  };
});

vi.mock("@/pages/watchtogether/hooks/usePartyPlaybackGuard", () => ({
  usePartyPlaybackGuard: (handlers: unknown) => ({ ...(handlers as object), dialog: null }),
}));

function makeVersion(fileId: number): FileVersion {
  return {
    file_id: fileId,
    resolution: "1080p",
    codec_video: "hevc",
    codec_audio: "aac",
    hdr: false,
    container: "mkv",
    file_size: 1_000_000,
    duration: 3600,
    bitrate: 5_000,
    audio_tracks: [{ language: "en", codec: "aac", channels: 2, default: true }],
    subtitle_tracks: [],
  };
}

function makeWatchDetail(overrides: Partial<WatchDetail> = {}): WatchDetail {
  return {
    content_id: "movie-1",
    type: "movie",
    title: "Blade Runner",
    year: 1982,
    overview: "Overview",
    versions: [makeVersion(42)],
    subtitles: [],
    intro: { start: 10, end: 90 },
    credits: { start: 3400, end: 3600 },
    effective_subtitle_mode: "auto",
    effective_subtitle_language: "en",
    ...overrides,
  };
}

function makeItemDetail(overrides: Partial<ItemDetail> = {}): ItemDetail {
  return {
    content_id: "movie-1",
    type: "movie",
    title: "Blade Runner",
    year: 1982,
    overview: "Overview",
    runtime: 60,
    content_rating: "R",
    genres: [],
    rating_imdb: null,
    rating_tmdb: null,
    rating_rt_critic: null,
    rating_rt_audience: null,
    ratings: [],
    imdb_id: "",
    tmdb_id: "",
    tvdb_id: "",
    cast: [],
    crew: [],
    studios: [],
    networks: [],
    countries: [],
    release_date: null,
    first_air_date: null,
    last_air_date: null,
    poster_url: "",
    poster_thumbhash: "",
    backdrop_url: "/backdrop.jpg",
    backdrop_thumbhash: "",
    logo_url: "",
    season_count: null,
    versions: [makeVersion(42)],
    subtitles: [],
    intro: null,
    credits: null,
    effective_subtitle_mode: "always",
    effective_subtitle_language: "ja",
    user_data: {
      played: false,
      is_in_progress: true,
      position_seconds: 999,
      duration_seconds: 3600,
      last_file_id: 42,
    },
    ...overrides,
  };
}

describe("buildProvisionalWatchDetail", () => {
  it("returns null when fileId is absent and no cached detail exists", () => {
    const request = createWatchRouteRequest({ contentId: "movie-1" });
    expect(buildProvisionalWatchDetail(request, undefined)).toBeNull();
  });

  it("returns minimal provisional detail when fileId is present", () => {
    const request = createWatchRouteRequest({ contentId: "movie-1", fileId: 42 });
    expect(buildProvisionalWatchDetail(request, undefined)).toEqual({
      fromCachedDetail: false,
      detail: expect.objectContaining({ content_id: "movie-1", versions: [] }),
    });
  });

  it("waits for watch detail when an explicit burn-in subtitle has no cached versions", () => {
    const request = createWatchRouteRequest({
      contentId: "movie-1",
      fileId: 42,
      prePlaySubtitleMode: "explicit",
      prePlaySubtitleSelection: {
        source: "embedded",
        codec: "dvd_subtitle",
        language: "en",
        track_index: 2,
      },
    });
    expect(buildProvisionalWatchDetail(request, undefined)).toBeNull();
  });

  it("waits for watch detail when fileId is absent on a cached multipart title", () => {
    const request = createWatchRouteRequest({ contentId: "movie-1" });
    const multipart = makeItemDetail({
      versions: [makeVersion(11), makeVersion(21)],
      playback_variants: [
        {
          variant_id: "split",
          part_count: 2,
          parts: [
            { part_index: 1, total_duration: 1800, versions: [makeVersion(11)] },
            { part_index: 2, total_duration: 1800, versions: [makeVersion(21)] },
          ],
        },
      ],
    });
    expect(buildProvisionalWatchDetail(request, multipart)).toBeNull();
  });
});

describe("WatchPlaybackHost parallel watch-detail hydration", () => {
  beforeEach(() => {
    watchPageCalls.mounts = 0;
    watchPageCalls.props = [];
    watchDetailQuery.state = { data: undefined, error: null, isFetching: true };
    takePlaybackIntent("__clear__");
    vi.spyOn(WatchPageModule, "WatchPage").mockImplementation((props: WatchPageProps) => {
      useEffect(() => {
        watchPageCalls.mounts += 1;
      }, []);
      watchPageCalls.props.push(props);
      return createElement("div", {
        "data-testid": "mock-watch-page",
        "data-title": props.title,
      });
    });
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  type StartFn = ReturnType<typeof useWatchPlaybackController>["startPlayback"];

  function StartHarness({ onReady }: { onReady: (fn: StartFn) => void }) {
    const { startPlayback } = useWatchPlaybackController();
    useEffect(() => {
      onReady(startPlayback);
    }, [onReady, startPlayback]);
    return null;
  }

  function renderHost(queryClient = new QueryClient()) {
    const ref: { current: StartFn | null } = { current: null };
    const handleReady = (fn: StartFn) => {
      ref.current = fn;
    };
    const renderTree = () => (
      <QueryClientProvider client={queryClient}>
        <MemoryRouter initialEntries={["/"]}>
          <WatchPlaybackProvider>
            <StartHarness onReady={handleReady} />
            <WatchPlaybackHost />
          </WatchPlaybackProvider>
        </MemoryRouter>
      </QueryClientProvider>
    );
    const view = render(renderTree());
    return { view, rerender: () => view.rerender(renderTree()), startPlayback: () => ref.current! };
  }

  it("mounts WatchPage immediately in parallel with GET /watch/{id} when fileId is known and hydrates without remounting", async () => {
    const { view, rerender, startPlayback } = renderHost();

    act(() => {
      startPlayback()({ contentId: "movie-1", fileId: 42 }, "viewer");
    });
    await waitFor(() => expect(view.getByTestId("mock-watch-page")).toBeInTheDocument());
    expect(watchPageCalls.mounts).toBe(1);
    const provisionalProps = watchPageCalls.props[watchPageCalls.props.length - 1]!;
    expect(provisionalProps).toMatchObject({
      contentId: "movie-1",
      fileId: 42,
      initialPosition: 0,
      forceInitialPosition: false,
      subtitleMode: "off",
      watchDetailPending: true,
    });
    // first-frame intent mark stays keyed on the same requestKey for usePlaybackSession.
    expect(takePlaybackIntent(provisionalProps.playbackRequestKey!)).not.toBeNull();
    const initialRequestKey = provisionalProps.playbackRequestKey;

    // Hydrate watch/{id} in place without changing playbackRequestKey or remounting WatchPage.
    watchDetailQuery.state = { data: makeWatchDetail(), error: null, isFetching: false };
    rerender();

    await waitFor(() =>
      expect(watchPageCalls.props[watchPageCalls.props.length - 1]!.title).toBe("Blade Runner"),
    );
    const hydratedProps = watchPageCalls.props[watchPageCalls.props.length - 1]!;
    expect(watchPageCalls.mounts).toBe(1);
    expect(hydratedProps.playbackRequestKey).toBe(initialRequestKey);
    expect(hydratedProps.watchDetailPending).toBe(false);
    expect(hydratedProps.subtitleMode).toBe("auto");
    expect(hydratedProps.intro).toEqual({ start: 10, end: 90 });
    expect(hydratedProps.credits).toEqual({ start: 3400, end: 3600 });
    expect(hydratedProps.versions).toHaveLength(1);
  });

  it("preserves waiting on watch/{id} when fileId is absent and no cached detail exists", async () => {
    const { view, rerender, startPlayback } = renderHost();

    act(() => {
      startPlayback()({ contentId: "movie-1" }, "viewer");
    });

    expect(view.queryByTestId("mock-watch-page")).toBeNull();
    expect(view.getByRole("status")).toBeInTheDocument();

    watchDetailQuery.state = {
      data: undefined,
      error: new Error("Title unavailable"),
      isFetching: false,
    };
    rerender();
    expect(view.queryByTestId("mock-watch-page")).toBeNull();
    expect(view.getByText("Title unavailable")).toBeInTheDocument();
  });

  it("mounts WatchPage immediately using cached single-part ItemDetail without sending stale saved position", async () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(catalogKeys.itemDetail("movie-1", undefined), makeItemDetail());
    const { view, startPlayback } = renderHost(queryClient);

    act(() => {
      startPlayback()({ contentId: "movie-1" }, "viewer");
    });

    await waitFor(() => expect(view.getByTestId("mock-watch-page")).toBeInTheDocument());
    const props = watchPageCalls.props[watchPageCalls.props.length - 1]!;
    expect(props).toMatchObject({
      contentId: "movie-1",
      title: "Blade Runner",
      initialPosition: 0,
      forceInitialPosition: false,
      subtitleMode: "always",
      preferredSubtitleLanguage: "ja",
      watchDetailPending: true,
    });
    expect(props.versions).toHaveLength(1);
  });

  it("mounts Watch Party playback immediately when room selection provides fileId", async () => {
    const { view, startPlayback } = renderHost();

    act(() => {
      startPlayback()(
        {
          contentId: "movie-1",
          fileId: 42,
          roomId: "room-1",
          roomToken: "token-1",
          restart: true,
        },
        "automatic",
      );
    });

    await waitFor(() => expect(view.getByTestId("mock-watch-page")).toBeInTheDocument());
    expect(watchPageCalls.props[watchPageCalls.props.length - 1]).toMatchObject({
      contentId: "movie-1",
      fileId: 42,
      watchTogetherRoomId: "room-1",
      watchTogetherRoomToken: "token-1",
      forceInitialPosition: true,
      watchDetailPending: true,
    });
  });
});
