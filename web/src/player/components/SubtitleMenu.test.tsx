import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { SubtitleMoveRow } from "../hooks/useSubtitleMove";
import type { PlayerSubtitleInfo } from "../types";
import { SubtitleMenu } from "./SubtitleMenu";

vi.mock("./SubtitleAppearancePanel", () => ({ SubtitleAppearancePanel: () => null }));

function openMenu(row: Partial<SubtitleMoveRow>) {
  const move = {
    position: "bottom",
    place: {},
    drawn: undefined,
    pickPreset: vi.fn(),
    fixedTrack: false,
    canMove: true,
    blocked: null,
    begin: vi.fn(),
    reset: vi.fn(),
    ...row,
  } satisfies SubtitleMoveRow;
  const menu = (now: SubtitleMoveRow) => (
    <SubtitleMenu
      tracks={[
        { index: 0, language: "en", codec: "pgs", source: "embedded" } as PlayerSubtitleInfo,
      ]}
      activeIndex={0}
      onSelect={vi.fn()}
      delayMs={0}
      onDelayChange={vi.fn()}
      move={now}
    />
  );
  const { rerender } = render(menu(move));
  fireEvent.click(screen.getAllByRole("button")[0]!);
  return { move, show: (next: Partial<SubtitleMoveRow>) => rerender(menu({ ...move, ...next })) };
}

it("keeps its rows in place when a preset takes a move back", () => {
  const { move, show } = openMenu({ place: { positionY: 30 } });
  const rows = () => screen.getAllByRole("menuitem").length;
  const before = rows();
  show({ place: {} });
  expect(rows()).toBe(before);
  const reset = screen.getByRole("menuitem", { name: "Reset position" });
  expect(reset).toHaveAttribute("aria-disabled", "true");
  fireEvent.click(reset);
  expect(move.reset).not.toHaveBeenCalled();
});

it.each([
  ["with free places", true, "track" as const],
  ["without free places", false, "track" as const],
  ["in picture in picture", true, "output" as const],
])(
  "offers no presets for a track with a fixed place, %s, and says why",
  (_case, canMove, blocked) => {
    const { move } = openMenu({ fixedTrack: true, canMove, blocked });
    const top = screen.getByRole("menuitemradio", { name: "Top" });
    fireEvent.click(top);
    expect(move.pickPreset).not.toHaveBeenCalled();
    expect(top).toHaveAttribute("aria-disabled", "true");
    expect(screen.getAllByText("These subtitles have a fixed place")).toHaveLength(1);
  },
);
