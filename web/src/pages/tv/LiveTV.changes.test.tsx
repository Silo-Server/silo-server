import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVGuidePage, TVGuidePageQuery } from "@/api/v2/tv";
import { applyTVFrame } from "@/hooks/queries/tv";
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
import { rememberGuideView } from "@/lib/tv/guideView";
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

const NOW = Date.parse("2026-01-02T18:10:00.000Z");
// The lanes are laid out from the first instant the server keeps.
const ORIGIN = Date.parse("2025-12-31T18:00:00.000Z");

/** What the stand-in server has: its lineup, its favorites, and what it refuses. */
const tv = {
  lineup: [] as { id: string; name: string; number: string }[],
  favorites: new Set<string>(),
  revision: "rev",
  /** Stretch starts whose read fails. */
  failing: new Set<string>(),
};

/**
 * A film every two hours on each channel, named for the channel and the hour;
 * "Reruns" plays one program again every eight hours.
 */
function guide(query: TVGuidePageQuery): TVGuidePage {
  if (tv.failing.has(query.start)) throw new TypeError("offline");
  const from = Date.parse(query.start);
  const to = Date.parse(query.end);
  const lineup = tv.lineup.filter((entry) => !query.favorites_only || tv.favorites.has(entry.id));
  return {
    start: query.start,
    end: query.end,
    server_time: iso(Date.now()),
    timezone: "UTC",
    utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
    lineup_revision: tv.revision,
    page: { has_more: false },
    items: lineup.map((entry) => {
      const cells = [];
      for (let at = Math.floor(from / (2 * HOUR)) * 2 * HOUR; at < to; at += 2 * HOUR) {
        const hour = new Date(at).getUTCHours();
        const rerun = entry.id === "ch-r" && hour % 8 === 2;
        const program = slot(rerun ? "Rerun" : `${entry.name} ${hour}`, at, at + 2 * HOUR).program;
        cells.push({
          start_at: iso(Math.max(at, from)),
          end_at: iso(Math.min(at + 2 * HOUR, to)),
          status: "program" as const,
          // The schedule gives a repeated program one id for every airing.
          program: rerun ? { ...program, id: "rerun" } : program,
        });
      }
      return {
        channel: channel(entry.id, entry.name, entry.number, {
          favorite: tv.favorites.has(entry.id),
        }),
        cells,
      };
    }),
    summaries: {},
  };
}

beforeEach(() => {
  resetLiveTVHarness();
  tv.lineup = [
    { id: "ch-1", name: "Cinema", number: "1" },
    { id: "ch-2", name: "Drama", number: "2" },
    { id: "ch-r", name: "Reruns", number: "3" },
  ];
  tv.favorites = new Set(["ch-1"]);
  tv.revision = "rev";
  tv.failing = new Set();
});
afterEach(cleanupLiveTVHarness);

async function openGuide(entry = "/live", width = 1280) {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.setSystemTime(NOW);
  vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(width);
  rememberGuideView("profile-1", "grid");
  server.guide = guide;
  server.setFavorite.mockImplementation(async (id: string, on: boolean) => {
    if (on) tv.favorites.add(id);
    else tv.favorites.delete(id);
  });
  renderLiveTV(<LiveTV />, entry);
  return screen.findByRole("grid");
}
/**
 * A read that fails is tried twice more, a second and then two seconds
 * later, and a stretch scrolled near is asked for only once the scroll has
 * settled. The tests' clock is moved on until the failure shows, half a
 * second at a time, instead of the test sitting through those waits.
 */
async function pastTheRetries(shown: () => HTMLElement | null) {
  for (let waited = 0; waited < 10_000 && !shown(); waited += 500)
    await act(() => vi.advanceTimersByTimeAsync(500));
}
const leftEdge = (grid: HTMLElement) =>
  iso(ORIGIN + Math.round(grid.scrollLeft / 5) * MINUTE).slice(0, 16);
const scrollToTime = (grid: HTMLElement, at: string) => {
  grid.scrollLeft = ((Date.parse(at) - ORIGIN) / MINUTE) * 5;
  fireEvent.scroll(grid);
};
const channels = (grid: HTMLElement) =>
  within(grid)
    .getAllByRole("button", { name: /^Watch / })
    .map((button) => button.getAttribute("aria-label")!.replace(/^Watch /, ""));
const cellNames = (grid: HTMLElement) =>
  within(grid)
    .getAllByRole("gridcell")
    .map((cell) => cell.getAttribute("aria-label")!.split(",")[0]);
const panel = () => within(screen.getByRole("complementary"));
const chips = () => within(screen.getByRole("group", { name: "Jump to a time" }));

describe("the lineup changing under an open guide", () => {
  it("drops a channel unfavorited in the Favorites view, though the viewer is hours from where it opened", async () => {
    const grid = await openGuide("/live?show=favorites");
    expect(channels(grid)).toEqual(["1 Cinema"]);
    // Seven hours right: the stretch the guide opened on is behind, and still held.
    scrollToTime(grid, "2026-01-03T00:40:00.000Z");
    await waitFor(() => expect(cellNames(grid)).toContain("Cinema 2"));

    fireEvent.click(within(grid).getByRole("button", { name: "Remove 1 Cinema from favorites" }));

    // No row is left: not one from the stretch read before the change.
    await waitFor(() => expect(screen.queryByRole("grid")).toBeNull());
    expect(await screen.findByText(/No favorite channels/i)).toBeInTheDocument();
  });

  it("shows a channel an administrator added, and drops one taken away, when the event arrives while scrolled away", async () => {
    const grid = await openGuide();
    scrollToTime(grid, "2026-01-03T00:40:00.000Z");
    await waitFor(() => expect(cellNames(grid)).toContain("Cinema 2"));
    expect(channels(grid)).toEqual(["1 Cinema", "2 Drama", "3 Reruns"]);
    // The page has heard the lineup's revision, as from its first snapshot.
    act(() =>
      applyTVFrame(server.queryClient!, "profile-1", "snapshot", {
        data: { lineup_revision: "rev" },
      }),
    );

    tv.lineup = [
      { id: "ch-1", name: "Cinema", number: "1" },
      { id: "ch-9", name: "Fresh", number: "9" },
      { id: "ch-r", name: "Reruns", number: "3" },
    ];
    // One server: every read answers for the new lineup from now on.
    tv.revision = "rev-2";
    server.lineupRevision = "rev-2";
    act(() =>
      applyTVFrame(server.queryClient!, "profile-1", "event", {
        event: "tv.guide_changed",
        data: { lineup_revision: "rev-2" },
      }),
    );

    await waitFor(() => expect(channels(grid)).toEqual(["1 Cinema", "9 Fresh", "3 Reruns"]));
    expect(cellNames(grid)).toContain("Fresh 2");
    // The viewer is where they were.
    expect(leftEdge(grid)).toBe("2026-01-03T00:40");
    // And the time behind them is the new lineup's too once it is read: nothing of Drama is left.
    await waitFor(() =>
      expect(cellNames(grid).some((name) => name!.startsWith("Drama"))).toBe(false),
    );
  });
});

describe("a pick whose time is no longer held", () => {
  it("stays the pick in the panel, with nothing else picked or focused, and is selected and focused again on the way back", async () => {
    const grid = await openGuide();
    const film = within(grid).getByRole("gridcell", { name: /^Drama 18, on now/ });
    fireEvent.click(film);
    act(() => film.focus());
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Drama 18");

    // Ten hours on: the stretch that holds the pick has been dropped.
    scrollToTime(grid, "2026-01-03T04:00:00.000Z");
    await waitFor(() => expect(cellNames(grid)).toContain("Drama 6"));
    await waitFor(() => expect(cellNames(grid)).not.toContain("Drama 18"));

    // The panel still shows the program the viewer chose.
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Drama 18");
    expect(panel().getByText(/6:00 PM – 8:00 PM/)).toBeInTheDocument();
    // Nothing else became the pick, and focus went to no other program.
    expect(grid.querySelector('[role="gridcell"][aria-selected="true"]')).toBeNull();
    expect(document.activeElement?.getAttribute("role")).not.toBe("gridcell");

    // Back: the same cell is selected and has focus again.
    scrollToTime(grid, "2026-01-02T17:40:00.000Z");
    const back = await within(grid).findByRole("gridcell", { name: /^Drama 18, on now/ });
    await waitFor(() => expect(back).toHaveAttribute("aria-selected", "true"));
    await waitFor(() => expect(back).toHaveFocus());
    // The arrow keys go on from it.
    fireEvent.keyDown(back, { key: "ArrowRight" });
    expect(document.activeElement).toHaveAccessibleName("Drama 20, 8:00 PM to 10:00 PM");
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Drama 20");
  });

  it("keeps the second airing of a repeated program picked when the first airing's time is dropped", async () => {
    const grid = await openGuide();
    // Reruns plays "Rerun" at 6:00 PM (on now) and again at 2:00 AM.
    scrollToTime(grid, "2026-01-03T00:40:00.000Z");
    const second = await within(grid).findByRole("gridcell", { name: "Rerun, 2:00 AM to 4:00 AM" });
    fireEvent.click(second);
    act(() => second.focus());

    // The first airing's stretch goes; the second is still held.
    scrollToTime(grid, "2026-01-03T03:30:00.000Z");
    await waitFor(() => expect(cellNames(grid)).not.toContain("Cinema 18"));

    const still = within(grid).getByRole("gridcell", { name: "Rerun, 2:00 AM to 4:00 AM" });
    expect(still).toBe(second);
    expect(still).toHaveAttribute("aria-selected", "true");
    expect(still).toHaveFocus();
    expect(panel().getByText(/2:00 AM – 4:00 AM/)).toBeInTheDocument();

    // Back at the first airing: it is not the pick.
    scrollToTime(grid, "2026-01-02T17:40:00.000Z");
    const first = await within(grid).findByRole("gridcell", { name: /^Rerun, on now/ });
    expect(first).toHaveAttribute("aria-selected", "false");
  });
});

describe("a stretch of the guide that cannot be read", () => {
  it("says so in that time with a way to ask again, and leaves the grid and the viewer where they are", async () => {
    tv.failing.add("2026-01-02T23:00:00.000Z");
    const grid = await openGuide();
    // Near enough to the next stretch that it is asked for.
    scrollToTime(grid, "2026-01-02T20:30:00.000Z");
    // (After the read's own two quick retries, whose waits the clock is moved past.)
    await pastTheRetries(() => screen.queryByTestId("guide-failed"));
    const failed = await screen.findByTestId("guide-failed", {}, { timeout: 10_000 });
    expect(failed).toHaveTextContent("The guide couldn’t be loaded.");
    // The rest of the grid is as it was.
    expect(screen.getByRole("grid")).toBe(grid);
    expect(cellNames(grid)).toContain("Cinema 20");
    expect(leftEdge(grid)).toBe("2026-01-02T20:30");

    // Into the failed time: still the grid, not a page that replaces it.
    scrollToTime(grid, "2026-01-03T00:30:00.000Z");
    await act(() => vi.advanceTimersByTimeAsync(500));
    expect(screen.getByRole("grid")).toBe(grid);
    expect(screen.getByTestId("guide-failed")).toBeInTheDocument();
    expect(screen.queryByTestId("guide-loading")).toBeNull();

    // Automatic retries are spent. Try again fills in the time where the viewer is.
    const attempts = server.guideQueries.length;
    await act(() => vi.advanceTimersByTimeAsync(60_000));
    expect(server.guideQueries).toHaveLength(attempts);
    tv.failing.clear();
    fireEvent.click(
      within(screen.getByTestId("guide-failed")).getByRole("button", { name: "Try again" }),
    );
    await waitFor(() => expect(cellNames(grid)).toContain("Cinema 2"));
    expect(screen.queryByTestId("guide-failed")).toBeNull();
    expect(leftEdge(grid)).toBe("2026-01-03T00:30");
  }, 30_000);

  it("is the whole page's failure only when the first read fails, and Try again opens the guide at now", async () => {
    tv.failing.add("2026-01-02T17:00:00.000Z");
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(NOW);
    vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(1280);
    rememberGuideView("profile-1", "grid");
    server.guide = guide;
    renderLiveTV(<LiveTV />);

    await pastTheRetries(() => screen.queryByRole("alert"));
    expect(await screen.findByRole("alert", {}, { timeout: 10_000 })).toHaveTextContent(
      "The guide couldn’t be loaded.",
    );
    expect(screen.queryByRole("grid")).toBeNull();

    tv.failing.clear();
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    const grid = await screen.findByRole("grid");
    expect(leftEdge(grid)).toBe("2026-01-02T17:40");
  }, 30_000);
});

describe("the chips over the grid", () => {
  it("moves the selected station's details to the requested hour and back to now", async () => {
    const grid = await openGuide();
    fireEvent.click(within(grid).getByRole("gridcell", { name: /^Drama 18, on now/ }));
    fireEvent.click(chips().getByRole("button", { name: "Tomorrow" }));

    const midnight = await within(grid).findByRole("gridcell", { name: /^Drama 0,/ });
    await waitFor(() => expect(midnight).toHaveAttribute("aria-selected", "true"));
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Drama 0");

    fireEvent.click(chips().getByRole("button", { name: "Now" }));
    await waitFor(() =>
      expect(within(grid).getByRole("gridcell", { name: /^Drama 18, on now/ })).toHaveAttribute(
        "aria-selected",
        "true",
      ),
    );
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Drama 18");
  });

  it("keeps Now and a chosen future window when rotating between narrow and wide screens", async () => {
    const size = Object.assign(new EventTarget(), { matches: false });
    vi.stubGlobal("matchMedia", (query: string) =>
      query === "(min-width: 640px)" ? size : new EventTarget(),
    );
    const rotate = () =>
      act(() => {
        size.matches = !size.matches;
        size.dispatchEvent(new Event("change"));
      });
    const grid = await openGuide();
    const following = () => chips().getByRole("button", { name: "Now", pressed: true });
    expect(grid.scrollLeft).toBeCloseTo((48 * 60 + 10 - 15) * 4, 0);
    rotate();
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-02T17:40"));
    expect(following()).toBeInTheDocument();

    fireEvent.click(chips().getByRole("button", { name: "Tomorrow" }));
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-03T00:00"));
    rotate();
    await waitFor(() => expect(grid.scrollLeft).toBe(54 * 60 * 4));
    expect(chips().getByRole("button", { name: "Tomorrow", pressed: true })).toBeInTheDocument();
    fireEvent.click(chips().getByRole("button", { name: "Now" }));
    await waitFor(() => expect(grid.scrollLeft).toBeCloseTo((48 * 60 + 10 - 15) * 4, 0));
  });

  it("say where the view is: Now only while following now, a jump only while the view is at it", async () => {
    const grid = await openGuide();
    const now = () => chips().getByRole("button", { name: "Now" });
    const seven = () => chips().getByRole("button", { name: "7:00 PM" });
    expect(now()).toHaveAttribute("aria-pressed", "true");

    // Scrolled two hours on by hand.
    scrollToTime(grid, "2026-01-02T19:40:00.000Z");
    await waitFor(() => expect(now()).toHaveAttribute("aria-pressed", "false"));
    expect(chips().queryAllByRole("button", { pressed: true })).toEqual([]);

    fireEvent.click(seven());
    await waitFor(() => expect(seven()).toHaveAttribute("aria-pressed", "true"));
    expect(leftEdge(grid)).toBe("2026-01-02T19:00");
    // Scrolled away from the jump: its chip is not left pressed.
    scrollToTime(grid, "2026-01-02T21:00:00.000Z");
    await waitFor(() => expect(seven()).toHaveAttribute("aria-pressed", "false"));
    expect(chips().queryAllByRole("button", { pressed: true })).toEqual([]);

    // Scrolled back to about where Now puts the grid: it follows the clock again.
    scrollToTime(grid, "2026-01-02T17:45:00.000Z");
    await waitFor(() => expect(now()).toHaveAttribute("aria-pressed", "true"));
  });

  it("does not move a viewer who scrolled away by hand when now runs off the screen, though now was still on it", async () => {
    const grid = await openGuide();
    // An hour back by hand; now (6:10 PM) is still on screen, which runs to 8:14 PM.
    scrollToTime(grid, "2026-01-02T16:40:00.000Z");
    await waitFor(() =>
      expect(chips().getByRole("button", { name: "Now" })).toHaveAttribute("aria-pressed", "false"),
    );

    // Three hours pass: now has left the screen.
    await act(() => vi.advanceTimersByTimeAsync(3 * HOUR));

    expect(leftEdge(grid)).toBe("2026-01-02T16:40");
  });
});

it("shows a matching program when a filter excludes the selected station", async () => {
  const grid = await openGuide();
  fireEvent.click(within(grid).getByRole("gridcell", { name: /^Drama 18,/ }));
  expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Drama 18");

  fireEvent.click(screen.getByRole("button", { name: /^Favorites/ }));
  await waitFor(() => expect(channels(screen.getByRole("grid"))).toEqual(["1 Cinema"]));
  expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Cinema 18");
  expect(screen.getByRole("gridcell", { name: /^Cinema 18,/ })).toHaveAttribute(
    "aria-selected",
    "true",
  );
});

it("opens the docked guide on the tuned station before the last channel setting catches up", async () => {
  server.lastChannel = "ch-1";
  const grid = await openGuide("/live/watch/ch-2?dock=1&view=grid");
  expect(within(grid).getByRole("gridcell", { name: /^Drama 18,/ })).toHaveAttribute(
    "aria-selected",
    "true",
  );
  expect(panel().getByRole("link", { name: "Watch 2 Drama" })).toHaveAttribute(
    "href",
    "/live/watch/ch-2",
  );
});
