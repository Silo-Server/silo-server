import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVGuidePage, TVGuidePageQuery } from "@/api/v2/tv";
import {
  channel,
  cleanupLiveTVHarness,
  HOUR,
  iso,
  MINUTE,
  renderLiveTV,
  resetLiveTVHarness,
  server,
  slot,
} from "./LiveTV.test-support";
import { rememberGuideInspector, rememberGuideView } from "@/lib/tv/guideView";
import LiveTV from "./LiveTV";

// The harness is in LiveTV.test-support.tsx; the mocks are declared here
// because vi.mock applies to the file that calls it.
vi.mock("sonner", async () => (await import("./LiveTV.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("./LiveTV.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./LiveTV.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./LiveTV.test-support")).currentProfileMock(),
);
vi.mock("@/hooks/useTVTimeZone", async () =>
  (await import("./LiveTV.test-support")).tvTimeZoneMock(),
);
vi.mock("@/components/tv/CollectionsDialog", async () =>
  (await import("./LiveTV.test-support")).collectionsDialogMock(),
);
vi.mock("@/components/tv/TimeZoneDialog", async () =>
  (await import("./LiveTV.test-support")).timeZoneDialogMock(),
);
vi.mock("@tanstack/react-virtual", async () =>
  (await import("./LiveTV.test-support")).virtualMock(),
);

beforeEach(resetLiveTVHarness);
afterEach(cleanupLiveTVHarness);

const NOW = Date.parse("2026-01-02T18:10:00.000Z");
const TAIL = 176;

/**
 * Two channels read the way the server answers: a film every two hours on
 * the even hours of UTC, cut to the read; and a channel with nothing
 * scheduled.
 */
function filmsGuide(query: TVGuidePageQuery): TVGuidePage {
  const from = Date.parse(query.start);
  const to = Date.parse(query.end);
  const cells = [];
  for (let at = Math.floor(from / (2 * HOUR)) * 2 * HOUR; at < to; at += 2 * HOUR) {
    cells.push({
      start_at: iso(Math.max(at, from)),
      end_at: iso(Math.min(at + 2 * HOUR, to)),
      status: "program" as const,
      program: slot(`Film ${new Date(at).getUTCHours()}`, at, at + 2 * HOUR).program,
    });
  }
  return {
    start: query.start,
    end: query.end,
    server_time: iso(Date.now()),
    timezone: "UTC",
    utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
    lineup_revision: "rev",
    page: { has_more: false },
    items: [
      { channel: channel("ch-1", "Cinema One", "1"), cells },
      {
        channel: channel("ch-9", "Quiet Signal", "9"),
        cells: [
          {
            start_at: query.start,
            end_at: query.end,
            status: "unavailable" as const,
            reason: "no_program" as const,
          },
        ],
      },
    ],
    summaries: {},
  };
}

/** The Full Guide at 6:10 PM on a screen whose grid is `width` px wide. */
async function openGuide(width: number) {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.setSystemTime(NOW);
  vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(width);
  rememberGuideView("profile-1", "grid");
  server.guide = filmsGuide;
  renderLiveTV(<LiveTV />);
  return screen.findByRole("grid");
}

/** Where each stretch that was read starts, in the order first asked for. */
const stretches = () => [
  ...new Set((server.guideQueries as TVGuidePageQuery[]).map((query) => query.start)),
];
// The lanes are laid out from the first instant the server keeps: 48 hours
// before the half hour that holds now.
const ORIGIN = Date.parse("2025-12-31T18:00:00.000Z");
/** The instant at the lanes' left edge, to the minute. */
const leftEdge = (grid: HTMLElement) =>
  iso(ORIGIN + Math.round(grid.scrollLeft / 5) * MINUTE).slice(0, 16);
const scrollToTime = (grid: HTMLElement, at: string) => {
  grid.scrollLeft = ((Date.parse(at) - ORIGIN) / MINUTE) * 5;
  fireEvent.scroll(grid);
};
// The grid's width is the channel column, a custom property, plus the lanes and the tail in px.
const laneWidth = (grid: HTMLElement) =>
  parseFloat(/\+ ([\d.]+)px\)$/.exec((grid.firstElementChild as HTMLElement).style.width)![1]!) -
  TAIL;
const films = (grid: HTMLElement) =>
  within(grid)
    .getAllByRole("gridcell", { name: /^Film / })
    .map((cell) => cell.getAttribute("aria-label")!.split(",")[0]);

describe("the Full Guide's timeline", () => {
  it("fills a 2560 px screen with the panel closed: the rows are drawn past its right edge", async () => {
    // 2560 px less the sidebar and the page's gutters.
    const width = 2208;
    rememberGuideInspector("profile-1", false);
    const grid = await openGuide(width);

    // What the lanes show and an hour more does not fit one stretch: two
    // were read before the grid was first drawn.
    expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z", "2026-01-02T23:00:00.000Z"]);
    expect(leftEdge(grid)).toBe("2026-01-02T17:40");
    // The lanes run on for the whole schedule, 16 days at 5 px a minute: far past any screen.
    expect(laneWidth(grid)).toBeGreaterThan(100_000);
    // Everything on screen is held: no time is drawn as loading, and the
    // cells go all the way across (the lanes end at 12:20 AM).
    expect(screen.queryByTestId("guide-loading")).toBeNull();
    expect(films(grid)).toContain("Film 0");
    expect(within(grid).getAllByRole("gridcell", { name: /^Nothing scheduled/ })).toHaveLength(1);
  });

  it("reads one stretch where one fills the screen", async () => {
    // 1440 px with the details panel open.
    await openGuide(780);

    expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z"]);
    expect(server.guideQueries).toHaveLength(1);
    expect(screen.queryByTestId("guide-loading")).toBeNull();
  });

  it("reads later time as the viewer scrolls toward it, and moves nothing on screen", async () => {
    const grid = await openGuide(1280);
    expect(stretches()).toHaveLength(1);
    const film = within(grid).getByRole("gridcell", { name: /^Film 22/ });
    fireEvent.click(film);
    act(() => film.focus());
    const left = film.style.left;

    // The lanes show three and a half hours: from 7:20 PM the hour read ahead
    // passes 11:00 PM, where the first stretch ends.
    scrollToTime(grid, "2026-01-02T19:20:00.000Z");
    await waitFor(() =>
      expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z", "2026-01-02T23:00:00.000Z"]),
    );
    await waitFor(() => expect(films(grid)).toContain("Film 0"));

    expect(leftEdge(grid)).toBe("2026-01-02T19:20");
    // The film from 10:00 PM to midnight crossed the two reads: one cell, the same one, in the same place.
    const after = within(grid).getByRole("gridcell", { name: /^Film 22/ });
    expect(after).toBe(film);
    expect(after.style.left).toBe(left);
    expect(after).toHaveFocus();
    expect(after).toHaveAttribute("aria-selected", "true");
    expect(within(grid).getAllByRole("gridcell", { name: /^Film 22/ })).toHaveLength(1);
    // The row with nothing scheduled is one cell across both.
    expect(within(grid).getAllByRole("gridcell", { name: /^Nothing scheduled/ })).toHaveLength(1);
  });

  it("drops time that is far behind, and what is on screen does not move", async () => {
    const grid = await openGuide(1280);
    scrollToTime(grid, "2026-01-02T19:20:00.000Z");
    await waitFor(() => expect(films(grid)).toContain("Film 0"));
    const quiet = within(grid).getByRole("gridcell", { name: /^Nothing scheduled/ });
    fireEvent.click(quiet);
    act(() => quiet.focus());

    // 3:00 AM at the left edge: the third stretch is read, and the first,
    // more than three hours behind, is dropped.
    scrollToTime(grid, "2026-01-03T03:00:00.000Z");
    await waitFor(() => expect(stretches()).toContain("2026-01-03T05:00:00.000Z"));
    await waitFor(() => expect(films(grid)).toContain("Film 6"));

    expect(leftEdge(grid)).toBe("2026-01-03T03:00");
    expect(films(grid)).toContain("Film 2");
    expect(films(grid)).not.toContain("Film 18");
    expect(screen.queryByTestId("guide-loading")).toBeNull();
    // Empty time has no name of its own; it is still the picked, focused cell.
    const after = within(grid).getByRole("gridcell", { name: /^Nothing scheduled/ });
    expect(after).toBe(quiet);
    expect(after).toHaveFocus();
    expect(after).toHaveAttribute("aria-selected", "true");
  });

  it("reads earlier time as the viewer scrolls back, and what is on screen does not move", async () => {
    const grid = await openGuide(1280);
    const film = within(grid).getByRole("gridcell", { name: /^Film 18/ });
    fireEvent.click(film);
    act(() => film.focus());
    const left = film.style.left;

    // 5:20 PM at the left edge: within half an hour of where the stretch starts.
    scrollToTime(grid, "2026-01-02T17:20:00.000Z");
    await waitFor(() => expect(stretches()).toContain("2026-01-02T11:00:00.000Z"));
    await waitFor(() => expect(films(grid)).toContain("Film 14"));

    expect(leftEdge(grid)).toBe("2026-01-02T17:20");
    const after = within(grid).getByRole("gridcell", { name: /^Film 18/ });
    expect(after).toBe(film);
    expect(after.style.left).toBe(left);
    expect(after).toHaveFocus();
    expect(after).toHaveAttribute("aria-selected", "true");
    // The film from 4:00 PM to 6:00 PM crossed the two reads: it is one cell.
    expect(within(grid).getAllByRole("gridcell", { name: /^Film 16/ })).toHaveLength(1);
    expect(within(grid).getByRole("gridcell", { name: /^Film 16/ })).toHaveAccessibleName(
      "Film 16, 4:00 PM to 6:00 PM",
    );
  });

  it("walks on with the arrow keys past the last time it holds", async () => {
    const grid = await openGuide(780);
    const film = within(grid).getByRole("gridcell", { name: /^Film 18/ });
    act(() => film.focus());
    const press = () => fireEvent.keyDown(document.activeElement!, { key: "ArrowRight" });

    press();
    press();
    // The last cell held, cut at 11:00 PM where the stretch ends.
    expect(document.activeElement).toHaveAccessibleName("Film 22, 10:00 PM to 12:00 AM");
    expect(stretches()).toHaveLength(1);
    // The next press brings the end of what is held near the screen's right
    // edge, which asks for the stretch after it, and waits.
    press();
    expect(leftEdge(grid)).toBe("2026-01-02T21:30");
    fireEvent.scroll(grid);
    await waitFor(() =>
      expect(document.activeElement).toHaveAccessibleName("Film 0, 12:00 AM to 2:00 AM"),
    );

    expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z", "2026-01-02T23:00:00.000Z"]);
    // The film it stepped off is still one cell.
    expect(within(grid).getAllByRole("gridcell", { name: /^Film 22/ })).toHaveLength(1);
  });

  it("shows time it has not read yet as loading, and lets the arrows go both ways", async () => {
    const grid = await openGuide(780);
    expect(screen.queryByTestId("guide-loading")).toBeNull();
    const chips = within(screen.getByRole("group", { name: "Jump to a time" }));
    expect(chips.getByRole("button", { name: "Earlier" })).toBeEnabled();
    expect(chips.getByRole("button", { name: "Later" })).toBeEnabled();

    // A day ahead, which nothing has read: the grid goes there at once.
    let release!: () => void;
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const answer = server.guide as (query: TVGuidePageQuery) => TVGuidePage;
    server.guide = ((query: TVGuidePageQuery) => gate.then(() => answer(query))) as never;
    scrollToTime(grid, "2026-01-03T18:00:00.000Z");

    expect(await screen.findByTestId("guide-loading")).toHaveTextContent("Loading more…");
    expect(leftEdge(grid)).toBe("2026-01-03T18:00");
    release();
    await waitFor(() => expect(screen.queryByTestId("guide-loading")).toBeNull());
    expect(films(grid)).toContain("Film 18");
    expect(leftEdge(grid)).toBe("2026-01-03T18:00");
  });
});
