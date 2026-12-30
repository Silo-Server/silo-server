// @vitest-environment jsdom
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { markPlayable, markUnplayable } from "@/lib/tv/unplayable";

import { UnplayableMark } from "./UnplayableMark";

beforeEach(() => void vi.useFakeTimers());
afterEach(() => {
  cleanup();
  // What a test found is forgotten before the next.
  vi.advanceTimersByTime(25 * 60 * 60 * 1000);
  vi.useRealTimers();
});

it("marks a channel once a start of it was refused as unplayable, and only that channel", () => {
  render(
    <>
      <UnplayableMark channel={{ id: "ch-a" }} />
      <UnplayableMark channel={{ id: "ch-b" }} />
    </>,
  );
  expect(screen.queryByText("Can’t be played")).toBeNull();
  act(() => markUnplayable("ch-a"));
  expect(screen.getAllByText("Can’t be played")).toHaveLength(1);
  act(() => markPlayable("ch-a"));
  expect(screen.queryByText("Can’t be played")).toBeNull();
});

it("marks a channel the server says cannot be played, until this tab has played it", () => {
  render(<UnplayableMark channel={{ id: "ch-a", unplayable: "unsupported" }} />);
  expect(screen.getByText("Can’t be played")).toBeVisible();
  act(() => markPlayable("ch-a"));
  expect(screen.queryByText("Can’t be played")).toBeNull();
});

it("takes the mark away when the day is over, without waiting for something else to redraw it", () => {
  render(<UnplayableMark channel={{ id: "ch-a" }} />);
  act(() => markUnplayable("ch-a"));
  expect(screen.getByText("Can’t be played")).toBeVisible();
  act(() => {
    vi.advanceTimersByTime(24 * 60 * 60 * 1000 + 1_000);
  });
  expect(screen.queryByText("Can’t be played")).toBeNull();
});

it("forgets after a day, as the server does", () => {
  markUnplayable("ch-a");
  vi.advanceTimersByTime(25 * 60 * 60 * 1000);
  render(<UnplayableMark channel={{ id: "ch-a" }} />);
  expect(screen.queryByText("Can’t be played")).toBeNull();
});
