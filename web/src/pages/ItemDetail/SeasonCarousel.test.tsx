import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Season } from "@/api/types";
import type { UnavailableSeason } from "@/hooks/queries/catalogRead";
import SeasonCarousel from "./SeasonCarousel";

const mocks = vi.hoisted(() => ({
  state: "requestable" as "none" | "requested" | "requestable" | "followable",
  request: vi.fn(),
  toggle: vi.fn(),
  calls: [] as { seasonId: string; seriesId?: string | null; enabled: boolean }[],
}));

vi.mock("@/hooks/queries/catalogRead", () => ({
  usePrefetchCatalogSeason: () => () => Promise.resolve(),
}));
vi.mock("@/hooks/queries/useRequests", () => ({
  useSeasonRequest: (
    season: { content_id: string; series_id?: string | null },
    _libraryId: unknown,
    enabled: boolean,
  ) => {
    mocks.calls.push({ seasonId: season.content_id, seriesId: season.series_id, enabled });
    if (mocks.state === "followable") {
      return { kind: "followable", following: false, pending: false, toggle: mocks.toggle };
    }
    return mocks.state === "requestable"
      ? { kind: "requestable", pending: false, request: mocks.request }
      : { kind: mocks.state };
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
  mocks.state = "requestable";
  mocks.request.mockReset();
  mocks.toggle.mockReset();
  mocks.calls = [];
});

describe("SeasonCarousel with missing and upcoming seasons", () => {
  it("offers Request on a missing season card and requests that season", () => {
    renderRow([unavailable(2, "missing"), unavailable(3, "upcoming")]);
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

  it("folds an unfolded run again when the series changes", () => {
    const run = [unavailable(2, "missing"), unavailable(3, "missing")];
    const { rerender } = render(row(run));
    fireEvent.click(screen.getByRole("button", { name: /seasons 2/i }));
    expect(screen.getAllByRole("button", { name: /fold/i })).toHaveLength(2);

    rerender(row(run, "series-2"));
    expect(screen.queryByRole("button", { name: /fold/i })).toBeNull();
    expect(screen.getByRole("button", { name: /seasons 2/i })).toBeTruthy();
  });
});
