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
  seasonNumber: 1,
  pending: false,
  mutate: vi.fn(),
}));

vi.mock("@/hooks/queries/catalogRead", () => ({
  useCatalogItemUnavailableEpisodes: () => missing,
  useCatalogItemDetail: () => ({ data: { tmdb_id: "1416" } }),
}));
vi.mock("@/hooks/queries/useRequests", () => ({
  useCreateMediaRequest: () => ({ mutate: mocks.mutate, isPending: mocks.pending }),
  useRequestMediaDetail: () => ({
    data: mocks.requestable
      ? {
          media_type: "series",
          tmdb_id: 1416,
          title: "Series",
          request: { requestable: true },
          seasons: [
            { season_number: mocks.seasonNumber, availability: "partial", requested: false },
          ],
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

function Grid({ item = season }: { item?: ItemDetail & { type: "season" } }) {
  const cards = useUnavailableEpisodeCards(item, [episode(1), episode(8)], false);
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
  mocks.seasonNumber = 1;
  mocks.pending = false;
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

  it.each([/4 missing episodes/, /^Show all$/])(
    "moves focus to the leading Fold card when %s unfolds the stack",
    (name) => {
      render(<Grid />);
      const opener = screen.getByRole("button", { name });
      opener.focus();
      fireEvent.click(opener);
      expect(document.activeElement).toBe(
        screen.getAllByRole("button", { name: /^Fold 4 missing/ })[0],
      );
    },
  );

  it("folds stacks back when the page moves to another season", () => {
    const { rerender } = render(<Grid />);
    fireEvent.click(screen.getByRole("button", { name: /4 missing episodes/ }));
    expect(screen.getAllByRole("button", { name: /^Fold 4 missing/ })).toHaveLength(2);
    rerender(<Grid item={{ ...season, content_id: "season-2" }} />);
    rerender(<Grid />);
    expect(screen.queryAllByRole("button", { name: /^Fold 4 missing/ })).toHaveLength(0);
    expect(document.activeElement).toBe(document.body);
  });

  it("shows the season as requested once the request succeeds, before the detail refreshes", () => {
    mocks.requestable = true;
    mocks.mutate.mockImplementation(
      (_input: unknown, options?: { onSuccess?: () => void; onSettled?: () => void }) => {
        options?.onSuccess?.();
        options?.onSettled?.();
      },
    );
    render(<Grid />);
    fireEvent.click(screen.getByRole("button", { name: "Request" }));
    expect(screen.queryByRole("button", { name: "Request" })).toBeNull();
    expect(screen.getByText("Requested")).toBeTruthy();
    expect(mocks.mutate).toHaveBeenCalledTimes(1);
  });

  it("reads Requesting… while the season request is being sent", () => {
    mocks.requestable = true;
    mocks.pending = true;
    render(<Grid />);
    expect(screen.getByRole("button", { name: "Requesting…" })).toBeTruthy();
  });

  it("captions a stack with its episode range and titles Fold cards above the count", () => {
    render(<Grid />);
    expect(screen.getByText("S01E04–E07")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: /4 missing episodes/ }));
    const [fold] = screen.getAllByRole("button", { name: "Fold 4 missing episodes" });
    expect(fold!.textContent).toBe("Fold 4 missing episodes");
  });

  it("names the specials season in the request hint", () => {
    mocks.requestable = true;
    mocks.seasonNumber = 0;
    render(<Grid item={{ ...season, season_number: 0 }} />);
    expect(screen.getByRole("button", { name: "Request" }).getAttribute("title")).toContain(
      "Specials",
    );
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
