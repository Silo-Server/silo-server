import { fireEvent, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVGuidePage, TVGuidePageQuery, TVOnNowItem } from "@/api/v2/tv";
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

beforeEach(resetLiveTVHarness);
afterEach(cleanupLiveTVHarness);

const NOW = Date.parse("2026-01-02T18:10:00.000Z");

/**
 * A film with its year, an episode of a series that began in 2021, a film the
 * server gives no year, one whose title already ends with its year, and one
 * with a year of zero.
 */
function yearsLineup(): TVOnNowItem[] {
  return [
    {
      channel: channel("ch-1", "Cinema One", "1"),
      now: slot("The Glass Horizon", NOW - 45 * MINUTE, NOW + 80 * MINUTE, {
        year: 2024,
        genres: ["Thriller"],
        content_rating: "PG-13",
      }),
      next: slot("Velvet Meridian", NOW + 80 * MINUTE, NOW + 185 * MINUTE, { year: 1999 }),
    },
    {
      channel: channel("ch-2", "Prestige Drama", "2"),
      now: slot("Harbor of Salt", NOW - 30 * MINUTE, NOW + 30 * MINUTE, {
        type: "episode",
        title: "The Lighthouse",
        series_title: "Harbor of Salt",
        season_number: 2,
        episode_number: 6,
        year: 2021,
      }),
    },
    {
      channel: channel("ch-3", "No Year", "3"),
      now: slot("Paper Lanterns", NOW - 10 * MINUTE, NOW + 50 * MINUTE, { genres: ["Drama"] }),
    },
    {
      channel: channel("ch-4", "Already There", "4"),
      now: slot("Blade of Tin (1982)", NOW - 10 * MINUTE, NOW + 50 * MINUTE, { year: 1982 }),
    },
    {
      channel: channel("ch-5", "Year Zero", "5"),
      now: slot("Tin Whistle", NOW - 10 * MINUTE, NOW + 50 * MINUTE, { year: 0 }),
    },
  ];
}

/** The same lineup as a guide: what is on now, then what follows, with the summaries. */
function yearsGuide(query: TVGuidePageQuery): TVGuidePage {
  const items = yearsLineup();
  const cut = (entry: NonNullable<TVOnNowItem["now"]>) => ({
    start_at: iso(Math.max(Date.parse(entry.program.start_at), Date.parse(query.start))),
    end_at: iso(Math.min(Date.parse(entry.program.end_at), Date.parse(query.end))),
    status: "program" as const,
    program: entry.program,
  });
  const summaries: TVGuidePage["summaries"] = {};
  for (const item of items) {
    for (const entry of [item.now, item.next]) {
      if (entry?.summary) summaries[entry.summary.media_item_id] = entry.summary;
    }
  }
  return {
    start: query.start,
    end: query.end,
    server_time: iso(Date.now()),
    timezone: "UTC",
    utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
    lineup_revision: "rev",
    page: { has_more: false },
    items: items.map((item) => {
      const cells = [cut(item.now!), ...(item.next ? [cut(item.next)] : [])];
      const first = Date.parse(cells[0]!.start_at);
      const last = Date.parse(cells.at(-1)!.end_at);
      const gap = (from: number, to: number) => ({
        start_at: iso(from),
        end_at: iso(to),
        status: "unavailable" as const,
        reason: "no_program" as const,
      });
      return {
        channel: item.channel,
        cells: [
          ...(first > Date.parse(query.start) ? [gap(Date.parse(query.start), first)] : []),
          ...cells.filter((cell) => Date.parse(cell.end_at) > Date.parse(cell.start_at)),
          ...(last < Date.parse(query.end)
            ? [gap(Math.max(last, Date.parse(query.start)), Date.parse(query.end))]
            : []),
        ].filter((cell) => Date.parse(cell.end_at) > Date.parse(cell.start_at)),
      };
    }),
    summaries,
  };
}

function atNow() {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.setSystemTime(NOW);
  server.onNow = [yearsLineup()];
  server.guide = yearsGuide;
}

describe("a program's year after its title", () => {
  it("is on every On Now card, with the series' year after the series and none where none is known", async () => {
    atNow();
    renderLiveTV(<LiveTV />);

    const film = within(await card("The Glass Horizon (2024)"));
    // The year is said once: the line of facts leaves it to the title.
    expect(film.getByText("Thriller · PG-13")).toBeInTheDocument();
    expect(film.getByText("Velvet Meridian (1999)")).toBeInTheDocument();
    expect(
      film.getByRole("progressbar", { name: "Progress of The Glass Horizon (2024)" }),
    ).toBeInTheDocument();

    // An episode: the series' own year after the series, the episode line as it was.
    const episode = within(await card("Harbor of Salt (2021)"));
    expect(episode.getByText("S2:E6 · The Lighthouse")).toBeInTheDocument();

    // No year from the server, a year of zero: the title alone, with no brackets.
    expect(await card("Paper Lanterns")).toBeInTheDocument();
    expect(await card("Tin Whistle")).toBeInTheDocument();
    // A title that already ends with its year keeps it once.
    expect(await card("Blade of Tin (1982)")).toBeInTheDocument();
    expect(screen.queryByText(/\(\)|\(0\)|\(1982\) \(1982\)/)).toBeNull();
  });

  it("is in the list, on the shelves and in the continue-watching panel", async () => {
    atNow();
    server.lastChannel = "ch-1";
    renderLiveTV(<LiveTV />);
    await card("The Glass Horizon (2024)");

    const stage = within(screen.getByText("Continue watching").closest("section")!);
    expect(stage.getByRole("heading", { level: 2 })).toHaveTextContent("The Glass Horizon (2024)");

    const layouts = within(screen.getByRole("group", { name: "Layout" }));
    fireEvent.click(layouts.getByRole("button", { name: "List" }));
    // The panel above names the film too; the list adds its own line.
    expect(await screen.findAllByText("The Glass Horizon (2024)")).toHaveLength(2);
    expect(screen.getByText("Harbor of Salt (2021)")).toBeInTheDocument();
    expect(screen.getByText("Paper Lanterns")).toBeInTheDocument();
    expect(screen.getByText("Blade of Tin (1982)")).toBeInTheDocument();

    fireEvent.click(layouts.getByRole("button", { name: "Shelves" }));
    expect(await card("Harbor of Salt (2021)")).toBeInTheDocument();
    expect(await card("Tin Whistle")).toBeInTheDocument();
  });

  it("is in a program's details and in what follows it", async () => {
    atNow();
    renderLiveTV(<LiveTV />);
    const film = within(await card("The Glass Horizon (2024)"));

    fireEvent.click(film.getByRole("button", { name: "Details of The Glass Horizon (2024)" }));

    const sheet = within(await screen.findByRole("dialog", { name: "Program details" }));
    expect(sheet.getByRole("heading", { name: "The Glass Horizon (2024)" })).toBeInTheDocument();
    expect(await sheet.findByText("Velvet Meridian (1999)")).toBeInTheDocument();
    // Not again as a fact of its own.
    expect(sheet.queryByText("2024")).toBeNull();
  });

  it("is in the Full Guide's cells, their names read aloud, and the side panel", async () => {
    atNow();
    rememberGuideView("profile-1", "grid");
    // Wide enough that the film after the one on air is drawn.
    vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(1280);
    renderLiveTV(<LiveTV />);
    const grid = within(await screen.findByRole("grid"));

    const film = grid.getByRole("gridcell", { name: /^The Glass Horizon/ });
    expect(film).toHaveAccessibleName("The Glass Horizon (2024), on now, 5:25 PM to 7:30 PM");
    expect(film).toHaveTextContent("The Glass Horizon (2024)");
    expect(grid.getByRole("gridcell", { name: /^Velvet Meridian/ })).toHaveAccessibleName(
      "Velvet Meridian (1999), 7:30 PM to 9:15 PM",
    );
    expect(grid.getByRole("gridcell", { name: /^Harbor of Salt/ })).toHaveAccessibleName(
      /^Harbor of Salt \(2021\), on now/,
    );
    expect(grid.getByRole("gridcell", { name: /^Paper Lanterns/ })).toHaveAccessibleName(
      /^Paper Lanterns, on now/,
    );
    expect(grid.getByRole("gridcell", { name: /^Blade of Tin/ })).toHaveAccessibleName(
      /^Blade of Tin \(1982\), on now/,
    );
    expect(grid.getByRole("gridcell", { name: /^Tin Whistle/ })).toHaveAccessibleName(
      /^Tin Whistle, on now/,
    );

    const panel = within(screen.getByRole("complementary"));
    expect(panel.getByRole("heading", { level: 2 })).toHaveTextContent("The Glass Horizon (2024)");
    expect(panel.getByText("Velvet Meridian (1999)")).toBeInTheDocument();
    expect(panel.queryByText("2024")).toBeNull();
    expect(HOUR).toBe(60 * MINUTE);
  });
});
