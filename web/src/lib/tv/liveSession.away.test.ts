import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import type { TVLiveSession } from "@/api/v2/tvLive";

import { flush, session, setup } from "./liveSession.test-support";

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
});
afterEach(() => vi.useRealTimers());

describe("while the viewer is on a channel that has not said what it is", () => {
  it("does not start the channel they left again when its session ends", async () => {
    const { controller, starts } = setup();
    controller.watch("ch-a");
    await flush();
    controller.unsettled("ch-b");
    controller.sessionEnded("session-1", "ingest_ended");
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(starts).toHaveLength(1);
    expect(controller.getState()).toEqual({ status: "idle" });
  });

  it("keeps the channel they left when they come back to it before it has said what it is again", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    controller.unsettled("ch-b");
    await vi.advanceTimersByTimeAsync(60_000);
    // Back on A, whose own re-check is still on its way.
    controller.unsettled("ch-a");
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(deps.stop).not.toHaveBeenCalled();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
  });
});

describe("leaving while a repeat is on its way and the first start has already answered late", () => {
  it("stops the session that is known, and sends no further start", async () => {
    const { controller, deps } = setup();
    const resolvers: ((value: TVLiveSession) => void)[] = [];
    vi.mocked(deps.start).mockImplementation(
      () => new Promise<TVLiveSession>((resolve) => resolvers.push(resolve)),
    );
    controller.watch("ch-a");
    // The first request runs out its deadline; the repeat goes out.
    await vi.advanceTimersByTimeAsync(36_000);
    expect(resolvers).toHaveLength(2);
    resolvers[0]!(session({ id: "s-late", channel_id: "ch-a" }));
    await flush();
    controller.leave();
    await vi.advanceTimersByTimeAsync(15_000);
    expect(deps.stop).toHaveBeenCalledWith("s-late", { keepalive: false });
    expect(vi.mocked(deps.start).mock.calls).toHaveLength(2);
  });
});

describe("a heartbeat that says the stream is being set up anew", () => {
  it("counts the time to become ready from then", async () => {
    let calls = 0;
    let beats = 0;
    const { controller, deps } = setup({
      start: vi.fn(async (channelId: string) => {
        if (++calls === 2) throw v2Problem(409, "tv_stream_limit_reached", "Full.");
        return session({ id: `session-${calls}`, channel_id: channelId });
      }),
      heartbeat: vi.fn(async (id: string) =>
        session({ id, state: ++beats >= 4 ? "starting" : "ready" }),
      ),
      read: vi.fn(async (id: string) => session({ id, state: "starting" })),
    });
    controller.watch("ch-a");
    await flush();
    // A minute of watching, then the fourth heartbeat says "starting".
    await vi.advanceTimersByTimeAsync(61_000);
    controller.watch("ch-b");
    await flush();
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(3_000);
    // Waited for, not given up at once as a channel that never started.
    expect(deps.stop).not.toHaveBeenCalled();
    expect(controller.getState()).toMatchObject({ status: "starting", channelId: "ch-a" });
  });
});
