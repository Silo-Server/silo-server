import { describe, expect, it } from "vitest";
import type { TVOnNowItem } from "@/api/v2/tv";
import type { GuideCell } from "@/lib/tv/guide";
import { playingInBlock } from "./panelData";

const at = (time: string) => Date.parse(`2026-01-02T${time}Z`);
const iso = (ms: number) => new Date(ms).toISOString();

function slot(startMs: number, endMs: number) {
  return {
    program: { id: `p-${startMs}`, title: "Clip", start_at: iso(startMs), end_at: iso(endMs) },
  } as NonNullable<TVOnNowItem["now"]>;
}

/** A block from 09:00 to 12:00, drawn from `shownFrom` (the guide holds no earlier time). */
function block(shownFrom: string): GuideCell {
  return {
    key: "c1:block",
    startMs: at(shownFrom),
    endMs: at("12:00:00"),
    cell: {
      status: "block",
      block: { start_at: iso(at("09:00:00")), end_at: iso(at("12:00:00")), program_count: 600 },
    },
  } as unknown as GuideCell;
}

describe("playingInBlock", () => {
  it("names a program that starts inside the block", () => {
    const playing = slot(at("10:00:05"), at("10:00:25"));
    expect(playingInBlock(block("09:00:00"), playing, at("10:00:10"))).toBe(playing);
  });

  it("goes by the block's own times, not by a cell the held time cuts short", () => {
    // The guide holds time from 10:00: the cell starts there, the block at 09:00.
    const playing = slot(at("09:59:50"), at("10:00:30"));
    expect(playingInBlock(block("10:00:00"), playing, at("10:00:10"))).toBe(playing);
  });

  it("names nothing that starts when the block has ended, nor once the block is over", () => {
    const after = slot(at("12:00:00"), at("13:00:00"));
    expect(playingInBlock(block("09:00:00"), after, at("11:59:59"))).toBeUndefined();
    const last = slot(at("11:59:50"), at("12:00:00"));
    expect(playingInBlock(block("09:00:00"), last, at("12:00:01"))).toBeUndefined();
  });
});
