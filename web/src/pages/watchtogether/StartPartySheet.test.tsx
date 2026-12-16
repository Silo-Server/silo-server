import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { EpisodeListItem, Season } from "@/api/types";
import { makeItemDetail } from "@/pages/ItemDetail/itemDetail.test-support";
import { useDetailWatchTogether, useSeriesDetailWatchTogether } from "./DetailWatchTogether";
import { StartPartySheet, type StartPartyTarget } from "./StartPartySheet";

const mocks = vi.hoisted(() => ({
  createRoom: vi.fn(async () => ({
    room: {
      room_id: "room-1",
      code: "ABCD",
      invite_path: "/join/ABCD",
      guest_control_policy: "host_only",
      guests_can_seek: false,
    },
    room_access_token: "proof",
  })),
  stage: vi.fn(async () => ({})),
  replace: vi.fn(async () => ({})),
  phase: null as "lobby" | "playing" | null,
  policyFetching: false,
  policy: "host_only",
  setPolicy: vi.fn(),
  resolveEpisodes: null as ((value: { episodes: EpisodeListItem[] }) => void) | null,
}));

vi.mock("@/components/watchtogether/usePartyUpgrades", () => ({ usePartyUpgrades: () => true }));
vi.mock("@/api/v2/watchTogetherPolicy", () => ({ updateRoomPolicy: mocks.setPolicy }));
vi.mock("@/hooks/useViewTransition", () => ({ useViewTransitionNavigate: () => vi.fn() }));
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => null }));
vi.mock("@/hooks/queries/settingValues", () => ({
  useSettingValue: () => ({
    value: mocks.policy,
    isSuccess: !mocks.policyFetching,
    isFetching: mocks.policyFetching,
    refetch: vi.fn(),
  }),
}));
vi.mock("@/hooks/queries/episodes", () => ({
  useSeasonEpisodes: (id: string | undefined, season: number) =>
    useQuery({
      queryKey: ["episodes", id, season],
      queryFn: () =>
        new Promise<{ episodes: EpisodeListItem[] }>((resolve) => {
          mocks.resolveEpisodes = resolve;
        }),
      enabled: !!id && season >= 0,
    }),
  useSeasons: vi.fn(),
}));
vi.mock("./hooks/useLiveRoomPresence", () => ({
  useLiveRoomPresence: () =>
    mocks.phase
      ? {
          room_id: "r",
          code: "ABCD",
          role: "host",
          phase: mocks.phase,
          selection_mode: "host_pick",
          token: "proof",
        }
      : null,
}));
vi.mock("@/api/v2/watchTogetherSelection", () => ({ selectRoomItem: mocks.replace }));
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
  mocks.phase = null;
  mocks.policy = "host_only";
  mocks.setPolicy.mockClear();
  mocks.replace.mockClear();
  mocks.stage.mockClear();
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

function LiveDetails() {
  const { menu, sheet } = useDetailWatchTogether({
    item: makeItemDetail("movie", { title: "Signal" }),
    target: { content_id: "movie", title: "Signal" },
  });
  return (
    <>
      <button type="button" onClick={menu?.liveRoom?.onPlay}>
        Pick
      </button>
      {sheet}
    </>
  );
}
it("stages a detail page selection in a lobby without starting everyone", async () => {
  mocks.phase = "lobby";
  render(<LiveDetails />);
  fireEvent.click(screen.getByRole("button", { name: "Pick" }));
  expect(mocks.stage).toHaveBeenCalledTimes(1);
  expect(mocks.replace).not.toHaveBeenCalled();
});
it("requires confirmation before replacing active playback from details", async () => {
  mocks.phase = "playing";
  render(<LiveDetails />);
  fireEvent.click(screen.getByRole("button", { name: "Pick" }));
  expect(mocks.replace).not.toHaveBeenCalled();
  fireEvent.click(await screen.findByRole("button", { name: "Play Signal for everyone" }));
  expect(mocks.replace).toHaveBeenCalledTimes(1);
});

it("grants seeking only when the host explicitly chooses everyone before creating a room", async () => {
  mocks.setPolicy.mockResolvedValueOnce({
    room: { guest_control_policy: "guest_play_pause", guests_can_seek: true },
  });
  render(
    <StartPartySheet
      open
      onOpenChange={vi.fn()}
      item={makeItemDetail("movie", { title: "Signal" })}
      defaultTarget={{ content_id: "movie", title: "Signal" }}
    />,
  );
  fireEvent.click(screen.getByLabelText("Everyone can play, pause, seek and skip intros"));
  fireEvent.click(createButton());
  await expectStaged("movie");
  expect(mocks.setPolicy).toHaveBeenCalledWith(
    "room-1",
    "guest_play_pause",
    expect.anything(),
    true,
  );
});

it("keeps the profile default selected when the saved pause policy could include seeking", async () => {
  mocks.policy = "guest_play_pause";
  mocks.createRoom.mockResolvedValueOnce({
    room: {
      room_id: "room-1",
      code: "ABCD",
      invite_path: "/join/ABCD",
      guest_control_policy: "guest_play_pause",
      guests_can_seek: true,
    },
    room_access_token: "proof",
  });
  render(
    <StartPartySheet
      open
      onOpenChange={vi.fn()}
      item={makeItemDetail("movie", { title: "Signal" })}
      defaultTarget={{ content_id: "movie", title: "Signal" }}
    />,
  );
  expect(screen.getByRole("radio", { name: "Profile default", checked: true })).toBeTruthy();
  fireEvent.click(createButton());
  await expectStaged("movie");
  expect(mocks.setPolicy).not.toHaveBeenCalled();
});
