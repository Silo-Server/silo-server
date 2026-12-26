import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { applyTVFrame } from "@/hooks/queries/tv";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVGuideCell, TVGuidePage, TVGuidePageQuery, TVOnNowItem } from "@/api/v2/tv";
import {
  card,
  channel,
  cleanupLiveTVHarness,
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

const renderPage = (entry?: string) => renderLiveTV(<LiveTV />, entry);

beforeEach(resetLiveTVHarness);
afterEach(cleanupLiveTVHarness);

const NOW = Date.parse("2026-01-02T18:10:00.000Z");
const HALF = 30 * MINUTE;
const shorts = () => channel("ch-6", "Short Cuts", "6", { color: "amber" });
const cinema = () => channel("ch-1", "Cinema One", "1");

// The lanes are laid out from the first instant the server keeps.
const ORIGIN = Date.parse("2025-12-31T18:00:00.000Z");
/** The time at the left edge of the lanes. */
const leftEdge = (grid: HTMLElement) =>
  iso(ORIGIN + Math.round(grid.scrollLeft / 5) * MINUTE).slice(0, 16);

/** A run of short programs, cut to the window the way the server cuts it. */
function blockCell(
  query: TVGuidePageQuery,
  fromMs: number,
  toMs: number,
  count: number,
): TVGuideCell {
  return {
    start_at: iso(Math.max(fromMs, Date.parse(query.start))),
    end_at: iso(Math.min(toMs, Date.parse(query.end))),
    status: "block",
    block: { start_at: iso(fromMs), end_at: iso(toMs), program_count: count },
  };
}

/**
 * The guide of a channel of short clips: a block for the half hour on air
 * (18:00 to 18:30, 12 clips), one after it (9 clips), then a long film. With
 * `channel_id` the answer is that channel's row alone.
 */
function clipsGuide(query: TVGuidePageQuery): TVGuidePage {
  const start = Date.parse("2026-01-02T18:00:00.000Z");
  const film = slot("The Long Film", start + 2 * HALF, start + 8 * HALF).program;
  // The film channel first: the guide opens with a program selected, not a block.
  const rows = [
    {
      channel: cinema(),
      cells: [
        {
          start_at: query.start,
          end_at: query.end,
          status: "program" as const,
          program: slot("The Glass Horizon", NOW - 6 * 60 * MINUTE, NOW + 12 * 60 * MINUTE).program,
        },
      ],
    },
    {
      channel: shorts(),
      cells: [
        ...(Date.parse(query.start) < start ? [blockCell(query, start - HALF, start, 10)] : []),
        blockCell(query, start, start + HALF, 12),
        blockCell(query, start + HALF, start + 2 * HALF, 9),
        { start_at: film.start_at, end_at: film.end_at, status: "program" as const, program: film },
      ],
    },
  ];
  return {
    start: query.start,
    end: query.end,
    server_time: iso(Date.now()),
    timezone: "UTC",
    utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
    lineup_revision: "rev",
    page: { has_more: false },
    items: query.channel_id ? rows.filter((row) => row.channel.id === query.channel_id) : rows,
    summaries: {},
  };
}

/** On Now for the same lineup: the clip that is really playing, and the one after it. */
function clipsOnNow(): TVOnNowItem[] {
  return [
    {
      channel: shorts(),
      now: slot("Paper Lanterns", NOW - MINUTE, NOW + 2 * MINUTE),
      next: slot("Tin Whistle", NOW + 2 * MINUTE, NOW + 5 * MINUTE),
    },
    {
      channel: cinema(),
      now: slot("The Glass Horizon", NOW - 6 * 60 * MINUTE, NOW + 12 * 60 * MINUTE),
    },
  ];
}

function atNow() {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.setSystemTime(NOW);
  server.guide = clipsGuide;
  server.onNow = [clipsOnNow()];
  server.collections = [{ id: "col-1", name: "Movies", channel_ids: ["ch-1"], hidden: false }];
}

describe("a run of short programs in the Full Guide", () => {
  const panel = () => within(screen.getByRole("complementary"));

  it("shows an on-air block's count, span and what is really playing, from the channel's own read", async () => {
    atNow();
    rememberGuideView("profile-1", "grid");
    renderPage();
    const grid = await screen.findByRole("grid");
    // On Now is not read for a guide that has no block selected.
    expect(server.onNowQueries).toHaveLength(0);

    fireEvent.click(
      within(grid).getByRole("gridcell", { name: "12 short programs, on now, 6:00 PM to 6:30 PM" }),
    );

    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("12 short programs");
    expect(panel().getByText("On now")).toBeInTheDocument();
    expect(panel().getByText("6 Short Cuts")).toBeInTheDocument();
    expect(panel().getByText("6:00 PM – 6:30 PM")).toBeInTheDocument();
    const facts = within(panel().getByTestId("panel-block"));
    expect(facts.getByText("30m")).toBeInTheDocument();
    expect(facts.getByText("About 3m each")).toBeInTheDocument();
    // The clip on air, which the guide row does not name.
    expect(await facts.findByText("Paper Lanterns")).toBeInTheDocument();
    expect(facts.getByText("Playing now")).toBeInTheDocument();
    expect(facts.getByText("2m left")).toBeInTheDocument();
    // The channel's own read says so: one request, and not the lineup's.
    expect(server.channelQueries).toHaveLength(1);
    expect(server.channelQueries[0]).toMatchObject({ channel_id: "ch-6", upcoming: 5 });
    expect(server.onNowQueries).toHaveLength(0);
    // The program is named: the note does not send the viewer to find it out.
    expect(panel().getByText(/shown as one entry in the guide\.$/)).toBeInTheDocument();
    expect(panel().queryByText(/Watch the channel to see what is playing/)).toBeNull();
    // A block is not a title: it tunes the channel and opens nothing in the library.
    expect(panel().getByRole("link", { name: "Watch 6 Short Cuts" })).toHaveAttribute(
      "href",
      "/live/watch/ch-6",
    );
    expect(
      panel().getByRole("button", { name: "Add 6 Short Cuts to favorites" }),
    ).toBeInTheDocument();
    expect(panel().queryByRole("link", { name: "Open in library" })).toBeNull();
    // What follows names the next block by its count.
    const upNext = panel().getByText("Up next on 6 Short Cuts").parentElement!;
    expect(within(upNext).getByText("9 short programs")).toBeInTheDocument();
    expect(within(upNext).getByText("The Long Film")).toBeInTheDocument();
  });

  it("shows a later block without anything playing, and offers the channel", async () => {
    atNow();
    rememberGuideView("profile-1", "grid");
    renderPage();
    const grid = await screen.findByRole("grid");

    fireEvent.click(
      within(grid).getByRole("gridcell", { name: "9 short programs, 6:30 PM to 7:00 PM" }),
    );

    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("9 short programs");
    expect(panel().queryByText("On now")).toBeNull();
    expect(panel().queryByText("Playing now")).toBeNull();
    expect(panel().queryByRole("progressbar")).toBeNull();
    expect(panel().getByRole("link", { name: "Watch 6 Short Cuts" })).toHaveTextContent(
      "Watch what’s on now",
    );
    expect(panel().getByText(/Watch the channel to see what is playing/)).toBeInTheDocument();
    // Nine programs in half an hour.
    expect(
      within(panel().getByTestId("panel-block")).getByText("About 3m each"),
    ).toBeInTheDocument();
    // Nothing on air is selected: On Now is not asked.
    expect(server.onNowQueries).toHaveLength(0);
  });

  it("does not name the program after a block as playing in it, in the moments after the block ends", async () => {
    atNow();
    // Five seconds before the block on air ends; the film after it follows.
    const blockEnd = Date.parse("2026-01-02T18:30:00.000Z");
    vi.setSystemTime(blockEnd - 5_000);
    server.channelOnNow.set("ch-6", () => ({
      channel: shorts(),
      now: slot("Paper Lanterns", blockEnd - 60_000, blockEnd),
      upcoming: [slot("After The Block", blockEnd, blockEnd + 90 * MINUTE)],
    }));
    rememberGuideView("profile-1", "grid");
    renderPage();
    const grid = await screen.findByRole("grid");
    fireEvent.click(within(grid).getByRole("gridcell", { name: /^12 short programs, on now/ }));
    const facts = within(panel().getByTestId("panel-block"));
    expect(await facts.findByText("Paper Lanterns")).toBeInTheDocument();

    // The block has ended by a few seconds; the page's own clock ticks every twenty.
    await act(() => vi.advanceTimersByTimeAsync(8_000));

    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("12 short programs");
    expect(panel().queryByText("After The Block", { selector: "span" })).toBeNull();
    expect(facts.queryByText("Playing now")).toBeNull();
  });

  it("says how long a clip under a minute has left in seconds, as they pass", async () => {
    atNow();
    server.channelOnNow.set("ch-6", () => ({
      channel: shorts(),
      now: slot("Paper Lanterns", NOW - 5_000, NOW + 40_000),
      upcoming: [slot("Tin Whistle", NOW + 40_000, NOW + 80_000)],
    }));
    rememberGuideView("profile-1", "grid");
    renderPage();
    const grid = await screen.findByRole("grid");
    fireEvent.click(within(grid).getByRole("gridcell", { name: /^12 short programs, on now/ }));
    const facts = within(panel().getByTestId("panel-block"));
    expect(await facts.findByText("Paper Lanterns")).toBeInTheDocument();

    expect(facts.getByText(/^(40|39|38)s left$/)).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(10_000));
    expect(facts.getByText(/^(30|29|28)s left$/)).toBeInTheDocument();
    expect(facts.queryByText("1m left")).toBeNull();
  });

  it("gives the average length of clips under a minute in seconds, and names each as it plays", async () => {
    atNow();
    // 150 clips of twelve seconds in the half hour on air.
    server.guide = (query: TVGuidePageQuery) => {
      const page = clipsGuide(query);
      const start = Date.parse("2026-01-02T18:00:00.000Z");
      return {
        ...page,
        items: page.items.map((item) =>
          item.channel.id === "ch-6"
            ? { ...item, cells: [blockCell(query, start, start + HALF, 150)] }
            : item,
        ),
      };
    };
    server.onNow = [
      [
        {
          channel: shorts(),
          now: slot("Paper Lanterns", NOW - 2_000, NOW + 10_000),
          next: slot("Tin Whistle", NOW + 10_000, NOW + 22_000),
        },
        clipsOnNow()[1]!,
      ],
    ];
    rememberGuideView("profile-1", "grid");
    renderPage();
    const grid = await screen.findByRole("grid");

    fireEvent.click(within(grid).getByRole("gridcell", { name: /^150 short programs/ }));

    const facts = within(panel().getByTestId("panel-block"));
    expect(facts.getByText("30m")).toBeInTheDocument();
    expect(facts.getByText("About 12s each")).toBeInTheDocument();
    // A twelve-second clip is named while it plays, and the next one in its turn.
    expect(await facts.findByText("Paper Lanterns")).toBeInTheDocument();
    expect(facts.getByText("Playing now")).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(10_500));
    expect(facts.getByText("Tin Whistle")).toBeInTheDocument();
    expect(facts.queryByText("Paper Lanterns")).toBeNull();
    // Both from one read of the channel.
    expect(server.channelQueries).toHaveLength(1);
    expect(server.onNowQueries).toHaveLength(0);
  });

  it("keeps the selection and the focus on the channel when its picked block is gone after a reload", async () => {
    atNow();
    rememberGuideView("profile-1", "grid");
    renderPage();
    const grid = await screen.findByRole("grid");
    const picked = within(grid).getByRole("gridcell", { name: /^12 short programs, on now/ });
    fireEvent.click(picked);
    act(() => picked.focus());
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("12 short programs");

    // The channel's minimum is set to 0: its row is every program now.
    const before = server.guide as (query: TVGuidePageQuery) => TVGuidePage;
    server.guide = (query: TVGuidePageQuery) => {
      const page = before(query);
      const from = Date.parse("2026-01-02T18:00:00.000Z");
      const clips = Array.from({ length: 24 }, (_, index) => {
        const program = slot(
          `Clip ${index + 1}`,
          from + index * 5 * MINUTE,
          from + (index + 1) * 5 * MINUTE,
        ).program;
        return {
          start_at: program.start_at,
          end_at: program.end_at,
          status: "program" as const,
          program,
        };
      }).filter(
        (cell) =>
          Date.parse(cell.end_at) > Date.parse(query.start) &&
          Date.parse(cell.start_at) < Date.parse(query.end),
      );
      return {
        ...page,
        items: page.items.map((item) =>
          item.channel.id === "ch-6"
            ? {
                ...item,
                cells: [
                  ...(Date.parse(query.start) < from
                    ? [blockCell(query, from - HALF, from, 10)]
                    : []),
                  ...clips,
                  ...item.cells.slice(-1),
                ],
              }
            : item,
        ),
      };
    };
    // The guide is read again, after the event that says the schedule changed.
    await act(() => vi.advanceTimersByTimeAsync(61_000));
    act(() =>
      applyTVFrame(server.queryClient!, server.profileId, "event", {
        event: "tv.guide_changed",
        data: { lineup_revision: server.lineupRevision },
      }),
    );

    // 6:11 PM: the third five-minute clip is on. Same channel, same time.
    const now = await within(grid).findByRole("gridcell", { name: /^Clip 3, on now/ });
    await waitFor(() => expect(now).toHaveAttribute("aria-selected", "true"));
    expect(now).toHaveFocus();
    expect(panel().getByRole("heading", { level: 2 })).toHaveTextContent("Clip 3");
    expect(panel().getByText("6 Short Cuts")).toBeInTheDocument();
  });

  it("still finds a channel of blocks by its name, though a block has no title to match", async () => {
    atNow();
    rememberGuideView("profile-1", "grid");
    renderPage();
    await screen.findByRole("grid");

    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "short cuts" } });

    await waitFor(() => expect(screen.getAllByRole("rowheader")).toHaveLength(1));
    expect(screen.getByRole("gridcell", { name: /^12 short programs/ })).toBeInTheDocument();
  });
});

describe("a search the server answers with programs", () => {
  const strip = async () =>
    within(await screen.findByRole("list", { name: "Playing now or coming up" }));
  const search = (text: string) =>
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: text } });
  const airing = (by: "program" | "upcoming", title: string, startMs: number, endMs: number) => ({
    by,
    program_id: `p-${title}`,
    program_title: title,
    program_start_at: iso(startMs),
    program_end_at: iso(endMs),
  });
  async function openGuide(entry?: string) {
    vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(1280);
    atNow();
    rememberGuideView("profile-1", "grid");
    renderPage(entry);
    return screen.findByRole("grid");
  }

  it("names a clip on air inside a block above the grid, and picks its block until the clip has ended", async () => {
    await openGuide();
    server.found.set("ch-6", airing("program", "Paper Lanterns", NOW - MINUTE, NOW + 2 * MINUTE));
    search("lanterns");

    const item = (await strip()).getByRole("button", { name: /Paper Lanterns/ });
    expect(item).toHaveTextContent("6 Short Cuts");
    expect(item).toHaveTextContent("6:09 PM");
    fireEvent.click(item);
    expect(
      await screen.findByRole("gridcell", { name: /^12 short programs, on now/ }),
    ).toHaveAttribute("aria-selected", "true");
    // The search stays: its channels are what the guide lists.
    expect(screen.getByRole("searchbox")).toHaveValue("lanterns");

    await act(() => vi.advanceTimersByTimeAsync(2 * MINUTE + 1_500));
    expect(screen.queryByRole("button", { name: /Paper Lanterns/ })).toBeNull();
  });

  it("says when a later program is on, and takes the guide to it", async () => {
    await openGuide();
    const start = NOW - 10 * MINUTE + 8 * 60 * MINUTE;
    server.found.set("ch-1", airing("upcoming", "Velvet Meridian", start, start + 60 * MINUTE));
    search("velvet");

    const item = (await strip()).getByRole("button", { name: /Velvet Meridian/ });
    expect(item).toHaveTextContent("Tomorrow 2:00 AM");
    fireEvent.click(item);
    const grid = await screen.findByRole("grid");
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-03T02:00"));
  });

  it("does not repeat above the grid what a row already shows on now", async () => {
    await openGuide();
    server.found.set(
      "ch-1",
      airing("program", "The Glass Horizon", NOW - 6 * 60 * MINUTE, NOW + 12 * 60 * MINUTE),
    );
    search("horizon");
    await waitFor(() => expect(screen.getAllByRole("rowheader")).toHaveLength(1));
    expect(screen.queryByRole("list", { name: "Playing now or coming up" })).toBeNull();
  });

  it("names a program on now while the guide shows another day", async () => {
    await openGuide("/live?view=grid&channel=ch-1&at=2026-01-03T19:00:00.000Z");
    await act(() => vi.advanceTimersByTimeAsync(1_000));
    server.found.set("ch-1", airing("program", "Paper Lanterns", NOW - MINUTE, NOW + 40 * MINUTE));
    search("lanterns");
    fireEvent.click((await strip()).getByRole("button", { name: /Paper Lanterns/ }));
    // Back to where Now puts it.
    await waitFor(() => expect(leftEdge(screen.getByRole("grid"))).toBe("2026-01-02T17:40"));
  });

  it("does not wait for good for a program an address names whose channel is gone", async () => {
    await openGuide("/live?view=grid&channel=gone&at=2026-01-02T19:00:00.000Z");
    await act(() => vi.advanceTimersByTimeAsync(11_000));
    expect(screen.getByRole("complementary")).toHaveTextContent("1 Cinema One");
  });

  it("opens at the program an address names, with its cell picked", async () => {
    const grid = await openGuide("/live?view=grid&channel=ch-6&at=2026-01-02T19:00:00.000Z");
    await waitFor(() => expect(leftEdge(grid)).toBe("2026-01-02T19:00"));
    expect(await within(grid).findByRole("gridcell", { name: /^The Long Film/ })).toHaveAttribute(
      "aria-selected",
      "true",
    );
  });
});

describe("the channel watched last, when the cards do not hold it", () => {
  /** The clips channel by its own read: the clip on air and the ones after it. */
  const clipsChannel = (): TVOnNowItem => ({
    channel: shorts(),
    now: slot("Paper Lanterns", NOW - MINUTE, NOW + 2 * MINUTE),
    upcoming: [
      slot("Tin Whistle", NOW + 2 * MINUTE, NOW + 5 * MINUTE),
      slot("Glass Marbles", NOW + 5 * MINUTE, NOW + 6 * MINUTE),
      slot("Kite String", NOW + 6 * MINUTE, NOW + 9 * MINUTE),
    ],
  });
  const stage = async () =>
    within((await screen.findByText("Continue watching")).closest("section")!);

  it("shows what the channel is playing, from its own read", async () => {
    atNow();
    server.lastChannel = "ch-6";
    server.channelOnNow.set("ch-6", clipsChannel);
    // The Movies filter leaves the clips channel out of the cards.
    server.onNow = [[clipsOnNow()[1]!]];
    renderPage("/live?collection=col-1");
    await card("The Glass Horizon");

    const panel = await stage();
    expect(await panel.findByRole("heading", { level: 2 })).toHaveTextContent("Paper Lanterns");
    expect(panel.getByText("6 Short Cuts")).toBeInTheDocument();
    expect(panel.queryByText("Nothing is on right now")).toBeNull();
    expect(panel.getByRole("progressbar")).toBeInTheDocument();
    expect(panel.getByRole("link", { name: "Resume 6 Short Cuts" })).toHaveAttribute(
      "href",
      "/live/watch/ch-6",
    );
    // One small read for that channel: no guide row, no second lineup, no tune.
    expect(server.channelQueries).toHaveLength(1);
    expect(server.channelQueries[0]).toMatchObject({ channel_id: "ch-6", upcoming: 5, limit: 1 });
    expect(server.guideQueries).toHaveLength(0);
    expect(server.tuneCalls).toEqual([]);
  });

  it("moves on to the next clip when one ends, without reading again", async () => {
    atNow();
    server.lastChannel = "ch-6";
    server.channelOnNow.set("ch-6", clipsChannel);
    server.onNow = [[clipsOnNow()[1]!]];
    renderPage("/live?collection=col-1");
    const panel = await stage();
    expect(await panel.findByRole("heading", { level: 2 })).toHaveTextContent("Paper Lanterns");

    await act(() => vi.advanceTimersByTimeAsync(2 * MINUTE + 500));

    expect(panel.getByRole("heading", { level: 2 })).toHaveTextContent("Tin Whistle");
    expect(server.channelQueries).toHaveLength(1);
  });

  it("shows a channel the profile unlisted by the same read, and sends no tune", async () => {
    atNow();
    server.lastChannel = "ch-6";
    // No list holds the clips channel; it still tunes.
    server.onNow = [[clipsOnNow()[1]!]];
    server.channelOnNow.set("ch-6", () => ({
      ...clipsChannel(),
      channel: { ...shorts(), listed: false },
    }));
    renderPage();
    await card("The Glass Horizon");

    const panel = await stage();
    expect(await panel.findByRole("heading", { level: 2 })).toHaveTextContent("Paper Lanterns");
    expect(panel.queryByText("Nothing is on right now")).toBeNull();
    expect(server.tuneCalls).toEqual([]);

    // Its answer is an On Now list of one: a favorite elsewhere is still written.
    const film = within(await card("The Glass Horizon"));
    fireEvent.click(film.getByRole("button", { name: "Add 1 Cinema One to favorites" }));
    await waitFor(() => expect(server.setFavorite).toHaveBeenCalledExactlyOnceWith("ch-1", true));
  });

  it("says nothing is on while the profile may not play the program on air, and names what follows", async () => {
    atNow();
    server.lastChannel = "ch-6";
    server.channelOnNow.set("ch-6", () => ({
      channel: shorts(),
      reason: "no_program",
      upcoming: [slot("Tin Whistle", NOW + 2 * MINUTE, NOW + 5 * MINUTE)],
    }));
    server.onNow = [[clipsOnNow()[1]!]];
    renderPage("/live?collection=col-1");
    await card("The Glass Horizon");

    const panel = await stage();
    expect(await panel.findByText("Nothing is on right now")).toBeInTheDocument();
    expect(panel.getByText("6 Short Cuts")).toBeInTheDocument();
    expect(panel.getByText("Tin Whistle")).toBeInTheDocument();
    expect(panel.queryByText("Paper Lanterns")).toBeNull();
  });

  it("asks again a few seconds after its read failed", async () => {
    atNow();
    server.lastChannel = "ch-6";
    server.onNow = [[clipsOnNow()[1]!]];
    // Nothing answers for the channel yet: the read fails.
    renderPage();
    await card("The Glass Horizon");
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    const failed = server.channelQueries.length;
    expect(failed).toBeGreaterThan(0);
    expect(screen.queryByText("Continue watching")).toBeNull();

    server.channelOnNow.set("ch-6", clipsChannel);
    await act(() => vi.advanceTimersByTimeAsync(6_000));

    const panel = await stage();
    expect(await panel.findByRole("heading", { level: 2 })).toHaveTextContent("Paper Lanterns");
    expect(server.channelQueries).toHaveLength(failed + 1);
  });

  it("lists the programs that follow a clip in its details, from the channel's own read", async () => {
    atNow();
    server.channelOnNow.set("ch-6", clipsChannel);
    renderPage();
    const clip = within(await card("Paper Lanterns"));

    fireEvent.click(clip.getByRole("button", { name: "Details of Paper Lanterns" }));

    const sheet = within(await screen.findByRole("dialog", { name: "Program details" }));
    expect(sheet.getByRole("heading", { name: "Paper Lanterns" })).toBeInTheDocument();
    // The card's own item names one; the channel's read, the three that will play.
    expect(sheet.getByText("Tin Whistle")).toBeInTheDocument();
    expect(await sheet.findByText("Glass Marbles")).toBeInTheDocument();
    expect(sheet.getByText("Kite String")).toBeInTheDocument();
    // Programs, as they will play: no block, and no guide read to learn them.
    expect(sheet.queryByText(/short programs/)).toBeNull();
    expect(server.guideQueries).toHaveLength(0);
    expect(server.channelQueries).toHaveLength(1);
  });

  it("keeps the panel on what the channel plays when the cards hold the channel too", async () => {
    atNow();
    server.lastChannel = "ch-6";
    // The lineup's own item for the channel is a snapshot; its read is walked by the clock.
    server.channelOnNow.set("ch-6", clipsChannel);
    renderPage();
    await card("Paper Lanterns");
    const panel = await stage();
    expect(await panel.findByRole("heading", { level: 2 })).toHaveTextContent("Paper Lanterns");

    await act(() => vi.advanceTimersByTimeAsync(2 * MINUTE + 500));

    expect(panel.getByRole("heading", { level: 2 })).toHaveTextContent("Tin Whistle");
  });

  it("gives the clips that follow their seconds when two start inside one minute", async () => {
    atNow();
    server.channelOnNow.set("ch-6", () => ({
      channel: shorts(),
      now: slot("Paper Lanterns", NOW - 5_000, NOW + 7_000),
      upcoming: [
        slot("Tin Whistle", NOW + 7_000, NOW + 19_000),
        slot("Glass Marbles", NOW + 19_000, NOW + 31_000),
        slot("Kite String", NOW + 31_000, NOW + 43_000),
      ],
    }));
    renderPage();
    const clip = within(await card("Paper Lanterns"));
    fireEvent.click(clip.getByRole("button", { name: "Details of Paper Lanterns" }));

    const sheet = within(await screen.findByRole("dialog", { name: "Program details" }));
    await sheet.findByText("Kite String");
    expect(sheet.getByText("6:10:07 PM")).toBeInTheDocument();
    expect(sheet.getByText("6:10:19 PM")).toBeInTheDocument();
    expect(sheet.getByText("6:10:31 PM")).toBeInTheDocument();
  });

  it("keeps the details right as clips end: the one on air, and what is left of the list", async () => {
    atNow();
    server.channelOnNow.set("ch-6", clipsChannel);
    renderPage();
    const clip = within(await card("Paper Lanterns"));
    fireEvent.click(clip.getByRole("button", { name: "Details of Paper Lanterns" }));
    const sheet = within(await screen.findByRole("dialog", { name: "Program details" }));
    await sheet.findByText("Kite String");

    await act(() => vi.advanceTimersByTimeAsync(2 * MINUTE + 500));

    expect(sheet.getByRole("heading", { name: "Tin Whistle" })).toBeInTheDocument();
    expect(sheet.getByText("Glass Marbles")).toBeInTheDocument();
    expect(sheet.queryByText("Paper Lanterns")).toBeNull();
  });
});
