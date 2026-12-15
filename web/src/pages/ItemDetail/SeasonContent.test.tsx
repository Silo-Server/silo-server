import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider, onlineManager } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { EpisodeListItem } from "@/api/types";
import { V2ProblemError, V2TimeoutError } from "@/api/v2/request";
import { catalogKeys } from "@/hooks/queries/keys";
import SeasonContent from "./SeasonContent";
import { makeItemDetail } from "./itemDetail.test-support";

const fetchEpisodes = vi.hoisted(() => vi.fn());

vi.mock(import("@/api/v2/request"), async (importOriginal) => ({
  ...(await importOriginal()),
  v2: fetchEpisodes,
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
  default: ({ episodes, isLoading }: { episodes: EpisodeListItem[]; isLoading: boolean }) =>
    isLoading ? (
      <p>Loading episodes</p>
    ) : episodes.length === 0 ? (
      <p>No episodes</p>
    ) : (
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

function renderSeason() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <SeasonContent item={season} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return client;
}

afterEach(() => {
  cleanup();
  fetchEpisodes.mockReset();
  onlineManager.setOnline(true);
});

describe("SeasonContent", () => {
  it("keeps the season on screen when its episodes fail, and Try again loads them", async () => {
    fetchEpisodes
      .mockRejectedValueOnce(new Error("Internal error"))
      .mockResolvedValueOnce({ items: [{ content_id: "episode-1", title: "Pilot" }] });

    renderSeason();

    const retry = await screen.findByRole("button", { name: "Try again" });
    expect(screen.getByRole("heading", { name: "Example Series" })).toBeTruthy();

    fireEvent.click(retry);

    expect(await screen.findByText("Pilot")).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Example Series" })).toBeTruthy();
  });

  it("does not call the season empty while a retry waits for the connection", async () => {
    fetchEpisodes
      .mockRejectedValueOnce(new Error("Internal error"))
      .mockResolvedValueOnce({ items: [{ content_id: "episode-1", title: "Pilot" }] });
    renderSeason();

    const retry = await screen.findByRole("button", { name: "Try again" });
    act(() => onlineManager.setOnline(false));
    fireEvent.click(retry);

    expect(await screen.findByText("Loading episodes")).toBeTruthy();
    expect(screen.queryByText("No episodes")).toBeNull();

    act(() => onlineManager.setOnline(true));
    expect(await screen.findByText("Pilot")).toBeTruthy();
  });

  it("offers a retry when a refresh fails with no episodes to keep on screen", async () => {
    fetchEpisodes
      .mockResolvedValueOnce({ items: [] })
      .mockRejectedValueOnce(new Error("Internal error"))
      .mockResolvedValueOnce({ items: [{ content_id: "episode-1", title: "Pilot" }] });
    const client = renderSeason();
    expect(await screen.findByText("No episodes")).toBeTruthy();

    await act(() => client.refetchQueries());
    const retry = await screen.findByRole("button", { name: "Try again" });
    expect(screen.queryByText("No episodes")).toBeNull();

    fireEvent.click(retry);
    expect(await screen.findByText("Pilot")).toBeTruthy();
  });

  it("keeps episodes hidden after a 404 until a retry succeeds", async () => {
    fetchEpisodes
      .mockResolvedValueOnce({ items: [{ content_id: "episode-1", title: "Pilot" }] })
      .mockRejectedValueOnce(new Error("Internal error"))
      .mockRejectedValueOnce(
        new V2ProblemError("GET /api/v2/catalog/items/{id}/episodes", {
          type: "https://silo.example/problems/not_found",
          title: "Not found",
          status: 404,
          detail: "Not found",
          instance: "/api/v2/catalog/items/season-1/episodes",
        }),
      )
      .mockRejectedValueOnce(new V2TimeoutError("GET /api/v2/catalog/items/{id}/episodes", 30000))
      .mockResolvedValueOnce({ items: [{ content_id: "episode-2", title: "Return" }] });
    const client = renderSeason();
    // The season detail the item page shows; a 404 must send the page back to it.
    const seasonKey = catalogKeys.itemDetail(season.content_id);
    client.setQueryDefaults(seasonKey, { queryFn: () => season });
    client.setQueryData(seasonKey, season);
    expect(await screen.findByText("Pilot")).toBeTruthy();

    await act(() => client.refetchQueries());
    // Let the query deliver the failure before checking the list stayed.
    await act(() => new Promise((resolve) => setTimeout(resolve, 0)));
    expect(screen.getByText("Pilot")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    expect(client.getQueryState(seasonKey)?.isInvalidated).toBe(false);

    await act(() => client.refetchQueries());
    const retry = await screen.findByRole("button", { name: "Try again" });
    expect(screen.queryByText("Pilot")).toBeNull();
    await waitFor(() => expect(client.getQueryState(seasonKey)?.isInvalidated).toBe(true));

    // A second click before the timeout settles must not replace that request.
    fireEvent.click(retry);
    fireEvent.click(retry);
    await screen.findByText(/server isn't responding/i);
    expect(screen.queryByText("Pilot")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByText("Return")).toBeTruthy();
  });
});
