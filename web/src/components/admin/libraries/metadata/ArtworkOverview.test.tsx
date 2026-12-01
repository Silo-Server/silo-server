import { fireEvent, render, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { ItemDetail, Season } from "@/api/types";
import { FIELD_BACKDROP, FIELD_IMAGES, FIELD_POSTER } from "@/components/EditMetadataDialog.form";
import { FloatingSaveBarSlot } from "@/components/FloatingSaveBar";
import { ArtworkOverview } from "./ArtworkOverview";
import { useRefreshItemMetadata } from "@/hooks/queries/items";

const v2Api = vi.hoisted(() => ({ v2: vi.fn() }));
const realtimeActions = vi.hoisted(() => ({ awaitAdminJob: vi.fn() }));
const catalogApi = vi.hoisted(() => ({
  fetchCatalogItemDetail: vi.fn(),
  fetchCatalogSeriesSeasons: vi.fn(),
}));
const imageApi = vi.hoisted(() => ({
  getAdminItemImages: vi.fn(),
  applyAdminItemImage: vi.fn(),
  uploadAdminItemImage: vi.fn(),
}));

vi.mock("@/api/v2/request", () => v2Api);
vi.mock("@/contexts/RealtimeEventsContext", () => ({
  useRealtimeEventsActions: () => realtimeActions,
}));
vi.mock("@/hooks/queries/catalogRead", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/queries/catalogRead")>();
  const { useQuery } = await import("@tanstack/react-query");
  const { catalogKeys } = await import("@/hooks/queries/keys");
  return {
    ...actual,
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
  };
});
vi.mock("@/api/v2/adminImages", () => imageApi);

const series = {
  content_id: "series-1",
  type: "series",
  title: "Grimsburg",
  poster_url: "/series-poster.jpg",
  locked_fields: [],
} as unknown as ItemDetail;

const season1Summary = {
  content_id: "season-1",
  season_number: 1,
  title: "Season 1",
  episode_count: 3,
} as unknown as Season;

const season1Detail = {
  content_id: "season-1",
  type: "season",
  series_id: "series-1",
  season_number: 1,
  title: "Season 1",
  poster_url: "/s1-poster.jpg",
  backdrop_url: "/s1-backdrop.jpg",
  locked_fields: [],
} as unknown as ItemDetail;

function renderOverview(item: ItemDetail = series, extra?: React.ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  render(
    <QueryClientProvider client={client}>
      <FloatingSaveBarSlot variant="docked">
        <ArtworkOverview item={item} />
        {extra}
      </FloatingSaveBarSlot>
    </QueryClientProvider>,
  );
  return client;
}

describe("ArtworkOverview", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    catalogApi.fetchCatalogSeriesSeasons.mockResolvedValue({ seasons: [season1Summary] });
    catalogApi.fetchCatalogItemDetail.mockResolvedValue(season1Detail);
    imageApi.getAdminItemImages.mockResolvedValue({
      images: [
        {
          provider_id: "tmdb",
          url: "/p1.jpg",
          original_url: "tmdb://p1.jpg",
          type: "poster",
          language: "en",
        },
        {
          provider_id: "tmdb",
          url: "/b1.jpg",
          original_url: "tmdb://b1.jpg",
          type: "backdrop",
          language: "en",
        },
      ],
      current: {},
    });
  });

  it("confirms before switching slots or moving to a season with an unapplied image", async () => {
    renderOverview();
    const posterChoices = await screen.findAllByRole("button", { name: /TMDB/ });
    fireEvent.click(posterChoices[0]!);
    await screen.findByRole("region", { name: "Unsaved changes to Grimsburg" });

    // Switching to Backdrop prompts; cancelling keeps the poster selection.
    fireEvent.click(screen.getByRole("button", { name: /^Backdrop/ }));
    const confirmSlot = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirmSlot).getByRole("button", { name: "Cancel" }));
    expect(
      screen.getByRole("region", { name: "Unsaved changes to Grimsburg" }),
    ).toBeInTheDocument();

    // Switching to a season slot also prompts; confirming discards and switches.
    const seasonPosterBtn = await screen.findByRole("button", { name: /^Season 1.*Poster/ });
    fireEvent.click(seasonPosterBtn);
    const confirmSeason = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirmSeason).getByRole("button", { name: "Discard" }));

    expect(screen.queryByRole("region", { name: /Unsaved changes/ })).not.toBeInTheDocument();
    expect(seasonPosterBtn).toHaveAttribute("aria-current", "true");
  });

  it("shows a retryable error instead of an infinite spinner when season detail fails", async () => {
    catalogApi.fetchCatalogItemDetail
      .mockRejectedValueOnce(new Error("boom"))
      .mockResolvedValue(season1Detail);

    renderOverview();
    const seasonPosterBtn = await screen.findByRole("button", { name: /^Season 1.*Poster/ });
    fireEvent.click(seasonPosterBtn);

    const retryButtons = await screen.findAllByRole("button", { name: "Try again" });
    expect(retryButtons.length).toBeGreaterThan(0);

    fireEvent.click(retryButtons[retryButtons.length - 1]!);
    await vi.waitFor(() => expect(catalogApi.fetchCatalogItemDetail).toHaveBeenCalledTimes(2));
    expect(await screen.findAllByRole("button", { name: /TMDB/ })).toHaveLength(1);
  });

  it("names season poster and backdrop controls distinctly and reflects season Images lock", async () => {
    catalogApi.fetchCatalogItemDetail.mockResolvedValue({
      ...season1Detail,
      locked_fields: [FIELD_IMAGES],
    });

    renderOverview();
    const lockPoster = await screen.findByRole("button", { name: "Lock Season 1 Poster" });
    const lockBackdrop = await screen.findByRole("button", { name: "Lock Season 1 Backdrop" });

    await vi.waitFor(() => expect(lockPoster).toHaveAttribute("aria-pressed", "true"));
    expect(lockPoster).toBeDisabled();
    expect(lockBackdrop).toHaveAttribute("aria-pressed", "true");
    expect(lockBackdrop).toBeDisabled();
  });

  it("disables lock toggles while Reset to Provider is running for the item", async () => {
    let finishReset!: () => void;
    v2Api.v2.mockImplementation(
      () =>
        new Promise((_resolve, reject) => {
          finishReset = () => reject(new Error("done"));
        }),
    );

    function ResetTrigger() {
      const refresh = useRefreshItemMetadata();
      return (
        <button type="button" onClick={() => refresh.mutate({ item: series, mode: "reset" })}>
          Trigger Reset
        </button>
      );
    }

    renderOverview(series, <ResetTrigger />);
    const lockPoster = await screen.findByRole("button", { name: "Lock Poster" });
    expect(lockPoster).toBeEnabled();

    fireEvent.click(screen.getByRole("button", { name: "Trigger Reset" }));
    await vi.waitFor(() => expect(lockPoster).toBeDisabled());

    finishReset();
    await vi.waitFor(() => expect(lockPoster).toBeEnabled());
  });

  it("retains a saved slot lock and viewer play target even if the follow-up detail refetch fails", async () => {
    catalogApi.fetchCatalogItemDetail
      .mockResolvedValueOnce({
        ...season1Detail,
        play_content_id: "ep-next",
        play_season_number: 1,
      })
      .mockRejectedValue(new Error("refetch failed"));
    v2Api.v2.mockImplementation(
      async (_op: string, args: { body: { locked_fields?: number[] } }) => ({
        content_id: "season-1",
        type: "season",
        series_id: "series-1",
        season_number: 1,
        title: "Season 1",
        poster_url: "/s1-poster.jpg",
        backdrop_url: "/s1-backdrop.jpg",
        locked_fields: args.body.locked_fields ?? [],
        cast: [],
        crew: [],
        versions: [],
        subtitles: [],
        genres: [],
        ratings: [],
      }),
    );

    const client = renderOverview();
    const lockPoster = await screen.findByRole("button", { name: "Lock Season 1 Poster" });
    const lockBackdrop = await screen.findByRole("button", { name: "Lock Season 1 Backdrop" });

    fireEvent.click(lockPoster);
    await vi.waitFor(() => expect(lockPoster).toHaveAttribute("aria-pressed", "true"));
    await vi.waitFor(() => expect(lockBackdrop).toBeEnabled());

    // Viewer-resolved play target stays intact when the admin PATCH omits it.
    expect(
      client.getQueryData<ItemDetail>(["catalog", "items", "season-1", "detail", "default"]),
    ).toMatchObject({
      play_content_id: "ep-next",
      play_season_number: 1,
    });

    fireEvent.click(lockBackdrop);
    await vi.waitFor(() => expect(v2Api.v2).toHaveBeenCalledTimes(2));
    expect(v2Api.v2).toHaveBeenNthCalledWith(
      2,
      "PATCH /api/v2/admin/items/{id}/metadata",
      expect.objectContaining({
        path: { id: "season-1" },
        body: { locked_fields: [FIELD_POSTER, FIELD_BACKDROP] },
      }),
    );
  });
});
