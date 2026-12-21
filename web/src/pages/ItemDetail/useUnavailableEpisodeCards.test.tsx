import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { EpisodeListItem, ItemDetail } from "@/api/types";
import { formatDate } from "@/lib/datetime";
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

// Four aired episodes in a row (folded into a stack) and one untitled upcoming episode.
const inOrder = [
  ...[4, 5, 6, 7].map((n) => episode(n, `2005-04-0${n}`)),
  { ...episode(9, "2999-01-01"), title: "" },
];
const fixture = vi.hoisted(() => ({
  missing: [] as EpisodeListItem[],
  detailReads: [] as (string | undefined)[],
}));
const date = (airDate: string) => formatDate(airDate, "medium");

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
  useCatalogItemUnavailableEpisodes: () => fixture.missing,
  useCatalogItemDetail: (id: string | undefined) => {
    fixture.detailReads.push(id);
    return { data: id ? { poster_url: "/series-poster.webp" } : undefined };
  },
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
vi.mock("./usePluginSeasonRequest", () => ({
  usePluginSeasonRequest: (request: unknown) => request,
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

function Grid({
  item = season,
  episodeLabels,
}: {
  item?: ItemDetail & { type: "season" };
  episodeLabels?: string;
}) {
  const cards = useUnavailableEpisodeCards(
    item,
    [episode(1), episode(8)],
    false,
    undefined,
    episodeLabels,
  );
  return (
    <>
      {cards.map((card) => (
        <div key={card.key}>{card.node}</div>
      ))}
    </>
  );
}

beforeEach(() => {
  fixture.missing = inOrder;
  fixture.detailReads = [];
});

afterEach(() => {
  cleanup();
  mocks.state = "none";
  mocks.pending = false;
  mocks.request.mockReset();
  mocks.enabled = [];
  mocks.spoilers = { hideImages: false, hideOverviews: false };
});

describe("useUnavailableEpisodeCards", () => {
  it("offers a request when an open season crosses local midnight", () => {
    vi.useFakeTimers();
    try {
      vi.setSystemTime(new Date(2026, 2, 8, 23, 59, 59));
      fixture.missing = [episode(3, "2026-03-08")];
      mocks.state = "requestable";
      render(<Grid />);
      expect(mocks.enabled.at(-1)).toBe(false);
      act(() => vi.advanceTimersByTime(1000));
      expect(mocks.enabled.at(-1)).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not take focus again when a folded card returns after a failed read", () => {
    const { rerender } = render(<Grid />);
    fireEvent.click(screen.getByRole("button", { name: /4 missing episodes/ }));
    fireEvent.click(screen.getAllByRole("button", { name: /^Fold 4 missing/ })[0]!);
    fixture.missing = [];
    rerender(<Grid />);
    expect(document.activeElement).toBe(document.body);
    fixture.missing = inOrder;
    rerender(<Grid />);
    expect(document.activeElement).toBe(document.body);
  });

  it.each([0, 1])("moves focus back to the stack when Fold button %i folds the run", (index) => {
    render(<Grid />);
    fireEvent.click(screen.getByRole("button", { name: /4 missing episodes/ }));
    const fold = screen.getAllByRole("button", { name: /^Fold 4 missing/ })[index]!;
    fold.focus();
    fireEvent.click(fold);
    expect(document.activeElement).toBe(screen.getByRole("button", { name: /4 missing episodes/ }));
  });

  it.each([/4 missing episodes/, /^Show all$/])(
    "moves focus to the leading Fold button when %s unfolds the stack",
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

  it("captions a stack with its episode range and announces the count on the Fold button", () => {
    render(<Grid />);
    expect(screen.getByText("S01E04–E07")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: /4 missing episodes/ }));
    const [fold] = screen.getAllByRole("button", { name: "Fold 4 missing episodes" });
    expect(fold!.textContent).toBe("Fold4 missing episodes");
  });

  // The series' detail is read only for the poster a gap card falls back to:
  // a season with its own poster, or with no gap cards, never reads it.
  it.each([
    { name: "a season without a poster", item: season, missing: inOrder, reads: true },
    {
      name: "a season with its own poster",
      item: { ...season, poster_url: "/season-poster.webp" },
      missing: inOrder,
      reads: false,
    },
    { name: "a season with no gap cards", item: season, missing: [], reads: false },
  ])("reads the series' detail for $name only when a card needs its poster", (row) => {
    fixture.missing = row.missing;
    render(<Grid item={row.item} />);
    expect(fixture.detailReads.includes("series-1")).toBe(row.reads);
  });

  // A still the server could not cache comes from the metadata provider,
  // which a viewer's network may block: a failed image steps down the art order.
  it("falls back to the next art when an image fails to load", () => {
    const { container } = render(<Grid />);
    const still = container.querySelector('img[src*="/still-9"]');
    expect(still).not.toBeNull();
    fireEvent.error(still!);
    const posters = container.querySelectorAll('img[src="/series-poster.webp"]');
    expect(posters.length).toBeGreaterThan(0);
    expect(container.querySelector('img[src*="/still-9"]')).toBeNull();
    posters.forEach((poster) => fireEvent.error(poster));
    expect(container.querySelector('img[src="/series-poster.webp"]')).toBeNull();
  });

  it("reads the series poster only while the season's own poster fails to load", () => {
    const { container, rerender } = render(
      <Grid item={{ ...season, poster_url: "/season-poster.webp" }} />,
    );
    expect(fixture.detailReads.includes("series-1")).toBe(false);
    fireEvent.error(container.querySelector('img[src*="/still-9"]')!);
    fireEvent.error(container.querySelector('img[src="/season-poster.webp"]')!);
    expect(fixture.detailReads.includes("series-1")).toBe(true);
    expect(container.querySelector('img[src="/series-poster.webp"]')).not.toBeNull();

    // An edited season poster replaces the failed one: the series' read stops.
    fixture.detailReads = [];
    rerender(<Grid item={{ ...season, poster_url: "/season-poster-2.webp" }} />);
    expect(fixture.detailReads.at(-1)).toBeUndefined();
    expect(container.querySelector('img[src="/season-poster-2.webp"]')).not.toBeNull();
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

  // A series labeled by air date (a sports league numbered S2026E296) names
  // its gap cards by date, as its playable cards do; others keep SxxEyy.
  it.each([
    {
      labels: undefined,
      stackCaption: "S01E04–E07",
      stackName: "4 missing episodes, S01E04 to S01E07. Show all.",
      missingName: `S01E04 · Episode 4, missing, aired ${date("2005-04-04")}`,
      upcomingName: `S01E09, airs ${date("2999-01-01")}`,
    },
    {
      labels: "air_date",
      stackCaption: `${date("2005-04-04")} – ${date("2005-04-07")}`,
      stackName: `4 missing episodes, ${date("2005-04-04")} to ${date("2005-04-07")}. Show all.`,
      missingName: `Episode 4, missing, aired ${date("2005-04-04")}`,
      upcomingName: `${date("2999-01-01")}, airs ${date("2999-01-01")}`,
    },
  ])("labels gap cards for episode labels $labels", (row) => {
    render(<Grid episodeLabels={row.labels} />);
    expect(screen.getByText(row.stackCaption)).toBeTruthy();
    expect(screen.getByRole("group", { name: row.upcomingName })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: row.stackName }));
    expect(screen.getByRole("group", { name: row.missingName })).toBeTruthy();
    if (row.labels) expect(document.body.textContent).not.toMatch(/S\d\dE\d\d/);
  });

  // A postponed game airs after the ones numbered after it, and a match day
  // can hold several games: the stack spans the earliest to the latest date.
  it.each([
    {
      name: "out of order",
      dates: ["2005-04-06", "2005-04-04", "2005-04-07", "2005-04-05"],
      caption: `${date("2005-04-04")} – ${date("2005-04-07")}`,
      label: `4 missing episodes, ${date("2005-04-04")} to ${date("2005-04-07")}. Show all.`,
    },
    {
      name: "on one day",
      dates: ["2005-04-04", "2005-04-04", "2005-04-04", "2005-04-04"],
      caption: date("2005-04-04"),
      label: `4 missing episodes, ${date("2005-04-04")}. Show all.`,
    },
  ])("captions an air-date stack whose games aired $name by their dates", (row) => {
    fixture.missing = [...[4, 5, 6, 7].map((n, i) => episode(n, row.dates[i])), inOrder[4]!];
    render(<Grid episodeLabels="air_date" />);
    expect(screen.getByText(row.caption)).toBeTruthy();
    expect(screen.getByRole("button", { name: row.label })).toBeTruthy();
  });

  // A season dropped at once: the run keeps its episode range but names its
  // one air date once.
  it("names a numbered run that aired on one day by that date once", () => {
    fixture.missing = [...[4, 5, 6, 7].map((n) => episode(n, "2005-04-04")), inOrder[4]!];
    render(<Grid />);
    expect(screen.getByText("S01E04–E07")).toBeTruthy();
    expect(screen.getByText(`Aired ${date("2005-04-04")}`)).toBeTruthy();
    expect(
      screen.getByRole("button", { name: "4 missing episodes, S01E04 to S01E07. Show all." }),
    ).toBeTruthy();
  });
});
