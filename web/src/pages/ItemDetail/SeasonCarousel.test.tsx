import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Season } from "@/api/types";
import type { UnavailableSeason } from "@/hooks/queries/catalogRead";
import SeasonCarousel from "./SeasonCarousel";

const mocks = vi.hoisted(() => ({
  request: vi.fn(),
  calls: [] as { seasonId: string; seriesId?: string | null; enabled: boolean }[],
  // Whether the server refuses the next request for good (a 4xx such as 422).
  refuse: false,
}));

vi.mock("@/hooks/queries/catalogRead", () => ({
  usePrefetchCatalogSeason: () => () => Promise.resolve(),
}));
vi.mock("@/hooks/queries/useRequests", () => ({
  useSeasonRequest: (
    season: { content_id: string; series_id?: string | null; season_number?: number | null },
    _libraryId: unknown,
    enabled: boolean,
    refused?: {
      has: (id: string, body: unknown) => boolean;
      add: (id: string, body: unknown) => void;
    },
  ) => {
    mocks.calls.push({ seasonId: season.content_id, seriesId: season.series_id, enabled });
    // Like the real hook: a disabled read answers nothing, nor does a refused
    // season, and without a shared store a card keeps its own refusals.
    const [own, setOwn] = useState<ReadonlySet<string>>(() => new Set());
    const store = refused ?? {
      has: (id: string, body: unknown) => own.has(`${id} ${JSON.stringify(body)}`),
      add: (id: string, body: unknown) =>
        setOwn((seen) => new Set(seen).add(`${id} ${JSON.stringify(body)}`)),
    };
    if (!enabled || store.has(season.content_id, null)) return { kind: "none" };
    return {
      kind: "requestable",
      pending: false,
      request: () => {
        mocks.request();
        if (mocks.refuse) store.add(season.content_id, null);
      },
    };
  },
  useRefusedSeasons: () => {
    const [refused, setRefused] = useState<ReadonlySet<string>>(() => new Set());
    return {
      has: (id: string, body: unknown) => refused.has(`${id} ${JSON.stringify(body)}`),
      add: (id: string, body: unknown) =>
        setRefused((seen) => new Set(seen).add(`${id} ${JSON.stringify(body)}`)),
    };
  },
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));
vi.mock("@/hooks/useOverlayPrefs", () => ({ useOverlayPrefs: () => ({ prefs: null }) }));
vi.mock("@/hooks/useCarouselEmbla", () => ({
  useCarouselEmbla: () => ({
    emblaRef: () => {},
    canScrollPrev: false,
    canScrollNext: false,
    scrollPrev: () => {},
    scrollNext: () => {},
  }),
}));

const seasonOne = {
  content_id: "season-1",
  series_id: "series-1",
  season_number: 1,
  title: "Season 1",
  episode_count: 13,
} as unknown as Season;

function unavailable(n: number, state: "missing" | "upcoming"): UnavailableSeason {
  return {
    content_id: `season-${n}`,
    season_number: n,
    title: `Season ${n}`,
    state,
    first_air_date: state === "missing" ? "2020-01-01" : "2099-01-01",
    last_air_date: state === "missing" ? "2020-03-01" : "2099-03-01",
    aired_episode_count: state === "missing" ? 10 : 0,
    upcoming_episode_count: state === "missing" ? 0 : 10,
  } as UnavailableSeason;
}

function row(extra: UnavailableSeason[], seriesId = "series-1") {
  return (
    <MemoryRouter>
      <SeasonCarousel seriesId={seriesId} seasons={[seasonOne]} unavailable={extra} />
    </MemoryRouter>
  );
}

function renderRow(extra: UnavailableSeason[]) {
  return render(row(extra));
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  mocks.request.mockReset();
  mocks.calls = [];
  mocks.refuse = false;
});

describe("SeasonCarousel with missing and upcoming seasons", () => {
  it("offers Request on a missing season card and requests that season", () => {
    renderRow([unavailable(2, "missing"), unavailable(3, "upcoming")]);
    // The row's total counts only the season the library has.
    expect(screen.getByText(/^1 total$/)).toBeTruthy();
    const request = screen.getByRole("button", { name: /request/i });
    fireEvent.click(request);
    expect(mocks.request).toHaveBeenCalledTimes(1);
    expect(mocks.calls).toContainEqual({
      seasonId: "season-2",
      seriesId: "series-1",
      enabled: true,
    });
    // An upcoming season has nothing to request.
    expect(mocks.calls.find((call) => call.seasonId === "season-3")?.enabled ?? false).toBe(false);
  });

  // A poster the server did not cache loads from the metadata provider, which
  // a viewer's network may block: a failed poster steps down to the next art.
  it("falls back from a failed season poster to the series poster, then the season's name", () => {
    const { container } = render(
      <MemoryRouter>
        <SeasonCarousel
          seriesId="series-1"
          seasons={[seasonOne]}
          seriesPosterUrl="/series.jpg"
          unavailable={[{ ...unavailable(3, "upcoming"), poster_url: "/season-3.jpg" }]}
        />
      </MemoryRouter>,
    );
    fireEvent.error(container.querySelector('img[src="/season-3.jpg"]')!);
    const series = container.querySelector('img[src="/series.jpg"]');
    expect(series).not.toBeNull();
    fireEvent.error(series!);
    expect(container.querySelector('img[src="/series.jpg"]')).toBeNull();
    expect(screen.getAllByText("Season 3").length).toBeGreaterThan(1);
  });

  it("states no season total when the library's seasons could not be read", () => {
    render(
      <MemoryRouter>
        <SeasonCarousel
          seriesId="series-1"
          seasons={[]}
          seasonsKnown={false}
          unavailable={[unavailable(2, "missing")]}
        />
      </MemoryRouter>,
    );
    expect(screen.getByRole("button", { name: /request/i })).toBeTruthy();
    expect(screen.queryByText(/total/i)).toBeNull();
  });

  it("offers no Request again on a refused season after its run folds and unfolds", () => {
    mocks.refuse = true;
    renderRow([unavailable(2, "missing"), unavailable(3, "missing")]);
    fireEvent.click(screen.getByRole("button", { name: /seasons 2/i }));
    fireEvent.click(screen.getAllByRole("button", { name: /request/i })[0]!);
    expect(screen.getAllByRole("button", { name: /request/i })).toHaveLength(1);

    fireEvent.click(screen.getAllByRole("button", { name: /fold/i })[0]!);
    fireEvent.click(screen.getByRole("button", { name: /seasons 2/i }));
    expect(screen.getAllByRole("button", { name: /request/i })).toHaveLength(1);
  });

  it("folds an unfolded run again when the series changes", () => {
    const run = [unavailable(2, "missing"), unavailable(3, "missing")];
    const { rerender } = render(row(run));
    fireEvent.click(screen.getByRole("button", { name: /seasons 2/i }));
    expect(screen.getAllByRole("button", { name: /fold/i })).toHaveLength(2);

    rerender(row(run, "series-2"));
    expect(screen.queryByRole("button", { name: /fold/i })).toBeNull();
    expect(screen.getByRole("button", { name: /seasons 2/i })).toBeTruthy();
  });

  it("reads a missing season's request state only once its card nears the viewport", () => {
    const observers: IntersectionObserverCallback[] = [];
    const options: (IntersectionObserverInit | undefined)[] = [];
    vi.stubGlobal(
      "IntersectionObserver",
      class {
        constructor(callback: IntersectionObserverCallback, init?: IntersectionObserverInit) {
          observers.push(callback);
          options.push(init);
        }
        observe() {}
        disconnect() {}
      },
    );
    renderRow([unavailable(2, "missing")]);
    const forSeason = () => mocks.calls.filter((call) => call.seasonId === "season-2");
    expect(forSeason().some((call) => call.enabled)).toBe(false);
    expect(screen.queryByRole("button", { name: /request/i })).toBeNull();
    expect(observers.length).toBeGreaterThan(0);
    // It watches against the row, which clips its cards, reaching a row's
    // width ahead along it.
    const watching = options.at(-1);
    expect((watching?.root as Element | null)?.classList.contains("embla__viewport")).toBe(true);
    expect(watching?.rootMargin).toBe("0px 100%");

    act(() => {
      observers.at(-1)?.(
        [{ isIntersecting: true } as IntersectionObserverEntry],
        {} as IntersectionObserver,
      );
    });
    expect(forSeason().at(-1)?.enabled).toBe(true);
    expect(screen.getByRole("button", { name: /request/i })).toBeTruthy();
  });
});
