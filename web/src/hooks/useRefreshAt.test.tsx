import { renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useRefreshAt } from "./useRefreshAt";

const SECOND = 1_000;

function setVisibility(state: "visible" | "hidden") {
  Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
  document.dispatchEvent(new Event("visibilitychange"));
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(Date.parse("2026-01-02T18:00:00.000Z"));
  setVisibility("visible");
});
afterEach(() => {
  setVisibility("visible");
  vi.useRealTimers();
});

/** A view whose every answer names an instant `aheadMs` after it was asked. */
function renderView(aheadMs: number, options?: { idleMs?: number }) {
  const asked: number[] = [];
  const view = renderHook(
    ({ dueMs }: { dueMs: number | null }) =>
      useRefreshAt(
        dueMs,
        () => {
          asked.push(Date.now());
          view.rerender({ dueMs: Date.now() + aheadMs });
        },
        options,
      ),
    { initialProps: { dueMs: Date.now() + aheadMs } as { dueMs: number | null } },
  );
  return { asked, view };
}

describe("useRefreshAt", () => {
  it("asks once the instant has passed, and not before", () => {
    const { asked } = renderView(60 * SECOND);

    vi.advanceTimersByTime(59 * SECOND);
    expect(asked).toHaveLength(0);
    vi.advanceTimersByTime(3 * SECOND);
    expect(asked).toHaveLength(1);
  });

  it("asks at most every twenty seconds, however short the programs are", () => {
    // Clips five seconds long: each answer is out of date five seconds later.
    const { asked } = renderView(5 * SECOND);

    vi.advanceTimersByTime(60 * SECOND);

    expect(asked).toHaveLength(3);
  });

  it("asks nothing in a hidden tab, and once at its return if the instant has passed", () => {
    const { asked } = renderView(30 * SECOND);
    setVisibility("hidden");

    vi.advanceTimersByTime(10 * 60 * SECOND);
    expect(asked).toHaveLength(0);

    setVisibility("visible");
    vi.advanceTimersByTime(0);
    expect(asked).toHaveLength(1);
  });

  it("asks every few minutes when nothing on screen names an instant", () => {
    const asked: number[] = [];
    renderHook(() => useRefreshAt(null, () => asked.push(Date.now()), { idleMs: 5 * 60 * SECOND }));

    vi.advanceTimersByTime(4 * 60 * SECOND);
    expect(asked).toHaveLength(0);
    vi.advanceTimersByTime(7 * 60 * SECOND);
    expect(asked).toHaveLength(2);
  });

  it("asks nothing at all without an instant or an idle interval", () => {
    const asked: number[] = [];
    renderHook(() => useRefreshAt(null, () => asked.push(Date.now())));

    vi.advanceTimersByTime(60 * 60 * SECOND);
    expect(asked).toHaveLength(0);
  });
});
