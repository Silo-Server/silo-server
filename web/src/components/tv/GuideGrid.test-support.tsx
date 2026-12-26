import type { ComponentProps } from "react";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterAll, beforeAll, vi } from "vitest";
import type { TVChannel } from "@/api/v2/tv";
import type { GuideCell, GuideRow, GuideWindow } from "@/lib/tv/guide";
import { fromColumn, setGuideColumnWidth } from "@/lib/tv/guideColumn";
import type { GuideSheet } from "@/lib/tv/guideSheet";
import { GuideGrid, type GuideSelection } from "./GuideGrid";

export { fromColumn };

// What the grid's test files share: a small guide, a way to draw it, and the
// keys and focus helpers. Each file declares its own mock of the row
// virtualizer, since vi.mock applies to the file that calls it.

export const START = Date.parse("2026-01-02T18:00:00.000Z");
export const HOUR = 60 * 60 * 1000;
export const NOW = START + 1.5 * HOUR;
export const iso = (ms: number) => new Date(ms).toISOString();

const sheetsOfWindows = new WeakMap<GuideWindow, GuideSheet>();

/** A sheet of one window whose rows are the whole list: a short lineup, a test. One window, one sheet. */
export function sheetOfWindow(window: GuideWindow): GuideSheet {
  const held = sheetsOfWindows.get(window);
  if (held) return held;
  const sheet: GuideSheet = {
    total: window.rows.length,
    blocks: [{ ...window, offset: 0 }],
    lineupRevision: window.lineupRevision,
    summaries: window.summaries,
    startMs: window.startMs,
    endMs: window.endMs,
  };
  sheetsOfWindows.set(window, sheet);
  return sheet;
}

export const emptyGuide: GuideWindow = {
  rows: [],
  startMs: START,
  endMs: START + 6 * HOUR,
  lineupRevision: "rev",
  clockOffsetMs: 0,
  summaries: {},
};

export function channel(id: string, name: string, number?: string): TVChannel {
  return { id, name, number, mode: "scheduled", tags: [], favorite: false, listed: true };
}

/** One program an hour, named `<name> <hour>`; the series row carries episode numbers. */
export function row(id: string, name: string, episodes = false): GuideRow {
  const cells: GuideCell[] = Array.from({ length: 6 }, (_, hour) => {
    const startAt = iso(START + hour * HOUR);
    const endAt = iso(START + (hour + 1) * HOUR);
    return {
      key: `${id}:${startAt}`,
      startMs: START + hour * HOUR,
      endMs: START + (hour + 1) * HOUR,
      cell: {
        start_at: startAt,
        end_at: endAt,
        status: "program",
        program: {
          id: `${id}-${hour}`,
          channel_id: id,
          title: episodes ? name : `${name} ${hour}`,
          ...(episodes
            ? { season_number: 2, episode_number: hour + 1, subtitle: `Part ${hour + 1}` }
            : {}),
          start_at: startAt,
          end_at: endAt,
          categories: [],
          is_live: false,
          is_new: false,
        },
      },
    };
  });
  return { channel: channel(id, name, id === "a" ? "5" : undefined), cells };
}

export const guide: GuideWindow = {
  ...emptyGuide,
  rows: [row("a", "Movies"), row("b", "Voyage", true), row("c", "News")],
};

export interface GridOptions {
  onHover?: ComponentProps<typeof GuideGrid>["onHover"];
  guide?: GuideWindow;
  nowMs?: number;
  timeZone?: string;
  compact?: boolean;
  /** The schedule the lanes span, when it is more than the guide holds. */
  span?: { fromMs: number; toMs: number };
  /** The channel column's width; `null` leaves it as the viewer has it. */
  column?: number | null;
}

/** The channel column most of these tests' arithmetic was written for. */
export const CHANNEL_COLUMN = 208;

export function renderGrid(options: GridOptions = {}, selection: GuideSelection | null = null) {
  const handlers = {
    onSelect: vi.fn(),
    onDetails: vi.fn(),
    onTune: vi.fn(),
    onToggleFavorite: vi.fn(),
    onView: vi.fn(),
  };
  const draw = (next: GridOptions = {}) => (
    <GuideGrid
      guide={sheetOfWindow(next.guide ?? options.guide ?? guide)}
      nowMs={options.nowMs ?? NOW}
      timeZone={options.timeZone ?? "UTC"}
      selection={selection}
      compact={options.compact}
      span={next.span ?? options.span}
      onHover={options.onHover}
      {...handlers}
    />
  );
  if (options.column !== null) setGuideColumnWidth(options.column ?? CHANNEL_COLUMN);
  const view = render(draw());
  return { ...view, ...handlers, draw, grid: screen.getByRole("grid") };
}

/** The guide with its rows running on for `hours` more, or starting that much earlier. */
export function longer(hours: number, where: "after" | "before"): GuideWindow {
  const extra = (id: string, name: string, hour: number): GuideCell => {
    const startMs = START + hour * HOUR;
    return {
      key: `${id}:program:${id}-${hour}`,
      startMs,
      endMs: startMs + HOUR,
      cell: {
        start_at: iso(startMs),
        end_at: iso(startMs + HOUR),
        status: "program",
        program: {
          id: `${id}-${hour}`,
          channel_id: id,
          title: `${name} ${hour}`,
          start_at: iso(startMs),
          end_at: iso(startMs + HOUR),
          categories: [],
          is_live: false,
          is_new: false,
        },
      },
    };
  };
  const hoursAdded = Array.from({ length: hours }, (_, index) =>
    where === "after" ? 6 + index : index - hours,
  );
  return {
    ...guide,
    startMs: where === "before" ? START - hours * HOUR : START,
    endMs: where === "after" ? START + (6 + hours) * HOUR : START + 6 * HOUR,
    rows: guide.rows.map((entry) => {
      const added = hoursAdded.map((hour) => extra(entry.channel.id, entry.channel.name, hour));
      return {
        ...entry,
        cells: where === "after" ? [...entry.cells, ...added] : [...added, ...entry.cells],
      };
    }),
  };
}

export const tabStops = (grid: HTMLElement) => [
  ...grid.querySelectorAll<HTMLElement>('[tabindex="0"]'),
];
export const focusFirstChannel = () =>
  act(() => screen.getByRole("button", { name: "Watch 5 Movies" }).focus());
export const press = (key: string) => fireEvent.keyDown(document.activeElement!, { key });

/** Gives every element a width, as a laid-out page would: jsdom lays nothing out. */
export function giveElementsWidth(width = 1280) {
  let restore: PropertyDescriptor | undefined;
  beforeAll(() => {
    restore = Object.getOwnPropertyDescriptor(Element.prototype, "clientWidth");
    Object.defineProperty(Element.prototype, "clientWidth", {
      configurable: true,
      get: () => width,
    });
  });
  afterAll(() => {
    if (restore) Object.defineProperty(Element.prototype, "clientWidth", restore);
  });
}

/** Moves focus along the first row to its last held cell. */
export function focusLastHeldCell() {
  focusFirstChannel();
  press("ArrowRight");
  press("ArrowRight");
  for (let step = 0; step < 4; step++) press("ArrowRight");
}
