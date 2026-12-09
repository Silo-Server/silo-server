import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { EpisodeListItem, ItemDetail } from "@/api/types";
import { useUnavailableEpisodeCards } from "./useUnavailableEpisodeCards";

function episode(n: number, airDate = "2005-04-01"): EpisodeListItem {
  return {
    content_id: `episode-${n}`,
    season_number: 1,
    episode_number: n,
    title: `Episode ${n}`,
    air_date: airDate,
  } as EpisodeListItem;
}

const missing = [4, 5, 6, 7].map((n) => episode(n));

const mocks = vi.hoisted(() => ({
  requestable: false,
  mutate: vi.fn(),
}));

vi.mock("@/hooks/queries/catalogRead", () => ({
  useCatalogItemUnavailableEpisodes: () => ({ data: { episodes: missing } }),
  useCatalogItemDetail: () => ({ data: { tmdb_id: "1416" } }),
}));
vi.mock("@/hooks/queries/useRequests", () => ({
  useCreateMediaRequest: () => ({ mutate: mocks.mutate, isPending: false }),
  useRequestMediaDetail: () => ({
    data: mocks.requestable
      ? {
          media_type: "series",
          tmdb_id: 1416,
          title: "Series",
          request: { requestable: true },
          seasons: [{ season_number: 1, availability: "partial", requested: false }],
        }
      : undefined,
  }),
}));
vi.mock("@/hooks/useCanRequest", () => ({
  useMissingSeasonsRequestable: () => mocks.requestable,
}));
vi.mock("@/hooks/useEpisodeSpoilerPrefs", () => ({
  useEpisodeSpoilerPrefs: () => ({ hideImages: false, hideOverviews: false }),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));

const season = {
  content_id: "season-1",
  type: "season",
  season_number: 1,
  series_id: "series-1",
} as unknown as ItemDetail & { type: "season" };

function Grid() {
  const cards = useUnavailableEpisodeCards(season, [episode(1), episode(8)], false);
  return (
    <>
      {cards.map((card) => (
        <div key={card.key}>{card.node}</div>
      ))}
    </>
  );
}

afterEach(() => {
  cleanup();
  mocks.requestable = false;
  mocks.mutate.mockReset();
});

describe("useUnavailableEpisodeCards", () => {
  it.each([0, 1])("moves focus back to the stack when Fold card %i folds the run", (index) => {
    render(<Grid />);
    fireEvent.click(screen.getByRole("button", { name: /4 missing episodes/ }));
    const fold = screen.getAllByRole("button", { name: /^Fold 4 missing/ })[index]!;
    fold.focus();
    fireEvent.click(fold);
    expect(document.activeElement).toBe(screen.getByRole("button", { name: /4 missing episodes/ }));
  });

  it("sends one season request for a double click", () => {
    mocks.requestable = true;
    render(<Grid />);
    const chip = screen.getByRole("button", { name: "Request" });
    fireEvent.click(chip);
    fireEvent.click(chip);
    expect(mocks.mutate).toHaveBeenCalledTimes(1);
    expect(mocks.mutate.mock.calls[0]?.[0]).toMatchObject({ seasons: [1] });
  });
});
