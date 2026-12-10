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
    still_url: `/still-${n}.webp`,
    still_is_episode_still: true,
  } as EpisodeListItem;
}

const missing = [4, 5, 6, 7].map((n) => episode(n));

const mocks = vi.hoisted(() => ({
  state: "none" as "none" | "requested" | "requestable" | "followable",
  pending: false,
  following: false,
  toggle: vi.fn(),
  request: vi.fn(),
  enabled: [] as boolean[],
  spoilers: { hideImages: false, hideOverviews: false } as {
    hideImages: boolean;
    hideOverviews: boolean;
    unresolved?: boolean;
  },
}));

vi.mock("@/hooks/queries/catalogRead", () => ({
  useCatalogItemUnavailableEpisodes: () => missing,
  useCatalogItemDetail: () => ({ data: { poster_url: "" } }),
}));
vi.mock("@/hooks/queries/useRequests", () => ({
  useSeasonRequest: (_season: unknown, _libraryId: unknown, enabled: boolean) => {
    mocks.enabled.push(enabled);
    if (mocks.state === "followable") {
      return {
        kind: "followable",
        following: mocks.following,
        pending: mocks.pending,
        toggle: mocks.toggle,
      };
    }
    return mocks.state === "requestable"
      ? { kind: "requestable", pending: mocks.pending, request: mocks.request }
      : { kind: mocks.state };
  },
}));
vi.mock("@/hooks/useEpisodeSpoilerPrefs", () => ({
  useEpisodeSpoilerPrefs: () => mocks.spoilers,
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
  mocks.state = "none";
  mocks.pending = false;
  mocks.request.mockReset();
  mocks.enabled = [];
  mocks.spoilers = { hideImages: false, hideOverviews: false };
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

  it("offers the season request on missing cards and sends it from the chip", () => {
    mocks.state = "requestable";
    render(<Grid />);
    expect(mocks.enabled).not.toContain(false);
    // Screen readers announce the season the chip requests; title= alone is
    // not reliably exposed, so the hint is a described-by element.
    const chip = screen.getByRole("button", { name: "Request" });
    const hint = document.getElementById(chip.getAttribute("aria-describedby") ?? "");
    expect(hint?.textContent).toContain("Season 1");
    fireEvent.click(chip);
    expect(mocks.request).toHaveBeenCalledTimes(1);
  });

  it("reads Requested when the season is requested", () => {
    mocks.state = "requested";
    render(<Grid />);
    expect(screen.queryByRole("button", { name: "Request" })).toBeNull();
    expect(screen.getAllByText("Requested").length).toBeGreaterThan(0);
  });

  it("offers Notify me on someone else's request and Notifying once followed", () => {
    mocks.state = "followable";
    mocks.following = false;
    const { unmount } = render(<Grid />);
    const chip = screen.getByRole("button", { name: "Notify me" });
    const hint = document.getElementById(chip.getAttribute("aria-describedby") ?? "");
    expect(hint?.textContent).toContain("Season 1");
    fireEvent.click(chip);
    expect(mocks.toggle).toHaveBeenCalledTimes(1);
    unmount();
    mocks.following = true;
    render(<Grid />);
    expect(screen.getByRole("button", { name: "Notifying", pressed: true })).toBeTruthy();
  });

  it("reads Requesting… while the season request is being sent", () => {
    mocks.state = "requestable";
    mocks.pending = true;
    render(<Grid />);
    expect(screen.getByRole("button", { name: "Requesting…" })).toBeTruthy();
  });

  it("captions a stack with its episode range and titles Fold cards above the count", () => {
    render(<Grid />);
    expect(screen.getByText("S01E04–E07")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: /4 missing episodes/ }));
    const [fold] = screen.getAllByRole("button", { name: "Fold 4 missing episodes" });
    expect(fold!.textContent).toBe("Fold4 missing episodes");
  });

  it("shows no episode still until the profile's spoiler settings have loaded", () => {
    mocks.spoilers = { hideImages: false, hideOverviews: false, unresolved: true };
    const { container, unmount } = render(<Grid />);
    expect(container.querySelector('img[src*="/still-4"]')).toBeNull();
    unmount();
    mocks.spoilers = { hideImages: false, hideOverviews: false, unresolved: false };
    const loaded = render(<Grid />);
    expect(loaded.container.querySelector('img[src*="/still-4"]')).not.toBeNull();
  });
});
