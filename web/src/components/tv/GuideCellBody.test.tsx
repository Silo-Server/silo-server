import { describe, expect, it } from "vitest";
import { render, renderHook } from "@testing-library/react";
import type { TVGuideCell, TVProgramSummary } from "@/api/v2/tv";
import { useT } from "@/i18n";
import type { GuideCell } from "@/lib/tv/guide";
import { cellTextIsCut, describeGuideCell, episodeNameFloor } from "./guideCell";
import { GuideCellBody } from "./GuideCellBody";

const START = Date.parse("2026-01-02T19:00:00Z");
const HOUR = 3_600_000;
const iso = (ms: number) => new Date(ms).toISOString();

function cellOf(cell: Partial<TVGuideCell>): GuideCell {
  const whole = { start_at: iso(START), end_at: iso(START + 2 * HOUR), ...cell } as TVGuideCell;
  return { key: "c", startMs: START, endMs: START + 2 * HOUR, cell: whole };
}

const program = (extra: Record<string, unknown> = {}) =>
  cellOf({
    status: "program",
    program: {
      id: "p",
      channel_id: "c",
      title: "Voyage",
      start_at: iso(START),
      end_at: iso(START + 2 * HOUR),
      categories: [],
      is_live: false,
      is_new: false,
      media_item_id: "m1",
      ...extra,
    },
  } as Partial<TVGuideCell>);
const episode = () => program({ season_number: 1, episode_number: 9, subtitle: "Racing Clouds" });
const block = () =>
  cellOf({
    status: "block",
    block: { start_at: iso(START), end_at: iso(START + 2 * HOUR), program_count: 18 },
  } as Partial<TVGuideCell>);

const summaries = { m1: { year: 2019 } as TVProgramSummary };
const describe_ = (cell: GuideCell) =>
  describeGuideCell(cell, {
    t: renderHook(() => useT()).result.current,
    summaries,
    onNow: false,
    timeZone: "UTC",
  });

function body(cell: GuideCell, compact: boolean, visibleWidth = 400) {
  const content = describe_(cell);
  const view = render(
    <GuideCellBody
      content={content}
      visibleWidth={visibleWidth}
      compact={compact}
      thumbnails={false}
    />,
  );
  return { content, text: view.container.textContent ?? "", view };
}

describe("a guide cell in compact rows", () => {
  it("shows a film's title and year, and no times", () => {
    const { text } = body(program(), true);
    expect(text).toBe("Voyage (2019)");
  });

  it("shows an episode's number and name after the title and year, and no times", () => {
    const { text, view } = body(episode(), true);
    expect(text).toBe("Voyage (2019)S1:E9 · Racing Clouds");
    // The number stands by itself, so it can be kept whole where the name does not fit.
    expect(view.getByText("S1:E9")).toBeInTheDocument();
  });

  it("keeps the dot out of the name's own direction, so a right-to-left name follows it", () => {
    const hebrew = "הספינה האחרונה בנמל";
    const { view } = body(program({ season_number: 1, episode_number: 2, subtitle: hebrew }), true);
    const name = view.getByText(hebrew);
    expect(name).toHaveAttribute("dir", "auto");
    expect(name.textContent).toBe(hebrew);
    // The number and the dot are in the cell's direction, before the name.
    expect(view.getByTestId("guide-cell-episode").textContent).toBe(`S1:E2 · ${hebrew}`);
    expect(view.getByText("·", { exact: false, selector: "span:not([dir])" })).not.toContainElement(
      name,
    );
  });

  it("asks room for eight characters of a name, or for all of a shorter one, before showing it", () => {
    expect(episodeNameFloor("Racing Clouds")).toBe(8);
    expect(episodeNameFloor("Pilot")).toBe(5);
    expect(episodeNameFloor("הספינה האחרונה בנמל")).toBe(8);
    // The room asked of the layout: those characters, the dot and a little air.
    const long = body(episode(), true);
    expect(long.view.getByTestId("guide-cell-episode-name").style.minWidth).toBe("11ch");
    long.view.unmount();
    const short = body(program({ season_number: 1, episode_number: 1, subtitle: "Pilot" }), true);
    expect(short.view.getByTestId("guide-cell-episode-name").style.minWidth).toBe("8ch");
  });

  it("shows a run of short programs by its count alone", () => {
    expect(body(block(), true).text).toBe("18 short programs");
  });

  it("keeps the times in the label, and offers it as a tooltip at any width", () => {
    for (const cell of [program(), episode(), block()]) {
      const content = describe_(cell);
      expect(content.label).toContain("7:00 PM to 9:00 PM");
      expect(cellTextIsCut(content, 900, true)).toBe(true);
    }
  });
});

describe("a guide cell in comfortable rows", () => {
  it("shows the times as before", () => {
    expect(body(program(), false).text).toBe("Voyage (2019)7:00 PM – 9:00 PM");
    expect(body(episode(), false).text).toBe(
      "Voyage (2019)S1:E9 · Racing Clouds · 7:00 PM – 9:00 PM",
    );
    expect(body(block(), false).text).toBe("18 short programs7:00 PM – 9:00 PM · 2h 0m");
  });

  it("offers a tooltip only where the text may be cut", () => {
    expect(cellTextIsCut(describe_(program()), 900, false)).toBe(false);
    expect(cellTextIsCut(describe_(program()), 200, false)).toBe(true);
  });
});

describe("a guide cell's chip", () => {
  it("marks a premiere as the details do, in place of a first airing", () => {
    expect(body(program({ is_premiere: true }), false).text).toContain("Premiere");
    const both = body(program({ is_premiere: true, is_new: true }), false).text;
    expect(both).toContain("Premiere");
    expect(both).not.toContain("New");
  });
});
