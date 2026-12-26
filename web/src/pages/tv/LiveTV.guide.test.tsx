import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVGuidePage, TVGuidePageQuery } from "@/api/v2/tv";
import {
  card,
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
import {
  readCompactRows,
  readGuideInspector,
  rememberGuideInspector,
  rememberGuideView,
} from "@/lib/tv/guideView";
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

const renderPage = (entry?: string) => renderLiveTV(<LiveTV />, entry);

beforeEach(resetLiveTVHarness);
afterEach(cleanupLiveTVHarness);

describe("the two views", () => {
  /** A guide of one channel: the film on now, then another, with their summaries. */
  function guideOf(now: number, filmLeftMs = 80 * MINUTE) {
    return (query: TVGuidePageQuery): TVGuidePage => {
      const cell = (title: string, from: number, to: number) => ({
        start_at: iso(Math.max(from, Date.parse(query.start))),
        end_at: iso(Math.min(to, Date.parse(query.end))),
        status: "program" as const,
        // One program however far it runs: its id is its title and start.
        program: { ...slot(title, from, to).program, end_at: iso(from + 30 * 24 * HOUR) },
      });
      const filmEnd = now + filmLeftMs;
      return {
        start: query.start,
        end: query.end,
        server_time: iso(Date.now()),
        timezone: "UTC",
        utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
        lineup_revision: "rev",
        page: { has_more: false },
        items: [
          {
            channel: channel("ch-1", "Cinema One", "1"),
            cells: [
              // On air since long before these tests look: the server cuts
              // its cell at the read's start, the program is the same.
              ...(filmEnd > Date.parse(query.start)
                ? [cell("The Glass Horizon", now - 60 * HOUR, filmEnd)]
                : []),
              cell("Velvet Meridian", filmEnd, Date.parse(query.end)),
            ],
          },
        ],
        summaries: {
          "item-The Glass Horizon": {
            media_item_id: "item-The Glass Horizon",
            type: "movie",
            title: "The Glass Horizon",
            genres: ["Thriller"],
            overview: "An orbital weather array records echoes from the future.",
          },
          "item-Velvet Meridian": {
            media_item_id: "item-Velvet Meridian",
            type: "movie",
            title: "Velvet Meridian",
            genres: [],
            overview: "A cartographer redraws a city that keeps moving.",
          },
        },
      };
    };
  }

  it("lands on Full Guide, and remembers On Now once the viewer picks it", async () => {
    localStorage.clear();
    server.guide = guideOf(Date.now());
    const first = renderPage();
    expect(await screen.findByRole("grid")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Full Guide" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );

    fireEvent.click(screen.getByRole("button", { name: "On Now" }));
    await card("The Glass Horizon");
    expect(screen.queryByRole("grid")).toBeNull();

    // A later visit in the same browser opens on On Now, and has the way back.
    first.unmount();
    renderPage();
    await card("The Glass Horizon");
    expect(screen.queryByRole("grid")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Full Guide" }));
    expect(await screen.findByRole("grid")).toBeInTheDocument();
  });

  it("switches views in a browser that keeps nothing", async () => {
    server.guide = guideOf(Date.now());
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new Error("storage is off");
    });
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("storage is off");
    });
    renderPage();
    expect(await screen.findByRole("grid")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "On Now" }));

    await card("The Glass Horizon");
    expect(screen.queryByRole("grid")).toBeNull();
  });

  /** The Full Guide at a fixed time, with the next program near enough to be drawn. */
  async function openGuide() {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const now = Date.parse("2026-01-02T18:10:00.000Z");
    vi.setSystemTime(now);
    rememberGuideView("profile-1", "grid");
    server.guide = guideOf(now, 20 * MINUTE);
    renderPage();
    return screen.findByRole("grid");
  }
  const panel = () => within(screen.getByRole("complementary"));
  // The lanes are laid out from the first instant the server keeps: 48 hours
  // before the half hour that holds now (6:10 PM on January 2 in these tests).
  const ORIGIN = Date.parse("2025-12-31T18:00:00.000Z");
  /** The instant at the lanes' left edge, to the minute. */
  const leftEdge = (grid: HTMLElement) =>
    iso(ORIGIN + Math.floor(grid.scrollLeft / 5) * MINUTE).slice(0, 16);
  /** Where each stretch of the guide that was read starts, in the order first asked for. */
  const stretches = () => [
    ...new Set((server.guideQueries as TVGuidePageQuery[]).map((query) => query.start)),
  ];

  it("shows the program on now in the details panel, then the one the viewer picks", async () => {
    await openGuide();

    // Before anything is picked: what the first channel shows now, with its
    // summary from the same guide read.
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("The Glass Horizon");
    expect(
      panel().getByText("An orbital weather array records echoes from the future."),
    ).toBeInTheDocument();
    expect(panel().getByText("On now")).toBeInTheDocument();
    expect(panel().getByText("Velvet Meridian")).toBeInTheDocument();
    expect(server.guideQueries[0]).toMatchObject({ include: ["summary"] });

    fireEvent.click(screen.getByRole("gridcell", { name: /^Velvet Meridian/ }));

    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Velvet Meridian");
    expect(
      panel().getByText("A cartographer redraws a city that keeps moving."),
    ).toBeInTheDocument();
    expect(panel().queryByText("On now")).toBeNull();
  });

  it("shows a program's details in a card once a mouse rests on its info mark, and puts it away when the guide moves", async () => {
    const grid = await openGuide();
    const hoverCard = () => screen.queryByTestId("guide-hover-card");
    const info = (name: RegExp) =>
      within(within(grid).getByRole("gridcell", { name })).getByTestId("guide-cell-info");
    const move = (name: RegExp, pointerType = "mouse") =>
      fireEvent.pointerMove(info(name), { pointerType });
    const wait = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

    // The rest of the cell is for picking; a finger has the panel or the sheet.
    fireEvent.pointerMove(within(grid).getByRole("gridcell", { name: /^Velvet Meridian/ }), {
      pointerType: "mouse",
    });
    await wait(1000);
    expect(hoverCard()).toBeNull();
    move(/^Velvet Meridian/, "touch");
    await wait(1000);
    expect(hoverCard()).toBeNull();

    move(/^Velvet Meridian/);
    expect(hoverCard()).toBeNull();
    await wait(1000);
    expect(
      within(hoverCard()!).getByText("A cartographer redraws a city that keeps moving."),
    ).toBeInTheDocument();
    // Looking is not picking, nor is pressing the mark: the panel keeps what it showed.
    fireEvent.click(info(/^Velvet Meridian/));
    expect(hoverCard()).not.toBeNull();
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("The Glass Horizon");

    // Its buttons can be reached: the card stays while the mouse is on it.
    fireEvent.pointerLeave(info(/^Velvet Meridian/));
    fireEvent.pointerEnter(hoverCard()!);
    await wait(1000);
    expect(hoverCard()).not.toBeNull();
    // Pressing one takes focus from where it was on the page, and the card still stays.
    act(() => screen.getByRole("button", { name: "Now" }).focus());
    act(() =>
      within(hoverCard()!)
        .getByRole("button", { name: /^Add .* to favorites$/ })
        .focus(),
    );
    expect(hoverCard()).not.toBeNull();

    // A scroll that moves nothing under the mouse, or a wheel turned for nothing, leaves it.
    const cell = within(grid).getByRole("gridcell", { name: /^Velvet Meridian/ });
    move(/^Velvet Meridian/);
    fireEvent.wheel(grid);
    fireEvent.scroll(document.body);
    expect(hoverCard()).not.toBeNull();

    // The guide itself moving puts it away, and it opens again once the guide rests.
    vi.spyOn(cell, "getBoundingClientRect").mockReturnValue(new DOMRect(40, 0, 100, 20));
    fireEvent.scroll(grid);
    expect(hoverCard()).toBeNull();
    await wait(1000);
    expect(hoverCard()).not.toBeNull();
  });

  it("closes the details panel with Escape or its button, hands focus back, and remembers", async () => {
    const grid = await openGuide();
    const toggle = () => screen.getByRole("button", { name: "Details panel" });
    expect(toggle()).toHaveAttribute("aria-expanded", "true");

    // Escape from the grid: the panel goes, and focus stays where it was.
    const cell = within(grid).getByRole("gridcell", { name: /^The Glass Horizon/ });
    act(() => cell.focus());
    fireEvent.keyDown(cell, { key: "Escape" });
    expect(screen.queryByRole("complementary")).toBeNull();
    expect(toggle()).toHaveAttribute("aria-expanded", "false");
    expect(cell).toHaveFocus();
    expect(readGuideInspector("profile-1")).toBe(false);

    // Space on a program asks for its details: the panel is back.
    fireEvent.keyDown(cell, { key: " " });
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("The Glass Horizon");
    expect(readGuideInspector("profile-1")).toBe(true);

    // Its own button closes it, and focus returns to the cell that opened it.
    const close = panel().getByRole("button", { name: "Close details" });
    act(() => close.focus());
    fireEvent.click(close);
    expect(screen.queryByRole("complementary")).toBeNull();
    expect(cell).toHaveFocus();

    // Escape inside the panel does the same.
    act(() => toggle().focus());
    fireEvent.click(toggle());
    const watch = panel().getByRole("link", { name: "Watch 1 Cinema One" });
    act(() => watch.focus());
    fireEvent.keyDown(watch, { key: "Escape" });
    expect(screen.queryByRole("complementary")).toBeNull();
    expect(toggle()).toHaveFocus();

    // So does the Back of a remote that sends another key for it, and only that:
    // with the panel gone, Back is the page's.
    fireEvent.click(toggle());
    expect(fireEvent.keyDown(cell, { key: "Backspace" })).toBe(false);
    expect(screen.queryByRole("complementary")).toBeNull();
    expect(fireEvent.keyDown(cell, { key: "Backspace" })).toBe(true);
  });

  it("opens the panel for a program the viewer clicks while it is closed", async () => {
    rememberGuideInspector("profile-1", false);
    await openGuide();
    expect(screen.queryByRole("complementary")).toBeNull();

    fireEvent.click(screen.getByRole("gridcell", { name: /^Velvet Meridian/ }));

    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Velvet Meridian");
  });

  it("jumps to a later time, to tomorrow, and back to now", async () => {
    const grid = await openGuide();
    const chips = within(screen.getByRole("group", { name: "Jump to a time" }));
    expect(chips.getByRole("button", { name: "Now" })).toHaveAttribute("aria-pressed", "true");
    // 6:10 PM: one stretch from 5:00 PM, open half an hour before now.
    expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z"]);
    expect(leftEdge(grid)).toBe("2026-01-02T17:40");

    // The next hour, and two hours after it. 7:00 PM is in the time already
    // held: the grid goes there and nothing is read.
    fireEvent.click(chips.getByRole("button", { name: "7:00 PM" }));
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-02T19:00"));
    expect(chips.getByRole("button", { name: "7:00 PM" })).toHaveAttribute("aria-pressed", "true");
    expect(chips.getByRole("button", { name: "Now" })).toHaveAttribute("aria-pressed", "false");
    expect(chips.getByRole("button", { name: "9:00 PM" })).toBeInTheDocument();
    expect(stretches()).toHaveLength(1);

    // Midnight is in the next stretch: it is read, and joins the first.
    fireEvent.click(chips.getByRole("button", { name: "Tomorrow" }));
    await waitFor(() =>
      expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z", "2026-01-02T23:00:00.000Z"]),
    );
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-03T00:00"));

    // Later and Earlier move what is on screen by three hours.
    fireEvent.click(chips.getByRole("button", { name: "Later" }));
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-03T03:00"));

    // Back to now: its stretch is taken up again.
    fireEvent.click(chips.getByRole("button", { name: "Now" }));
    expect(chips.getByRole("button", { name: "Now" })).toHaveAttribute("aria-pressed", "true");
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-02T17:40"));
    expect(grid).toHaveAccessibleName("Program guide for Friday, January 2");
    expect(screen.getByTestId("guide-now-line")).toBeInTheDocument();
    expect(stretches()).toHaveLength(2);
  });

  it("offers tomorrow once when a later hour is already tomorrow", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const now = Date.parse("2026-01-02T21:54:00.000Z");
    vi.setSystemTime(now);
    rememberGuideView("profile-1", "grid");
    server.guide = guideOf(now);
    renderPage();
    await screen.findByRole("grid");

    const chips = within(screen.getByRole("group", { name: "Jump to a time" }));
    expect(chips.getByRole("button", { name: "10:00 PM" })).toBeInTheDocument();
    expect(chips.queryByRole("button", { name: "12:00 AM" })).toBeNull();
    expect(chips.getByRole("button", { name: "Tomorrow" })).toBeInTheDocument();
  });

  it("remembers compact rows", async () => {
    const grid = await openGuide();
    const toggle = screen.getByRole("button", { name: "Compact rows" });
    expect(toggle).toHaveAttribute("aria-pressed", "false");

    fireEvent.click(toggle);

    expect(grid).toHaveAttribute("data-compact", "true");
    expect(toggle).toHaveAttribute("aria-pressed", "true");
    expect(readCompactRows("profile-1")).toBe(true);
  });

  it("names the selection in a bar where there is no room for the panel, and opens a sheet", async () => {
    // A screen narrower than every breakpoint the page asks about.
    vi.stubGlobal(
      "matchMedia",
      (query: string) =>
        ({
          matches: false,
          media: query,
          addEventListener: () => {},
          removeEventListener: () => {},
        }) as unknown as MediaQueryList,
    );
    await openGuide();
    expect(screen.queryByRole("complementary")).toBeNull();
    expect(screen.queryByRole("button", { name: "Details panel" })).toBeNull();

    const bar = within(screen.getByRole("region", { name: "Selected program" }));
    expect(bar.getByText("The Glass Horizon")).toBeInTheDocument();
    expect(bar.getByText("1 Cinema One")).toBeInTheDocument();
    expect(bar.getByRole("link", { name: "Watch 1 Cinema One" })).toHaveAttribute(
      "href",
      "/live/watch/ch-1",
    );

    fireEvent.click(screen.getByRole("gridcell", { name: /^Velvet Meridian/ }));
    expect(bar.getByText("Velvet Meridian")).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).toBeNull();

    const details = bar.getByRole("button", { name: "Details of Velvet Meridian" });
    act(() => details.focus());
    fireEvent.click(details);
    const sheet = within(await screen.findByRole("dialog", { name: "Program details" }));
    expect(sheet.getByRole("heading", { name: "Velvet Meridian" })).toBeInTheDocument();
    expect(sheet.getByText("A cartographer redraws a city that keeps moving.")).toBeInTheDocument();

    fireEvent.click(sheet.getByRole("button", { name: "Close" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(details).toHaveFocus();
  });

  it("shows that the guide is loading, then what failed with a way to ask again", async () => {
    rememberGuideView("profile-1", "grid");
    let answer = () => {};
    const gate = new Promise<void>((resolve) => (answer = resolve));
    const working = guideOf(Date.now());
    let failing = true;
    server.guide = async (query: TVGuidePageQuery) => {
      await gate;
      if (failing) throw new Error("the server is away");
      return working(query);
    };
    renderPage();
    expect(await screen.findByRole("status", { name: "Loading the guide…" })).toBeInTheDocument();
    expect(screen.queryByRole("grid")).toBeNull();
    // Nothing is selected yet: no panel, and no bar.
    expect(screen.queryByRole("complementary")).toBeNull();

    // The read is tried again twice before it gives up.
    answer();
    const failure = within(await screen.findByRole("alert", {}, { timeout: 8000 }));

    failing = false;
    fireEvent.click(failure.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("grid")).toBeInTheDocument();
    expect(screen.queryByRole("alert")).toBeNull();
  }, 15_000);

  it("says so when a search finds nothing in the guide, and when the profile has no channels", async () => {
    rememberGuideView("profile-1", "grid");
    server.guide = guideOf(Date.now());
    const first = renderPage();
    await screen.findByRole("grid");

    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "no such show" } });
    expect(await screen.findByText("No channels match your search")).toBeInTheDocument();
    expect(screen.queryByRole("grid")).toBeNull();
    // A channel's name finds it in the grid.
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "cinema" } });
    expect(await screen.findByRole("grid")).toBeInTheDocument();
    first.unmount();

    // A restricted profile is listed only the channels it may watch: here, none.
    const withRows = guideOf(Date.now());
    server.guide = (query: TVGuidePageQuery) => ({ ...withRows(query), items: [], summaries: {} });
    renderPage();
    expect(await screen.findByText("No channels yet")).toBeInTheDocument();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("reads nothing as the clock passes a half hour, and keeps the program in focus and in the panel", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const now = Date.parse("2026-01-02T18:10:00.000Z");
    vi.setSystemTime(now);
    rememberGuideView("profile-1", "grid");
    server.guide = guideOf(now, 80 * MINUTE);
    renderPage();
    const grid = await screen.findByRole("grid");
    const film = within(grid).getByRole("gridcell", { name: /^The Glass Horizon/ });
    fireEvent.click(film);
    act(() => film.focus());
    // Once the guide is idle it reads the stretch after the one on screen ahead.
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z", "2026-01-02T23:00:00.000Z"]);
    const reads = server.guideQueries.length;
    const left = grid.scrollLeft;

    // 18:35: the stretches stay where they are, so nothing is read or moved.
    await act(() => vi.advanceTimersByTimeAsync(25 * MINUTE));

    expect(server.guideQueries).toHaveLength(reads);
    expect(grid.scrollLeft).toBe(left);
    const still = screen.getByRole("gridcell", { name: /^The Glass Horizon/ });
    expect(still).toBe(film);
    expect(still).toHaveFocus();
    expect(still).toHaveAttribute("aria-selected", "true");
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("The Glass Horizon");
    expect(panel().getByText("On now")).toBeInTheDocument();
  });

  it("names today beside the jumps while now is on screen, though the grid opens yesterday", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    // One minute past midnight: the grid opens at 23:31 the day before.
    const now = Date.parse("2026-01-03T00:01:00.000Z");
    vi.setSystemTime(now);
    rememberGuideView("profile-1", "grid");
    server.guide = guideOf(now);
    renderPage();
    await screen.findByRole("grid");
    const chips = within(screen.getByRole("group", { name: "Jump to a time" }));

    expect(chips.getByText("Saturday, January 3")).toBeInTheDocument();

    // Three hours earlier is the evening before, and is named so.
    fireEvent.click(chips.getByRole("button", { name: "Earlier" }));
    expect(await chips.findByText("Friday, January 2")).toBeInTheDocument();
  });

  /** A screen whose width the test changes: every media query answers `matches`. */
  function resizableScreen(initial: boolean) {
    let matches = initial;
    const listeners = new Set<() => void>();
    vi.stubGlobal(
      "matchMedia",
      (query: string) =>
        ({
          get matches() {
            return matches;
          },
          media: query,
          addEventListener: (_: string, listener: () => void) => listeners.add(listener),
          removeEventListener: (_: string, listener: () => void) => listeners.delete(listener),
        }) as unknown as MediaQueryList,
    );
    return (next: boolean) => {
      matches = next;
      act(() => listeners.forEach((listener) => listener()));
    };
  }

  it("does not bring the sheet back after the screen widened and narrowed again", async () => {
    const resize = resizableScreen(false);
    await openGuide();
    const details = () =>
      within(screen.getByRole("region", { name: "Selected program" })).getByRole("button", {
        name: /^Details of /,
      });
    act(() => details().focus());
    fireEvent.click(details());
    expect(await screen.findByRole("dialog", { name: "Program details" })).toBeInTheDocument();

    // Room for the panel: the sheet goes, and focus lands in the grid, not on the page.
    resize(true);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByRole("complementary")).toBeInTheDocument();
    await waitFor(() => expect(document.activeElement?.closest('[role="grid"]')).not.toBeNull());

    resize(false);
    expect(screen.queryByRole("complementary")).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(details()).toBeInTheDocument();
  });

  it("moves focus from the panel to the bar's Details when the screen narrows", async () => {
    const resize = resizableScreen(true);
    await openGuide();
    const close = panel().getByRole("button", { name: "Close details" });
    act(() => close.focus());
    expect(close).toHaveFocus();

    resize(false);

    expect(screen.queryByRole("complementary")).toBeNull();
    expect(
      within(screen.getByRole("region", { name: "Selected program" })).getByRole("button", {
        name: /^Details of /,
      }),
    ).toHaveFocus();
  });

  it("stays with the clock when left open: back to now once now has left the screen", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const start = Date.parse("2026-01-02T18:10:00.000Z");
    vi.setSystemTime(start);
    vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(1280);
    rememberGuideView("profile-1", "grid");
    server.guide = guideOf(start);
    renderPage();
    const grid = await screen.findByRole("grid");
    // Open half an hour before now; the lanes show about three and a half hours.
    expect(leftEdge(grid)).toBe("2026-01-02T17:40");
    expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z"]);

    // Left open for three hours: now is still on screen, and nothing moved.
    // The stretch after the one on screen was read ahead once, while idle.
    await act(() => vi.advanceTimersByTimeAsync(3 * HOUR));
    expect(leftEdge(grid)).toBe("2026-01-02T17:40");
    expect(stretches()).toEqual(["2026-01-02T17:00:00.000Z", "2026-01-02T23:00:00.000Z"]);

    // The device sleeps for eight hours: no timer ran. The first tick after
    // it wakes finds now off the screen and goes to it: 5:10 AM, in the
    // stretch from 5:00 AM, opened half an hour before now.
    vi.setSystemTime(start + 11 * HOUR);
    await act(() => vi.advanceTimersByTimeAsync(20_000));
    await waitFor(() => expect(stretches()).toContain("2026-01-03T05:00:00.000Z"));
    await waitFor(() => expect(screen.getByTestId("guide-now-line")).toBeInTheDocument());
    // (The tick that woke it took a few seconds of the clock.)
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-03T04:40"));
    expect(stretches()).not.toContain("2026-01-02T11:00:00.000Z");
  });
});
