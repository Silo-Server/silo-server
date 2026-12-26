import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { TVLiveSession } from "@/api/v2/tvLive";

import { flush, session, setup } from "./liveSession.test-support";

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
});
afterEach(() => vi.useRealTimers());

describe("a heartbeat that never answers", () => {
  it("is given up after a few seconds, and the next ones are still sent", async () => {
    const signals: (AbortSignal | undefined)[] = [];
    const { controller, deps } = setup({
      heartbeat: vi.fn((_id: string, _paused: boolean, _stalls: unknown, signal?: AbortSignal) => {
        signals.push(signal);
        return new Promise<TVLiveSession>(() => {});
      }),
    });
    controller.watch("ch-a");
    await flush();
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(vi.mocked(deps.heartbeat).mock.calls.length).toBeGreaterThanOrEqual(10);
    expect(signals[0]?.aborted).toBe(true);
    expect(controller.getState().status).toBe("playing");
  });
});

describe("a first start that answers late, after its repeat", () => {
  it("does not stop the session its own repeat adopted", async () => {
    let first: (value: TVLiveSession) => void = () => {};
    let calls = 0;
    const { controller, deps } = setup({
      start: vi.fn((channelId: string) => {
        calls += 1;
        if (calls === 1) return new Promise<TVLiveSession>((resolve) => (first = resolve));
        // The repeat carries the same attempt, so the server answers the same session.
        return Promise.resolve(session({ id: "s-same", channel_id: channelId }));
      }),
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(36_000);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
    first(session({ id: "s-same", channel_id: "ch-a" }));
    await flush();
    expect(deps.stop).not.toHaveBeenCalled();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
  });

  it("takes the late answer when the repeat got none", async () => {
    let first: (value: TVLiveSession) => void = () => {};
    let calls = 0;
    const { controller, deps } = setup({
      start: vi.fn(() => {
        calls += 1;
        if (calls === 1) return new Promise<TVLiveSession>((resolve) => (first = resolve));
        return new Promise<TVLiveSession>(() => {});
      }),
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(40_000);
    first(session({ id: "s-late", channel_id: "ch-a" }));
    await vi.advanceTimersByTimeAsync(6_000);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
    expect(deps.stop).not.toHaveBeenCalled();
  });
});

describe("leaving while a lost answer waits to be asked again", () => {
  it("sends no start when nothing had gone out yet", async () => {
    let calls = 0;
    const { controller, deps } = setup({
      installationId: async () => {
        if (++calls === 1) throw new TypeError("Failed to fetch");
        return "install-1";
      },
    });
    controller.watch("ch-a");
    await flush();
    controller.leave();
    await vi.advanceTimersByTimeAsync(15_000);
    expect(deps.start).not.toHaveBeenCalled();
    // And the player is free at once for the next channel.
    controller.watch("ch-b");
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
  });
});

describe("a stream set up anew under a running session", () => {
  it("is waited for, however long the session has been watched", async () => {
    let reads = 0;
    const { controller, deps } = setup({
      // The server keeps the session and says it is starting until the new stream has segments.
      read: vi.fn(async (id: string) => session({ id, state: ++reads < 4 ? "starting" : "ready" })),
    });
    controller.watch("ch-a");
    await flush();
    await vi.advanceTimersByTimeAsync(60_000);
    controller.playerFailed();
    await vi.advanceTimersByTimeAsync(1_300);
    expect(deps.stop).not.toHaveBeenCalled();
    expect(controller.getState()).toMatchObject({ status: "starting", channelId: "ch-a" });
    await vi.advanceTimersByTimeAsync(4_000);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
    expect(deps.stop).not.toHaveBeenCalled();
  });
});

describe("a viewer who went on to a channel that cannot be tuned", () => {
  it("does not keep the channel they left alive for good", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    // The page is on another channel, which has not said what it is (its tune keeps failing).
    controller.unsettled("ch-b");
    await vi.advanceTimersByTimeAsync(60_000);
    controller.unsettled("ch-b");
    expect(deps.stop).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(2 * 60_000 + 2_000);
    expect(deps.stop).toHaveBeenCalledWith("session-1", { keepalive: false });
    expect(controller.getState()).toEqual({ status: "idle" });
  });

  it("keeps it when the tune that is pending is the same channel's own, or the next channel turns out to be live", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    controller.unsettled("ch-a");
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(deps.stop).not.toHaveBeenCalled();

    controller.unsettled("ch-b");
    await vi.advanceTimersByTimeAsync(60_000);
    controller.watch("ch-b");
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    // Replaced by the switch, never stopped by the timer.
    expect(deps.stop).not.toHaveBeenCalled();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
  });

  it("keeps it when the viewer comes straight back to it", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    controller.unsettled("ch-b");
    await vi.advanceTimersByTimeAsync(60_000);
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    expect(deps.stop).not.toHaveBeenCalled();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
  });
});

describe("the stalls a heartbeat tells of", () => {
  it("are the session's, in all, and start over with the next session", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    controller.stalled({ ms: 3_000, isNew: true });
    controller.stalled({ ms: 2_000, isNew: false });
    controller.stalled({ ms: 4_000, isNew: true });
    await vi.advanceTimersByTimeAsync(20_000);
    expect(vi.mocked(deps.heartbeat).mock.lastCall?.[2]).toEqual({ count: 2, ms: 9_000 });
    controller.watch("ch-b");
    await flush();
    expect(controller.stalls()).toEqual({ count: 0, ms: 0 });
  });
});
