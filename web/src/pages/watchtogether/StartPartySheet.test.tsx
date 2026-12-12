import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { EpisodeListItem, Season } from "@/api/types";
import { makeItemDetail } from "@/pages/ItemDetail/itemDetail.test-support";
import { useSeasonEpisodes, useSeasons } from "@/hooks/queries/episodes";
import { useSeriesDetailWatchTogether } from "./DetailWatchTogether";
import { StartPartySheet, type StartPartyTarget } from "./StartPartySheet";

const mocks = vi.hoisted(() => ({
  createRoom: vi.fn(async () => ({
    room: {
      room_id: "room-1",
      code: "ABCD",
      invite_path: "/join/ABCD",
      guest_control_policy: "host_only",
    },
    room_access_token: "proof",
  })),
  stage: vi.fn(async () => ({})),
  navigate: vi.fn(),
  policyFetching: false,
  resolveEpisodes: null as ((value: { episodes: EpisodeListItem[] }) => void) | null,
}));

vi.mock("@/hooks/useViewTransition", () => ({ useViewTransitionNavigate: () => mocks.navigate }));
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => null }));
vi.mock("@/hooks/queries/settingValues", () => ({
  useSettingValue: () => ({
    value: "host_only",
    isSuccess: !mocks.policyFetching,
    isFetching: mocks.policyFetching,
    refetch: vi.fn(),
  }),
}));
vi.mock("@/hooks/queries/episodes", () => ({
  useItemEpisodes: (id: string | undefined) =>
    useQuery({
      queryKey: ["episodes", id],
      queryFn: () =>
        new Promise<{ episodes: EpisodeListItem[] }>((resolve) => {
          mocks.resolveEpisodes = resolve;
        }),
      enabled: !!id,
    }),
  useSeasons: vi.fn(),
  useSeasonEpisodes: vi.fn(),
}));
vi.mock("./hooks/useLiveRoomPresence", () => ({ useLiveRoomPresence: () => null }));
vi.mock("@/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/client")>()),
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/api/v2/watchTogetherCreate", () => ({
  captureRoomCreationDraft: () => ({ authority: {}, body: {} }),
}));
vi.mock("@/lib/watchTogether", () => ({ createWatchTogetherRoom: mocks.createRoom }));
vi.mock("@/api/v2/watchTogetherStage", () => ({ stageRoomItem: mocks.stage }));
vi.mock("@/lib/watchTogetherActions", () => ({ copyWatchTogetherInvite: vi.fn(async () => {}) }));

beforeEach(() => {
  mocks.stage.mockClear();
  mocks.navigate.mockClear();
  mocks.policyFetching = false;
  mocks.resolveEpisodes = null;
});
afterEach(cleanup);

const createButton = () => screen.getByRole("button", { name: "Create party & copy invite" });

const expectStaged = (contentId: string) =>
  waitFor(() =>
    expect(mocks.stage).toHaveBeenCalledWith(
      "room-1",
      { content_id: contentId, library_id: undefined },
      expect.anything(),
    ),
  );

const series = makeItemDetail("series", { title: "Show", play_content_id: "episode-s2e3" });
const season = (number: number, playContentId: string) =>
  ({
    content_id: `season-${number}`,
    play_content_id: playContentId,
    season_number: number,
    is_specials: false,
    episode_count: 3,
  }) as Season;
const seasons = [season(1, "episode-s1e1"), season(2, "episode-s2e3")];
const nextUpEpisode = {
  content_id: "episode-s2e3",
  season_number: 2,
  episode_number: 3,
  title: "Episode 3",
  air_date: null,
} as EpisodeListItem;

interface SeriesPageProps {
  seasons: Season[];
  seasonsPending: boolean;
  seasonsFetching?: boolean;
}

function SeriesPage({
  seasons,
  seasonsPending,
  seasonsFetching = seasonsPending,
}: SeriesPageProps) {
  const { menu, sheet } = useSeriesDetailWatchTogether({
    item: series,
    seasons,
    seasonsPending,
    seasonsFetching,
  });
  return (
    <>
      <button type="button" onClick={menu?.onStartParty}>
        Open sheet
      </button>
      {sheet}
    </>
  );
}

it.each([
  { order: "pause policy first", policyLast: false },
  { order: "season list and episode first", policyLast: true },
])(
  "holds Create until a multi-season series' default episode and the pause policy both arrive ($order)",
  async ({ policyLast }) => {
    mocks.policyFetching = policyLast;
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const page = (props: SeriesPageProps) => (
      <QueryClientProvider client={client}>
        <SeriesPage {...props} />
      </QueryClientProvider>
    );
    // Start Party opens before the season list returns, so the episode read
    // cannot start yet.
    const { rerender } = render(page({ seasons: [], seasonsPending: true }));
    fireEvent.click(screen.getByRole("button", { name: "Open sheet" }));
    expect(createButton()).toBeDisabled();

    rerender(page({ seasons, seasonsPending: false }));
    await waitFor(() => expect(mocks.resolveEpisodes).not.toBeNull());
    expect(createButton()).toBeDisabled();
    act(() => mocks.resolveEpisodes!({ episodes: [nextUpEpisode] }));

    if (policyLast) {
      await screen.findByText(/Episode 3/);
      expect(createButton()).toBeDisabled();
      mocks.policyFetching = false;
      rerender(page({ seasons, seasonsPending: false }));
    }
    await waitFor(() => expect(createButton()).toBeEnabled());
    fireEvent.click(createButton());
    await expectStaged(nextUpEpisode.content_id);
  },
);

it("stages the page's current default when it advances while the sheet is open", async () => {
  const sheet = (defaultTarget: StartPartyTarget) => (
    <StartPartySheet
      open
      onOpenChange={vi.fn()}
      item={series}
      defaultTarget={defaultTarget}
      seriesId={series.content_id}
    />
  );
  const { rerender } = render(sheet({ content_id: "episode-s2e3", title: "Episode 3" }));
  // The episode was marked watched elsewhere and a refresh moved the default on.
  rerender(sheet({ content_id: "episode-s2e4", title: "Episode 4" }));

  fireEvent.click(createButton());
  await expectStaged("episode-s2e4");
});

it("holds Create while a cached season list refreshes after the play target moved on", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const page = (props: SeriesPageProps) => (
    <QueryClientProvider client={client}>
      <SeriesPage {...props} />
    </QueryClientProvider>
  );
  // The cached list predates season 2, which now holds the series' play target.
  const { rerender } = render(
    page({ seasons: [season(1, "episode-s1e1")], seasonsPending: false, seasonsFetching: true }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Open sheet" }));
  expect(createButton()).toBeDisabled();

  rerender(page({ seasons, seasonsPending: false, seasonsFetching: false }));
  await waitFor(() => expect(mocks.resolveEpisodes).not.toBeNull());
  expect(createButton()).toBeDisabled();
  act(() => mocks.resolveEpisodes!({ episodes: [nextUpEpisode] }));
  await waitFor(() => expect(createButton()).toBeEnabled());
  fireEvent.click(createButton());
  await expectStaged(nextUpEpisode.content_id);
});

it("opens the episode chooser on a library season when the page's season has no files", () => {
  // A missing season's page passes its own number, which the library's
  // season list leaves out.
  vi.mocked(useSeasons).mockReturnValue({ data: { seasons } } as unknown as ReturnType<
    typeof useSeasons
  >);
  vi.mocked(useSeasonEpisodes).mockReturnValue({ data: undefined } as unknown as ReturnType<
    typeof useSeasonEpisodes
  >);
  render(
    <StartPartySheet
      open
      onOpenChange={vi.fn()}
      item={series}
      defaultTarget={null}
      seriesId={series.content_id}
      initialSeasonNumber={5}
    />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Choose" }));

  expect(screen.getByRole("button", { name: "Season 1" })).toHaveAttribute("aria-pressed", "true");
  expect(vi.mocked(useSeasonEpisodes)).toHaveBeenLastCalledWith(series.content_id, 1);
});

const pageThumbhash = "MQiCBQAMaEN/eIU4SAAAAAAASBCJiIQIFQ==";

it.each([
  {
    name: "the poster of the library season it came from",
    libraryPoster: { poster_url: "/season-1.jpg", poster_thumbhash: pageThumbhash },
    want: { poster_url: "/season-1.jpg", thumbhash: true },
  },
  {
    // The page's season-3 poster would misdescribe an S1 episode.
    name: "no poster when the library season has none",
    libraryPoster: { poster_url: "", poster_thumbhash: "" },
    want: { poster_url: "", thumbhash: false },
  },
  {
    name: "no placeholder when the library season's poster did not resolve",
    libraryPoster: { poster_url: "", poster_thumbhash: pageThumbhash },
    want: { poster_url: "", thumbhash: false },
  },
  {
    // The placeholder behind a poster belongs to that same poster.
    name: "no placeholder when the library season's poster has no thumbhash",
    libraryPoster: { poster_url: "/season-1.jpg", poster_thumbhash: "" },
    want: { poster_url: "/season-1.jpg", thumbhash: false },
  },
])(
  "shows a missing season's pick from another season with $name",
  async ({ libraryPoster, want }) => {
    // The page is fileless season 3, so the chooser opens on library season 1.
    vi.mocked(useSeasons).mockReturnValue({
      data: { seasons: seasons.map((s) => ({ ...s, ...libraryPoster })) },
    } as unknown as ReturnType<typeof useSeasons>);
    const episode = { ...nextUpEpisode, content_id: "episode-s1e1", season_number: 1, files: [{}] };
    vi.mocked(useSeasonEpisodes).mockReturnValue({
      data: { episodes: [episode] },
    } as unknown as ReturnType<typeof useSeasonEpisodes>);
    const missingSeason = makeItemDetail("season", {
      title: "Season 3",
      season_number: 3,
      poster_url: "/season-3.jpg",
      poster_thumbhash: pageThumbhash,
    });
    render(
      <StartPartySheet
        open
        onOpenChange={vi.fn()}
        item={missingSeason}
        defaultTarget={null}
        seriesId={series.content_id}
        initialSeasonNumber={3}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Choose" }));
    fireEvent.click(screen.getByRole("button", { name: /Episode 3/ }));

    const poster = document.querySelector<HTMLElement>(".media-card-image")!;
    expect(poster.querySelector("img")?.getAttribute("src") ?? "").toBe(want.poster_url);
    expect(poster.style.backgroundImage !== "").toBe(want.thumbhash);

    fireEvent.click(screen.getByRole("radio", { name: /Everyone votes/ }));
    fireEvent.click(createButton());
    await waitFor(() => expect(mocks.navigate).toHaveBeenCalled());
    expect(mocks.navigate.mock.calls[0]![1].state.suggestFirst).toMatchObject({
      content_id: "episode-s1e1",
      poster_url: want.poster_url,
    });
  },
);
