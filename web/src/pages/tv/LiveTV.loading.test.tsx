import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVGuidePage, TVGuidePageQuery } from "@/api/v2/tv";
import {
  channel,
  cleanupLiveTVHarness,
  setLastChannel,
  iso,
  renderLiveTV,
  resetLiveTVHarness,
  server,
} from "./LiveTV.test-support";
import { rememberGuideView } from "@/lib/tv/guideView";
import LiveTV from "./LiveTV";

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

/** The rows a screen shows: twenty, from the one scrolled to. */
const shown = vi.hoisted(() => ({ goTo: (_index: number) => {} }));
vi.mock("@tanstack/react-virtual", async () => {
  const { useState } = await import("react");
  return {
    defaultRangeExtractor: (range: { startIndex: number; endIndex: number }) =>
      Array.from({ length: range.endIndex - range.startIndex + 1 }, (_, i) => range.startIndex + i),
    useVirtualizer: ({ count }: { count: number }) => {
      const [top, setTop] = useState(0);
      const goTo = (index: number) => setTop(Math.max(0, Math.min(index, count - 20)));
      shown.goTo = goTo;
      const end = Math.min(count, top + 20);
      const items = Array.from({ length: Math.max(0, end - top) }, (_, i) => ({
        index: top + i,
        key: top + i,
        start: (top + i) * 64,
      }));
      return {
        getVirtualItems: () => items,
        getTotalSize: () => count * 64,
        scrollToIndex: goTo,
        range: count > 0 ? { startIndex: top, endIndex: end - 1 } : null,
        measure: () => {},
      };
    },
  };
});

beforeEach(resetLiveTVHarness);
afterEach(cleanupLiveTVHarness);

const NOW = Date.parse("2026-01-02T18:10:00.000Z");
const LINEUP = 16_000;

/**
 * The guide of a lineup of 16,000 channels as the server answers it: pages of
 * at most `limit` channels, opened at an offset or a cursor, each with its
 * place in the list.
 */
function bigGuide(query: TVGuidePageQuery & { offset?: number }): TVGuidePage {
  const from = query.cursor ? Number(query.cursor) : (query.offset ?? 0);
  const to = Math.min(LINEUP, from + query.limit);
  return {
    start: query.start,
    end: query.end,
    server_time: iso(Date.now()),
    timezone: "UTC",
    utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
    lineup_revision: "rev",
    items: Array.from({ length: to - from }, (_, i) => ({
      channel: channel(`ch-${from + i}`, `Channel ${from + i}`, String(from + i + 1)),
      cells: [
        {
          start_at: query.start,
          end_at: query.end,
          status: "unavailable" as const,
          reason: "no_program" as const,
        },
      ],
    })),
    page: to < LINEUP ? { has_more: true, next_cursor: String(to) } : { has_more: false },
    position: { offset: from, total: LINEUP },
    summaries: {},
  };
}

const guideReads = () => server.guideQueries as (TVGuidePageQuery & { offset?: number })[];

async function openGuide() {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  vi.setSystemTime(NOW);
  vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(1280);
  rememberGuideView("profile-1", "grid");
  server.guide = bigGuide;
  renderLiveTV(<LiveTV />);
  const grid = await screen.findByRole("grid");
  await waitFor(() =>
    expect(within(grid).getAllByRole("rowheader")[0]).toHaveAccessibleName(/Channel 0/),
  );
  return grid;
}

describe("the Full Guide of a lineup of 16,000 channels", () => {
  it("opens with one read of the guide, and reads only a few blocks ahead once idle", async () => {
    await openGuide();
    // What is on screen: one block of fifty rows over one stretch.
    expect(guideReads()).toHaveLength(1);
    expect(guideReads()[0]!.limit).toBe(50);

    await act(() => vi.advanceTimersByTimeAsync(30_000));
    // Read ahead: the blocks below, and the stretch after. Never the lineup.
    expect(guideReads().length).toBeLessThanOrEqual(4);
  });

  it("goes to a later time reading the rows on screen only", async () => {
    await openGuide();
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    const before = guideReads().length;

    const later = within(screen.getByRole("group", { name: "Jump to a time" })).getByRole(
      "button",
      { name: "Later" },
    );
    fireEvent.click(later);
    fireEvent.click(later);
    fireEvent.click(later);
    await act(() => vi.advanceTimersByTimeAsync(2_000));

    // Nine hours on: the stretch there, for the block on screen, and what is read ahead of it.
    expect(guideReads().length - before).toBeLessThanOrEqual(4);
  });

  it("goes 8,000 rows down with one read opened there", async () => {
    await openGuide();
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    const before = guideReads().length;

    act(() => shown.goTo(8_000));
    await waitFor(() =>
      expect(screen.getAllByRole("rowheader")[0]).toHaveAccessibleName(/Channel 8000/),
    );

    const reads = guideReads().slice(before);
    expect(reads[0]).toMatchObject({ offset: 8_000, limit: 50 });
    expect(reads.length).toBeLessThanOrEqual(3);
  });

  it("counts the page's channels without reading the channel list page by page", async () => {
    server.channelTotal = LINEUP;
    await openGuide();
    expect(await screen.findByText(/16,000 channels/)).toBeInTheDocument();
    expect(server.listQueries.length).toBeGreaterThan(0);
    for (const query of server.listQueries as { limit?: number }[]) expect(query.limit).toBe(1);
  });

  it("keeps the details panel open while the rows scrolled to are read", async () => {
    const grid = await openGuide();
    fireEvent.click(within(grid).getAllByRole("gridcell")[0]!);
    expect(screen.getByRole("complementary")).toBeInTheDocument();
    let release!: () => void;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    server.guide = async (query: TVGuidePageQuery & { offset?: number }) => {
      if ((query.offset ?? 0) >= 7_000) await held;
      return bigGuide(query);
    };

    act(() => shown.goTo(8_000));
    await act(() => vi.advanceTimersByTimeAsync(1_000));

    // The rows are on their way; the panel stays, and the grid keeps its width.
    expect(screen.getByRole("complementary")).toBeInTheDocument();
    release();
    await waitFor(() =>
      expect(screen.getAllByRole("rowheader")[0]).toHaveAccessibleName(/Channel 8000/),
    );
  });

  it("opens at the channel watched last, also when that setting is read after the guide", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(NOW);
    vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(1280);
    rememberGuideView("profile-1", "grid");
    server.guide = bigGuide;
    server.channelsAround = (id: string) => {
      const at = Number(id.slice("ch-".length));
      return {
        items: [channel(id, `Channel ${at}`, String(at + 1))],
        lineup_revision: "rev",
        position: { offset: at, total: LINEUP },
      };
    };
    // The setting is still being read: it says the default meanwhile.
    setLastChannel(null, true);
    renderLiveTV(<LiveTV />);
    await act(() => vi.advanceTimersByTimeAsync(500));
    act(() => setLastChannel("ch-8000"));

    await waitFor(() =>
      expect(screen.getByRole("rowheader", { name: /Channel 8000/ })).toBeInTheDocument(),
    );
    // Nothing was read at the top of the list on the way.
    expect(guideReads().every((query) => (query.offset ?? 0) >= 7_000)).toBe(true);
  });
});
