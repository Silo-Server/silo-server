import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";
import SeriesContent from "./SeriesContent";
import { makeItemDetail } from "./itemDetail.test-support";

const reads = vi.hoisted(() => ({
  seasons: { data: undefined as unknown, isLoading: false, isPending: false, isFetching: false },
  unavailable: { seasons: [] as unknown[], pending: false },
}));

vi.mock("./SeasonCarousel", () => ({
  default: ({ unavailable }: { unavailable: { season_number: number }[] }) => (
    <ul>
      {unavailable.map((season) => (
        <li key={season.season_number}>{`unavailable season ${season.season_number}`}</li>
      ))}
    </ul>
  ),
}));
vi.mock("./DetailHero", () => ({ default: () => null }));
vi.mock("./components/SeasonEpisodeGrid", () => ({ default: () => null }));
vi.mock("./components/MediaUserActionBar", () => ({ default: () => null }));
vi.mock("@/components/CastCarousel", () => ({ default: () => null }));
vi.mock("@/components/RecommendationGrid", () => ({ default: () => null }));
vi.mock("@/components/collections/ItemCollectionsRow", () => ({ default: () => null }));
vi.mock("@/components/EpisodeOrderSummary", () => ({ default: () => null }));
vi.mock("@/pages/watchtogether/DetailWatchTogether", () => ({
  useSeriesDetailWatchTogether: () => ({ menu: undefined, sheet: null }),
}));
vi.mock("@/hooks/queries/episodes", () => ({
  useSeasons: () => reads.seasons,
  useItemEpisodes: () => ({ data: undefined, isLoading: false, error: null }),
}));
vi.mock("@/hooks/queries/catalogRead", () => ({
  useCatalogSeriesUnavailableSeasons: () => reads.unavailable,
}));
vi.mock("./useEpisodePlaybackList", () => ({
  useEpisodePlaybackList: () => ({ episodes: [], pending: false }),
}));
vi.mock("./useUnavailableEpisodeCards", () => ({ useUnavailableEpisodeCards: () => [] }));
vi.mock("@/hooks/queries/recommendations", () => ({
  useSimilarItems: () => ({ data: undefined, isLoading: false }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useLibraryCapabilities: () => ({ data: undefined }),
}));
vi.mock("@/hooks/queries/shuffles", () => ({ useStartShuffle: () => ({ startShuffle: vi.fn() }) }));
vi.mock("@/hooks/queries/items", () => ({
  useRefreshItemMetadata: () => ({ mutate: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/useCanRequest", () => ({ useMissingSeasonsRequestable: () => false }));
vi.mock("@/hooks/useAmbientColor", () => ({ useAmbientColor: () => undefined }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: { role: "user", permissions: [] } }),
}));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => false }));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p-1", is_primary: true } }),
}));
const translation = vi.hoisted(() => ({ targets: [] as unknown[] }));
vi.mock("@/hooks/useOnViewTranslation", () => ({
  useOnViewTranslation: (target: unknown) => {
    translation.targets.push(target);
    return { translating: false, onTranslate: undefined };
  },
}));

describe("SeriesContent season row", () => {
  it("shows the missing seasons when the library seasons read failed with nothing cached", () => {
    // The normal seasons read failed; the unavailable-seasons read answered.
    reads.seasons = { data: undefined, isLoading: false, isPending: false, isFetching: false };
    reads.unavailable = {
      seasons: [{ content_id: "season-3", season_number: 3, state: "missing" }],
      pending: false,
    };
    const item = makeItemDetail("series", { content_id: "series-1", title: "Series" });
    render(
      <MemoryRouter>
        <SeriesContent item={item as Parameters<typeof SeriesContent>[0]["item"]} />
      </MemoryRouter>,
    );
    expect(screen.getByText("unavailable season 3")).toBeInTheDocument();
  });

  // Until the missing-seasons read answers, the page may still show the season
  // picker rather than the single season's episodes, so it translates nothing.
  it("starts no single-season translation while the missing seasons are still loading", () => {
    reads.seasons = {
      data: { seasons: [{ content_id: "season-1", season_number: 1 }] },
      isLoading: false,
      isPending: false,
      isFetching: false,
    };
    reads.unavailable = { seasons: [], pending: true };
    translation.targets = [];
    const item = makeItemDetail("series", { content_id: "series-1", title: "Series" });
    render(
      <MemoryRouter>
        <SeriesContent item={item as Parameters<typeof SeriesContent>[0]["item"]} />
      </MemoryRouter>,
    );
    expect(translation.targets).not.toContainEqual(
      expect.objectContaining({ content_id: "season-1" }),
    );
  });
});
