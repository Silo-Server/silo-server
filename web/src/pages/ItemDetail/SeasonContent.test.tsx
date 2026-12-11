import { render } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import SeasonContent from "./SeasonContent";
import { makeItemDetail } from "./itemDetail.test-support";

const captured = vi.hoisted(() => ({ actionBarProps: null as Record<string, unknown> | null }));

vi.mock("./components/WatchedActionBar", () => ({
  default: (props: Record<string, unknown>) => {
    captured.actionBarProps = props;
    return null;
  },
}));
vi.mock("./DetailHero", () => ({
  default: ({ actions }: { actions: React.ReactNode }) => <>{actions}</>,
}));
vi.mock("./components/SeasonEpisodeGrid", () => ({ default: () => null }));
vi.mock("@/components/CastCarousel", () => ({ default: () => null }));
vi.mock("@/pages/watchtogether/DetailWatchTogether", () => ({
  useDetailWatchTogether: () => ({ menu: undefined, sheet: null }),
}));
vi.mock("@/hooks/queries/episodes", () => ({
  useItemEpisodes: () => ({ data: { episodes: [] }, isLoading: false, error: null }),
}));
vi.mock("./useEpisodePlaybackList", () => ({
  useEpisodePlaybackList: () => ({ episodes: [], pending: false }),
}));
vi.mock("./useUnavailableEpisodeCards", () => ({ useUnavailableEpisodeCards: () => [] }));
vi.mock("@/hooks/queries/shuffles", () => ({ useStartShuffle: () => ({ startShuffle: vi.fn() }) }));
vi.mock("@/hooks/queries/items", () => ({
  useRefreshItemMetadata: () => ({ mutate: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/useAmbientColor", () => ({ useAmbientColor: () => undefined }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: { role: "admin", permissions: [] } }),
}));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => true }));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { is_primary: true } }),
}));
vi.mock("@/hooks/useOnViewTranslation", () => ({
  useOnViewTranslation: () => ({ translating: false, onTranslate: undefined }),
}));

function renderSeason(episodeCount: number) {
  const item = makeItemDetail("season", {
    content_id: "season-2",
    title: "Season 2",
    season_number: 2,
    series_id: "series-1",
    episode_count: episodeCount,
  });
  render(
    <MemoryRouter>
      <SeasonContent item={item} />
    </MemoryRouter>,
  );
  return captured.actionBarProps;
}

describe("SeasonContent", () => {
  beforeEach(() => {
    captured.actionBarProps = null;
  });

  // The editor's season picker lists only seasons with files, so a missing or
  // upcoming season would open on another season and save to it; a refresh
  // needs a file to scan, so the server answers 409 for one.
  it.each(["onEditMetadata", "onRefresh"])(
    "offers no %s on a season the library has no episodes of",
    (action) => {
      const props = renderSeason(0);
      expect(props?.canCurateMetadata).toBe(true);
      expect(props?.[action]).toBeUndefined();
    },
  );

  it.each(["onEditMetadata", "onRefresh"])(
    "offers %s on a season with library episodes",
    (action) => {
      expect(renderSeason(3)?.[action]).toBeTypeOf("function");
    },
  );
});
