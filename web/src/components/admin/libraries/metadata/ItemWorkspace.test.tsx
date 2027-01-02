import { fireEvent, render, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { describe, expect, it, vi } from "vitest";

import { FIELD_STILL } from "@/components/EditMetadataDialog.form";
import { catalogKeys } from "@/hooks/queries/keys";
import { EPISODES_PER_PAGE } from "@/pages/ItemDetail/seriesNavigation";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";
import { ItemWorkspace } from "./ItemWorkspace";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => true }));
vi.mock("@/components/ImageSelectorTab", () => ({ default: () => null }));
vi.mock("@/components/MetadataTranslatePanel", () => ({ MetadataTranslatePanel: () => null }));
vi.mock("./ArtworkOverview", () => ({
  ArtworkOverview: () => <div data-testid="artwork-overview">Artwork content</div>,
}));

installV2Recorder();

function makeItemDetail(overrides: Record<string, unknown> = {}) {
  return {
    content_id: "series-1",
    type: "series",
    title: "Long Running Show",
    overview: "A show with a very large season.",
    year: 2020,
    cast: [],
    crew: [],
    versions: [],
    subtitles: [],
    locked_fields: [],
    ...overrides,
  };
}

function makeSeason(seasonNumber: number, episodeCount: number) {
  return {
    content_id: `season-${seasonNumber}`,
    season_number: seasonNumber,
    is_specials: seasonNumber === 0,
    title: seasonNumber === 0 ? "Specials" : `Season ${seasonNumber}`,
    overview: `Overview for season ${seasonNumber}.`,
    episode_count: episodeCount,
  };
}

function makeEpisodes(seasonNumber: number, count: number, combine51And52 = false) {
  const items: Array<Record<string, unknown>> = [];
  for (let number = 1; number <= count; number++) {
    if (combine51And52 && seasonNumber === 1 && number === 52) continue;
    if (combine51And52 && seasonNumber === 1 && number === 51) {
      items.push({
        content_id: `ep-s${seasonNumber}-51`,
        season_number: seasonNumber,
        episode_number: 51,
        episode_number_end: 52,
        title: "Combined Part One",
        overview: "Overview for combined episode 51.",
        air_date: "2020-02-20",
        still_url: "/media/stills/ep-51.jpg",
        files: [],
        spanned_episodes: [
          {
            content_id: `ep-s${seasonNumber}-52`,
            episode_number: 52,
            title: "Combined Part Two",
            overview: "Overview for combined episode 52.",
          },
        ],
      });
      continue;
    }
    items.push({
      content_id: `ep-s${seasonNumber}-${number}`,
      season_number: seasonNumber,
      episode_number: number,
      title: `Story Arc ${number}`,
      overview: `Description for episode ${number}.`,
      files: [],
    });
  }
  return items;
}

function setupSeries({
  episodeCount = 120,
  includeSpecials = false,
  preloadSeasonCache = false,
  combine51And52 = false,
}: {
  episodeCount?: number;
  includeSpecials?: boolean;
  preloadSeasonCache?: boolean;
  combine51And52?: boolean;
} = {}) {
  const series = makeItemDetail();
  const seasons = [...(includeSpecials ? [makeSeason(0, 3)] : []), makeSeason(1, episodeCount)];
  const season0Episodes = makeEpisodes(0, 3);
  const season1Episodes = makeEpisodes(1, episodeCount, combine51And52);

  const itemsById: Record<string, ReturnType<typeof makeItemDetail>> = {
    "series-1": series,
    "season-0": makeItemDetail({
      content_id: "season-0",
      type: "season",
      title: "Specials",
      series_id: "series-1",
      season_number: 0,
      is_specials: true,
    }),
    "season-1": makeItemDetail({
      content_id: "season-1",
      type: "season",
      title: "Season 1",
      series_id: "series-1",
      season_number: 1,
    }),
  };

  const lockedById = new Map<string, number[]>();

  v2Recorder.answer("GET /api/v2/catalog/items/{id}", (call: RecordedCall) => {
    const id = call.path.split("/").at(-1) ?? "";
    if (itemsById[id]) return itemsById[id];
    const match = /^ep-s(\d+)-(\d+)$/.exec(id);
    if (match) {
      const seasonNumber = Number(match[1]);
      const episodeNumber = Number(match[2]);
      const customTitle =
        combine51And52 && seasonNumber === 1 && episodeNumber === 51
          ? "Combined Part One"
          : combine51And52 && seasonNumber === 1 && episodeNumber === 52
            ? "Combined Part Two"
            : `Story Arc ${episodeNumber}`;
      return makeItemDetail({
        content_id: id,
        type: "episode",
        title: customTitle,
        overview: `Description for episode ${episodeNumber}.`,
        series_id: "series-1",
        season_number: seasonNumber,
        episode_number: episodeNumber,
        locked_fields: lockedById.get(id) ?? [],
        ...(combine51And52 && seasonNumber === 1 && episodeNumber === 51
          ? { poster_url: "/media/stills/ep-51.jpg", poster_is_episode_still: true }
          : {}),
        ...(combine51And52 && seasonNumber === 1 && episodeNumber === 52
          ? { poster_url: "/media/stills/ep-52.jpg", poster_is_episode_still: true }
          : {}),
      });
    }
    throw new Error(`Unexpected item id: ${id}`);
  });
  v2Recorder.answer("GET /api/v2/catalog/series/{id}/seasons", { items: seasons });
  v2Recorder.answer(
    "GET /api/v2/catalog/series/{id}/seasons/{num}/episodes",
    (call: RecordedCall) => {
      const seasonNum = Number(call.path.split("/").at(-2));
      return { items: seasonNum === 0 ? season0Episodes : season1Episodes };
    },
  );
  v2Recorder.answer("GET /api/v2/admin/items/{id}/episode-order", {
    inherited: true,
    library_provider: "tvdb",
    order_name: "",
    choice: { provider: "tvdb", order_id: "", file_order: "", layout: "seasons" },
    providers: [],
  });

  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  if (preloadSeasonCache) {
    client.setQueryData(catalogKeys.seriesSeasons("series-1"), { seasons });
    client.setQueryData(catalogKeys.seasonEpisodes("series-1", 1), {
      episodes: season1Episodes,
    });
  }
  return { client, lockedById };
}

function selectTab(name: string) {
  // Radix Tabs activates on pointer/mouse down; using fireEvent keeps the test
  // fast under parallel full-suite runs.
  fireEvent.mouseDown(screen.getByRole("tab", { name }), { button: 0 });
}

describe("ItemWorkspace", () => {
  it("defers Seasons & episodes mounting while Details is open even when the season is cached", async () => {
    const { client } = setupSeries({ episodeCount: 120, preloadSeasonCache: true });

    const { container } = render(
      <QueryClientProvider client={client}>
        <ItemWorkspace id="series-1" />
      </QueryClientProvider>,
    );

    expect(await screen.findByLabelText("Title")).toHaveValue("Long Running Show");
    expect(
      container.querySelectorAll(
        '[data-slot="tabs-content"][data-state="inactive"] section > ul > li',
      ),
    ).toHaveLength(0);
    expect(screen.queryAllByRole("button", { name: "Edit episode" })).toHaveLength(0);
    expect(v2Recorder.callsOf("GET /api/v2/catalog/series/{id}/seasons")).toHaveLength(0);
    expect(
      v2Recorder.callsOf("GET /api/v2/catalog/series/{id}/seasons/{num}/episodes"),
    ).toHaveLength(0);

    // Visiting Artwork does not mount Seasons & episodes either.
    selectTab("Artwork");
    expect(await screen.findByTestId("artwork-overview")).toBeInTheDocument();
    expect(
      container.querySelectorAll(
        '[data-slot="tabs-content"][data-state="inactive"] section > ul > li',
      ),
    ).toHaveLength(0);
  });

  it("pages large seasons, supports search, and preserves Details edits and episode page across tab switches", async () => {
    const { client } = setupSeries({ episodeCount: 120, preloadSeasonCache: true });

    render(
      <QueryClientProvider client={client}>
        <ItemWorkspace id="series-1" />
      </QueryClientProvider>,
    );

    // Edit Title on Details before visiting Seasons & episodes.
    const titleInput = await screen.findByLabelText("Title");
    fireEvent.change(titleInput, { target: { value: "Edited Show Title" } });
    expect(titleInput).toHaveValue("Edited Show Title");

    // First click on Seasons & episodes renders one page (50 rows), not all 120.
    selectTab("Seasons & episodes");
    const editButtons = await screen.findAllByRole("button", { name: "Edit episode" });
    expect(editButtons).toHaveLength(EPISODES_PER_PAGE);
    expect(screen.getByText("Story Arc 1")).toBeInTheDocument();
    expect(screen.getByText("Story Arc 50")).toBeInTheDocument();
    expect(screen.queryByText("Story Arc 51")).not.toBeInTheDocument();

    const firstRow = screen.getByText("Story Arc 1").closest("li");
    expect(firstRow).toHaveAttribute("aria-posinset", "1");
    expect(firstRow).toHaveAttribute("aria-setsize", "120");

    // Navigate to page 2 via the pagination landmark.
    const nav = screen.getByRole("navigation", { name: "Pagination" });
    fireEvent.click(within(nav).getByRole("button", { name: "Next page" }));
    expect(screen.getByText("Story Arc 51")).toBeInTheDocument();
    expect(screen.getByText("Story Arc 100")).toBeInTheDocument();
    expect(screen.queryByText("Story Arc 50")).not.toBeInTheDocument();

    // Filter to a deep episode by number, verify no-matches state, then clear to return to page 2.
    const searchInput = screen.getByRole("searchbox", { name: "Search" });
    fireEvent.change(searchInput, { target: { value: "115" } });
    expect(await screen.findByText("Story Arc 115")).toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: "Edit episode" })).toHaveLength(1);

    fireEvent.change(searchInput, { target: { value: "no-such-episode" } });
    expect(await screen.findByRole("status")).toHaveTextContent("No matches");

    fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
    expect(screen.getByText("Story Arc 51")).toBeInTheDocument();
    expect(screen.queryByText("Story Arc 115")).not.toBeInTheDocument();

    // Switch back to Details and verify unsaved edits survived.
    selectTab("Details");
    expect(screen.getByLabelText("Title")).toHaveValue("Edited Show Title");

    // Return to Seasons & episodes and verify page 2 survived.
    selectTab("Seasons & episodes");
    expect(screen.getByText("Story Arc 51")).toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: "Edit episode" })).toHaveLength(EPISODES_PER_PAGE);
  });

  it("opens season 0 immediately when launched from a Specials page", async () => {
    const { client } = setupSeries({ episodeCount: 12, includeSpecials: true });

    render(
      <QueryClientProvider client={client}>
        <ItemWorkspace id="series-1" initialSeason={0} />
      </QueryClientProvider>,
    );

    expect(await screen.findByRole("heading", { name: "Specials" })).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Seasons & episodes" })).toHaveAttribute(
      "data-state",
      "active",
    );
    expect(await screen.findAllByRole("button", { name: "Edit episode" })).toHaveLength(3);
    // Short seasons do not show pagination or search controls.
    expect(screen.queryByRole("navigation", { name: "Pagination" })).not.toBeInTheDocument();
    expect(screen.queryByRole("searchbox", { name: "Search" })).not.toBeInTheDocument();
  });

  it("opens on the initial episode's page in a large season and stays there after closing its editor", async () => {
    const { client } = setupSeries({ episodeCount: 120 });

    render(
      <QueryClientProvider client={client}>
        <ItemWorkspace id="series-1" initialSeason={1} initialEpisodeId="ep-s1-115" />
      </QueryClientProvider>,
    );

    // Episode 115's edit dialog opens automatically once its detail loads.
    expect(await screen.findByDisplayValue("Story Arc 115")).toBeInTheDocument();

    // Close the episode editor dialog.
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Close" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    // Episode list stays on page 3 (episodes 101–120), showing Episode 115 and its still lock.
    expect(screen.getByText("Story Arc 101")).toBeInTheDocument();
    expect(screen.getByText("Story Arc 115")).toBeInTheDocument();
    expect(screen.getByText("Story Arc 120")).toBeInTheDocument();
    expect(screen.queryByText("Story Arc 100")).not.toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: "Edit episode" })).toHaveLength(20);
    expect(screen.getByRole("button", { name: "Lock still" })).toBeInTheDocument();
  });

  it("preserves matched spanned episode identity, artwork, air-date isolation, editing, and still locks", async () => {
    const { client, lockedById } = setupSeries({
      episodeCount: 120,
      preloadSeasonCache: true,
      combine51And52: true,
    });
    v2Recorder.answer("PATCH /api/v2/admin/items/{id}/metadata", (call: RecordedCall) => {
      const id = call.path.split("/").at(-2) ?? "";
      const body = call.body as { lock_fields?: number[] } | undefined;
      const nextLocks = body?.lock_fields ?? [];
      lockedById.set(id, nextLocks);
      return makeItemDetail({
        content_id: id,
        type: "episode",
        title: "Combined Part Two",
        series_id: "series-1",
        season_number: 1,
        episode_number: 52,
        poster_url: "/media/stills/ep-52.jpg",
        poster_is_episode_still: true,
        locked_fields: nextLocks,
      });
    });

    render(
      <QueryClientProvider client={client}>
        <ItemWorkspace id="series-1" initialSeason={1} />
      </QueryClientProvider>,
    );

    const searchInput = await screen.findByRole("searchbox", { name: "Search" });

    // Season summary count and unfiltered pagination total both reflect all 120 expanded episodes
    // (not 119 folded rows).
    const seasonSummary = screen.getByRole("heading", { name: "Season 1" }).closest("section");
    const paginationSummary = (text: string) =>
      screen.getByText((_, node) => node?.tagName === "SPAN" && node.textContent === text);
    expect(seasonSummary).toHaveTextContent("Episodes: 120");
    expect(paginationSummary("Showing 1–50 of 120 items")).toBeInTheDocument();

    // Searching E51's air date matches E51 only; E52 does not inherit E51's air date,
    // while the season summary retains the unfiltered 120-episode count.
    fireEvent.change(searchInput, { target: { value: "2020-02-20" } });
    expect(await screen.findByText("Combined Part One")).toBeInTheDocument();
    expect(screen.queryByText("Combined Part Two")).not.toBeInTheDocument();
    expect(seasonSummary).toHaveTextContent("Episodes: 120");
    expect(paginationSummary("Showing 1–1 of 1 item")).toBeInTheDocument();
    expect(
      screen.getByText("Combined Part One").closest("li")?.querySelector("img"),
    ).toHaveAttribute("src", "/media/stills/ep-51.jpg");

    // Searching S01E52 returns E52 without copying E51's still or fetching E52 eagerly.
    fireEvent.change(searchInput, { target: { value: "S01E52" } });
    expect(await screen.findByText("E52")).toBeInTheDocument();
    expect(screen.getByText("Combined Part Two")).toBeInTheDocument();
    expect(screen.getByText("Overview for combined episode 52.")).toBeInTheDocument();
    expect(screen.queryByText("Combined Part One")).not.toBeInTheDocument();
    expect(seasonSummary).toHaveTextContent("Episodes: 120");
    expect(paginationSummary("Showing 1–1 of 1 item")).toBeInTheDocument();
    const e52RowBeforeOpen = screen.getByText("Combined Part Two").closest("li");
    expect(e52RowBeforeOpen?.querySelector("img")).toBeNull();
    expect(
      v2Recorder
        .callsOf("GET /api/v2/catalog/items/{id}")
        .filter((call) => call.path.endsWith("/ep-s1-52")),
    ).toHaveLength(0);

    // Edit episode opens E52 (ep-s1-52), not E51 (ep-s1-51), and caches E52's own still.
    fireEvent.click(screen.getByRole("button", { name: "Edit episode" }));
    expect(await screen.findByDisplayValue("Combined Part Two")).toBeInTheDocument();

    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Close" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    // After E52's detail loads, E52's row shows E52's own artwork URL (not E51's).
    const e52RowAfterOpen = screen.getByText("Combined Part Two").closest("li");
    expect(e52RowAfterOpen?.querySelector("img")).toHaveAttribute("src", "/media/stills/ep-52.jpg");

    // Still lock toggle sends FIELD_STILL (17) to ep-s1-52 and flips to pressed.
    const lockButton = await screen.findByRole("button", { name: "Lock still" });
    expect(lockButton).toHaveAttribute("aria-pressed", "false");
    fireEvent.click(lockButton);
    await vi.waitFor(() =>
      expect(v2Recorder.callsOf("PATCH /api/v2/admin/items/{id}/metadata")).toHaveLength(1),
    );
    const patchCall = v2Recorder.callsOf("PATCH /api/v2/admin/items/{id}/metadata")[0];
    expect(patchCall?.path).toBe("/api/v2/admin/items/ep-s1-52/metadata");
    expect(patchCall?.body).toEqual({ lock_fields: [FIELD_STILL] });
    await vi.waitFor(() =>
      expect(screen.getByRole("button", { name: "Lock still" })).toHaveAttribute(
        "aria-pressed",
        "true",
      ),
    );
  });

  it("moves focus to the Episodes heading after footer paging and restores search focus on clear", async () => {
    const { client } = setupSeries({ episodeCount: 120, preloadSeasonCache: true });

    render(
      <QueryClientProvider client={client}>
        <ItemWorkspace id="series-1" initialSeason={1} />
      </QueryClientProvider>,
    );

    const heading = await screen.findByRole("heading", { name: "Episodes" });
    const nextButtons = screen.getAllByRole("button", { name: "Next page" });
    expect(nextButtons).toHaveLength(2);
    const footerNext = nextButtons[1]!;

    footerNext.focus();
    fireEvent.click(footerNext);

    expect(screen.getByText("Story Arc 51")).toBeInTheDocument();
    expect(heading).toHaveFocus();

    const searchInput = screen.getByRole("searchbox", { name: "Search" });
    fireEvent.change(searchInput, { target: { value: "115" } });
    expect(await screen.findByText("Story Arc 115")).toBeInTheDocument();

    const clearButton = screen.getByRole("button", { name: "Clear search" });
    clearButton.focus();
    fireEvent.click(clearButton);

    expect(searchInput).toHaveValue("");
    expect(searchInput).toHaveFocus();
  });
});
