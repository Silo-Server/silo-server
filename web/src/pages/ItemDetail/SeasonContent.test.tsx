import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { EpisodeListItem } from "@/api/types";
import SeasonContent from "./SeasonContent";
import { makeItemDetail } from "./itemDetail.test-support";

const fetchEpisodes = vi.hoisted(() => vi.fn());

vi.mock("@/hooks/queries/episodes", () => ({
  useItemEpisodes: (id: string) =>
    useQuery({ queryKey: ["season-episodes", id], queryFn: fetchEpisodes }),
}));
vi.mock("@/hooks/queries/shuffles", () => ({
  useStartShuffle: () => ({ startShuffle: vi.fn() }),
}));
vi.mock("@/hooks/queries/items", () => ({
  useRefreshItemMetadata: () => ({ mutate: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/useAmbientColor", () => ({ useAmbientColor: () => {} }));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: null }) }));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => false }));
vi.mock("@/hooks/useCurrentProfile", () => ({ useCurrentProfile: () => ({ profile: null }) }));
vi.mock("@/hooks/useOnViewTranslation", () => ({
  useOnViewTranslation: () => ({ translating: false, onTranslate: undefined }),
}));
vi.mock("./useEpisodePlaybackList", () => ({
  useEpisodePlaybackList: (_id: string, _libraryId: unknown, episodes: EpisodeListItem[]) => ({
    episodes,
    pending: false,
  }),
}));
vi.mock("@/pages/watchtogether/DetailWatchTogether", () => ({
  useDetailWatchTogether: () => ({ menu: undefined, sheet: null }),
}));
vi.mock("./DetailHero", () => ({
  default: (props: { title: string; context?: ReactNode }) => (
    <header>
      <h1>{props.title}</h1>
      {props.context}
    </header>
  ),
}));
vi.mock("./components/SeasonEpisodeGrid", () => ({
  default: ({ episodes }: { episodes: EpisodeListItem[] }) => (
    <ul>
      {episodes.map((episode) => (
        <li key={episode.content_id}>{episode.title}</li>
      ))}
    </ul>
  ),
}));

const season = makeItemDetail("season", {
  title: "Season 1",
  series_id: "series-1",
  series_title: "Example Series",
  season_number: 1,
  episode_count: 1,
});

afterEach(() => {
  cleanup();
  fetchEpisodes.mockReset();
});

describe("SeasonContent", () => {
  it("keeps the season on screen when its episodes fail, and Try again loads them", async () => {
    fetchEpisodes
      .mockRejectedValueOnce(new Error("Internal error"))
      .mockResolvedValueOnce({ episodes: [{ content_id: "episode-1", title: "Pilot" }] });

    render(
      <QueryClientProvider
        client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
      >
        <MemoryRouter>
          <SeasonContent item={season} />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    const retry = await screen.findByRole("button", { name: "Try again" });
    expect(screen.getByRole("heading", { name: "Example Series" })).toBeTruthy();

    fireEvent.click(retry);

    expect(await screen.findByText("Pilot")).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Example Series" })).toBeTruthy();
  });
});
