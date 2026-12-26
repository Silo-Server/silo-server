import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { V2ProblemError } from "@/api/v2/request";

import { flush, setup } from "./liveSession.test-support";

beforeEach(() => {
  vi.useFakeTimers();
});
afterEach(() => {
  vi.useRealTimers();
});

/** The 503 a start is answered when its source sends a repeating clip. */
function repeatingClip(): V2ProblemError {
  return new V2ProblemError(
    "test",
    {
      type: "https://siloserver.org/docs/api/v2/problems/dependency_unavailable",
      title: "Dependency unavailable",
      status: 503,
      detail:
        "The channel's source is sending a repeating placeholder clip instead of the channel.",
      instance: "urn:silo:request:test",
      errors: [{ location: "path.channel_id", code: "repeating_clip", detail: "repeating clip" }],
    },
    30,
  );
}

describe("a start an administrator stopped", () => {
  it("says so, and is not started again by itself", async () => {
    const { controller, deps } = setup({
      start: vi.fn(async () => {
        throw v2Problem(409, "tv_stream_stopped", "An administrator stopped this stream.");
      }),
    });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "stopped" },
    });
    await vi.advanceTimersByTimeAsync(30 * 60_000);
    expect(deps.start).toHaveBeenCalledTimes(1);
  });
});

describe("a channel whose source sends a repeating clip", () => {
  it("says so, and is not started again by itself", async () => {
    const { controller, deps } = setup({
      start: vi.fn(async () => {
        throw repeatingClip();
      }),
    });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "repeating_clip" },
    });
    await vi.advanceTimersByTimeAsync(30 * 60_000);
    expect(deps.start).toHaveBeenCalledTimes(1);
  });
});
