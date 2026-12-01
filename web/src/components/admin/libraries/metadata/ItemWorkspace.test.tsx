import { fireEvent, render, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Episode, ItemDetail, Season } from "@/api/types";
import { ItemWorkspace } from "./ItemWorkspace";

const catalogApi = vi.hoisted(() => ({
  fetchCatalogItemDetail: vi.fn(),
  fetchCatalogSeriesSeasons: vi.fn(),
  fetchCatalogSeasonEpisodes: vi.fn(),
}));

vi.mock("@/hooks/queries/catalogRead", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/queries/catalogRead")>();
  const { useQuery } = await import("@tanstack/react-query");
  const { catalogKeys } = await import("@/hooks/queries/keys");
  return {
    ...actual,
    prefetchCatalogItemDetail: vi.fn(),
    useCatalogItemDetail: (id: string | undefined) =>
      useQuery({
        queryKey: catalogKeys.itemDetail(id!),
        queryFn: () => catalogApi.fetchCatalogItemDetail(id!),
        enabled: !!id,
      }),
    useCatalogSeriesSeasons: (seriesId: string | undefined) =>
      useQuery({
        queryKey: catalogKeys.seriesSeasons(seriesId!),
        queryFn: () => catalogApi.fetchCatalogSeriesSeasons(seriesId!),
        enabled: !!seriesId,
      }),
    useCatalogSeasonEpisodes: (seriesId: string | undefined, seasonNum: number | undefined) =>
      useQuery({
        queryKey: catalogKeys.seasonEpisodes(seriesId!, seasonNum!),
        queryFn: () => catalogApi.fetchCatalogSeasonEpisodes(seriesId!, seasonNum!),
        enabled: !!seriesId && seasonNum !== undefined,
      }),
  };
});
vi.mock("@/components/EditMetadataDialog", () => ({
  default: ({ banner }: { banner?: React.ReactNode }) => (
    <div data-testid="episode-edit-dialog">{banner}</div>
  ),
  EditMetadataPanel: () => null,
}));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => true }));

const series = {
  content_id: "series-1",
  type: "series",
  title: "56 Days",
  year: 2026,
  locked_fields: [],
} as unknown as ItemDetail;

const season1Summary = {
  content_id: "season-1",
  season_number: 1,
  title: "Season 1",
  episode_count: 1,
} as unknown as Season;

const season1Detail = {
  content_id: "season-1",
  type: "season",
  series_id: "series-1",
  season_number: 1,
  title: "Season 1",
  locked_fields: [],
} as unknown as ItemDetail;

const episode1 = {
  content_id: "ep-1",
  episode_number: 1,
  title: "Pilot",
  overview: "First episode",
} as unknown as Episode;

function renderWorkspace() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <ItemWorkspace id="series-1" initialSeason={1} />
    </QueryClientProvider>,
  );
  return client;
}

describe("ItemWorkspace error recovery", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    catalogApi.fetchCatalogSeriesSeasons.mockResolvedValue({ seasons: [season1Summary] });
  });

  it("shows retryable error when season detail fails instead of leaving a skeleton", async () => {
    catalogApi.fetchCatalogItemDetail.mockImplementation((id: string) =>
      id === "series-1" ? Promise.resolve(series) : Promise.reject(new Error("season failed")),
    );
    catalogApi.fetchCatalogSeasonEpisodes.mockResolvedValue({ episodes: [episode1] });

    renderWorkspace();
    const alert = await screen.findByRole("alert");
    expect(within(alert).getByRole("button", { name: "Try again" })).toBeInTheDocument();
  });

  it("shows episode error with retry and does not report zero episodes when episodes fail", async () => {
    catalogApi.fetchCatalogItemDetail.mockImplementation((id: string) =>
      id === "series-1" ? Promise.resolve(series) : Promise.resolve(season1Detail),
    );
    catalogApi.fetchCatalogSeasonEpisodes.mockRejectedValue(new Error("episodes failed"));

    renderWorkspace();
    expect(await screen.findByRole("button", { name: "Edit season" })).toBeInTheDocument();
    expect(screen.queryByText("Episodes: 0")).not.toBeInTheDocument();
    const alert = await screen.findByRole("alert");
    expect(within(alert).getByRole("button", { name: "Try again" })).toBeInTheDocument();
  });

  it("shows a retryable error dialog if an episode detail request fails when opening Edit episode", async () => {
    catalogApi.fetchCatalogItemDetail.mockImplementation((id: string) => {
      if (id === "series-1") return Promise.resolve(series);
      if (id === "season-1") return Promise.resolve(season1Detail);
      return Promise.reject(new Error("episode failed"));
    });
    catalogApi.fetchCatalogSeasonEpisodes.mockResolvedValue({ episodes: [episode1] });

    renderWorkspace();
    const editBtn = await screen.findByRole("button", { name: "Edit episode" });
    fireEvent.click(editBtn);

    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByRole("button", { name: "Try again" })).toBeInTheDocument();
    expect(within(dialog).getAllByRole("button", { name: "Close" }).length).toBeGreaterThan(0);
  });

  it("shows a stale-data retry notice in the episode editor and still lock on background refresh failure", async () => {
    const episodeDetail = {
      content_id: "ep-1",
      type: "episode",
      series_id: "series-1",
      season_number: 1,
      episode_number: 1,
      title: "Pilot",
      locked_fields: [],
    } as unknown as ItemDetail;
    let epCalls = 0;
    catalogApi.fetchCatalogItemDetail.mockImplementation((id: string) => {
      if (id === "series-1") return Promise.resolve(series);
      if (id === "season-1") return Promise.resolve(season1Detail);
      epCalls += 1;
      return epCalls === 1
        ? Promise.resolve(episodeDetail)
        : Promise.reject(new Error("refresh failed"));
    });
    catalogApi.fetchCatalogSeasonEpisodes.mockResolvedValue({ episodes: [episode1] });

    const client = renderWorkspace();
    fireEvent.click(await screen.findByRole("button", { name: "Edit episode" }));
    const editor = await screen.findByTestId("episode-edit-dialog");

    // Trigger a failing background refetch while cached episode detail is displayed.
    await client.refetchQueries({ queryKey: ["catalog", "items", "ep-1", "detail", "default"] });
    expect(await within(editor).findByRole("button", { name: "Try again" })).toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: "Try again" }).length).toBeGreaterThanOrEqual(2);
  });
});
