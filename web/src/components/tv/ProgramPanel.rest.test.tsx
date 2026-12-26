// @vitest-environment jsdom
import { act, cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { TVChannel, TVProgram } from "@/api/v2/tv";

import type { PanelData } from "./panelData";
import { PROGRAM_READ_REST_MS, ProgramPanel } from "./ProgramPanel";

/** Every programme the panel asked the server for, in order; undefined is "not asking". */
const asked: (string | undefined)[] = [];
vi.mock("@/hooks/queries/tv", () => ({
  useTVProgram: (id: string | undefined) => {
    if (asked.at(-1) !== id) asked.push(id);
    return { data: undefined };
  },
}));
vi.mock("react-router", () => ({ Link: ({ children }: { children: unknown }) => children }));

beforeEach(() => {
  asked.length = 0;
  vi.useFakeTimers();
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const channel: TVChannel = {
  id: "ch-1",
  name: "Harbour One",
  mode: "live",
  tags: [],
  favorite: false,
  listed: true,
};
const start = Date.parse("2026-01-02T18:00:00.000Z");
const panelOf = (id: string): PanelData => ({
  channel,
  program: {
    id,
    channel_id: "ch-1",
    title: `Programme ${id}`,
    start_at: new Date(start).toISOString(),
    end_at: new Date(start + 3_600_000).toISOString(),
    categories: [],
    is_live: false,
    is_new: false,
  } as TVProgram,
  summary: undefined,
  startMs: start,
  endMs: start + 3_600_000,
  onNow: false,
  upNext: [],
});
const draw = (id: string) => (
  <ProgramPanel
    panel={panelOf(id)}
    nowMs={start}
    timeZone="UTC"
    onToggleFavorite={() => {}}
    headingId="h"
  />
);

it("asks for a programme's own read at once when the panel opens, and waits for the selection to rest when it moves", async () => {
  const view = render(draw("p1"));
  // Just opened: asked at once.
  expect(asked).toEqual(["p1"]);
  // An arrow key held down: the selection passes over thirty cells.
  for (let cell = 2; cell <= 30; cell++) {
    view.rerender(draw(`p${cell}`));
    await act(async () => void (await vi.advanceTimersByTimeAsync(40)));
  }
  // Nothing was asked for any cell passed over, and nothing is in flight meanwhile.
  expect(asked).toEqual(["p1", undefined]);
  await act(async () => void (await vi.advanceTimersByTimeAsync(PROGRAM_READ_REST_MS)));
  // It came to rest: that programme, once.
  expect(asked).toEqual(["p1", undefined, "p30"]);
});
