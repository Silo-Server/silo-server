import { act, renderHook } from "@testing-library/react";
import { toast } from "sonner";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
import { appearanceCache, storage } from "@/utils/storage";

import { useShowThenSave } from "./settingWriteOffline";

// A spy on the real toast, not a module mock: in a shared vmThreads worker
// another file may load sonner first, and the mock then misses this module.
const toastError = vi.spyOn(toast, "error").mockImplementation(() => 0);

function problem(status: number) {
  return new V2ProblemError("op", {
    type: "https://siloserver.org/docs/api/v2/problems/validation_failed",
    title: "Rejected",
    status,
    detail: "Rejected",
  } as never);
}

const CACHE_KEY = storage.KEYS.UI_TEXT_SCALE;
const REJECTED = problem(422);

// A macrotask runs only after every queued settle handler has.
const settled = () => new Promise((resolve) => setTimeout(resolve, 0));

describe("useShowThenSave after an online failure", () => {
  beforeEach(() => {
    toastError.mockClear();
    appearanceCache.set(CACHE_KEY, "normal", null);
  });

  /**
   * Runs the steps in order: a string picks that value; [i, outcome] settles
   * the i-th pick's save with outcome (an Error rejects). Returns what is shown
   * and cached at the end.
   */
  async function run(steps: Array<string | [number, unknown]>) {
    const settles: Array<(outcome: unknown) => void> = [];
    let reconciled = 0;
    const { result } = renderHook(() => useShowThenSave(null));
    let current = "normal";
    for (const step of steps) {
      if (typeof step !== "string") {
        const [i, outcome] = step;
        await act(async () => {
          settles[i]!(outcome);
          await settled();
        });
        continue;
      }
      result.current({
        key: "ui.text_scale",
        cacheKey: CACHE_KEY,
        value: step,
        previous: current,
        show: (v: string) => {
          current = v;
        },
        save: () =>
          new Promise((resolve, reject) =>
            settles.push((outcome) => (outcome instanceof Error ? reject(outcome) : resolve(0))),
          ),
        reconcile: () => {
          reconciled++;
        },
      });
    }
    return { shown: current, cached: appearanceCache.get(CACHE_KEY, null), reconciled };
  }

  it("puts back the value from before two rejected changes", async () => {
    expect(await run(["large", "x-large", [0, REJECTED], [1, REJECTED]])).toEqual({
      shown: "normal",
      cached: "normal",
      reconciled: 0,
    });
  });

  it("puts back an earlier change that saved", async () => {
    expect(await run(["large", "x-large", [0, "saved"], [1, REJECTED]])).toEqual({
      shown: "large",
      cached: "large",
      reconciled: 0,
    });
  });

  it("keeps a later change that saved over an earlier one that lands after it", async () => {
    expect(
      await run(["large", "x-large", [1, REJECTED], "small", [2, "saved"], [0, "saved"]]),
    ).toEqual({ shown: "small", cached: "small", reconciled: 0 });
  });

  // These may have saved, so the settings re-read decides what shows: the
  // caller shows and caches what the server holds once it has finished.
  it.each([
    ["408", problem(408)],
    ["network", new TypeError("Failed to fetch")],
  ])("hands an ambiguous %s failure to the caller to reconcile", async (_label, error) => {
    expect(await run(["large", [0, error]])).toEqual({
      shown: "large",
      cached: "large",
      reconciled: 1,
    });
    expect(toastError).not.toHaveBeenCalled();
  });

  // The earlier change may have been stored, so what a later rejection puts
  // back can be older than the server's value: the re-read decides (#5252).
  it.each<[string, Array<string | [number, unknown]>]>([
    ["before", ["large", "x-large", [0, problem(502)], [1, REJECTED]]],
    ["after", ["large", "x-large", [1, REJECTED], [0, problem(502)]]],
  ])(
    "reconciles a rejection that follows an ambiguous failure of a change it replaced (%s it)",
    async (_order, steps) => {
      const end = await run(steps);
      expect(end.reconciled).toBe(1);
    },
  );
});
