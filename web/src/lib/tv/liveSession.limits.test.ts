import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { StaleApiRequestContextError } from "@/api/client";
import { v2Problem } from "@/api/v2/problems.test-support";
import { V2TransportError } from "@/api/v2/request";
import type { TVLiveSession, TVLiveSessionStart } from "@/api/v2/tvLive";

import { flush, session, setup } from "./liveSession.test-support";

const T0 = Date.parse("2026-01-02T09:00:00.000Z");
beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(T0);
});
afterEach(() => vi.useRealTimers());

describe("a start that never answers", () => {
  /** A server that answers nothing, or refuses the connection, until `up`. */
  function silent(how: "hangs" | "drops") {
    const net = { up: false };
    const kit = setup({
      start: vi.fn((channelId: string, body: TVLiveSessionStart, signal?: AbortSignal) => {
        asked.push({ atMs: Date.now() - T0, channelId, body, signal });
        if (net.up)
          return Promise.resolve(session({ id: `ok-${channelId}`, channel_id: channelId }));
        if (how === "drops") return Promise.reject(new TypeError("Failed to fetch"));
        return new Promise<TVLiveSession>((_resolve, reject) => {
          signal?.addEventListener("abort", () =>
            reject(new DOMException("aborted", "AbortError")),
          );
        });
      }),
    });
    const asked: {
      atMs: number;
      channelId: string;
      body: TVLiveSessionStart;
      signal?: AbortSignal;
    }[] = [];
    return { ...kit, net, asked };
  }

  it("is given a deadline and asked again under the same attempt, and does not hold up the next channel", async () => {
    const { controller, net, asked } = silent("hangs");
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(34_000);
    expect(asked[0]!.signal!.aborted).toBe(false);
    await vi.advanceTimersByTimeAsync(12_500);
    expect(asked[0]!.signal!.aborted).toBe(true);
    expect(asked.map(({ body }) => body.attempt_id)).toEqual(["id-2", "id-2"]);
    expect(controller.getState()).toEqual({ status: "recovering", channelId: "ch-a" });

    net.up = true;
    controller.watch("ch-b");
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
  });

  it("is asked again further apart for ten minutes, always as the same start, then left to the viewer", async () => {
    const { controller, deps, net, asked } = silent("drops");
    net.up = true;
    controller.watch("ch-a");
    await flush();
    net.up = false;
    asked.length = 0;
    controller.watch("ch-b");
    await vi.advanceTimersByTimeAsync(9 * 60_000);
    expect(asked.slice(0, 7).map(({ atMs }) => atMs / 1000)).toEqual([0, 1, 3, 7, 15, 30, 45]);
    // The server takes a repeat only when it names the same session to replace.
    expect(new Set(asked.map(({ body }) => JSON.stringify(body))).size).toBe(1);
    expect(asked[0]!.body.replace_session_id).toBe("ok-ch-a");
    expect(controller.getState()).toEqual({ status: "recovering", channelId: "ch-b" });

    await vi.advanceTimersByTimeAsync(2 * 60_000);
    const count = asked.length;
    await vi.advanceTimersByTimeAsync(30 * 60_000);
    expect(asked).toHaveLength(count);
    expect(controller.getState()).toEqual({
      status: "refused",
      channelId: "ch-b",
      refusal: { kind: "unreachable" },
    });
    // The page has given up, so nothing is kept alive behind it.
    expect(deps.stop).toHaveBeenCalledWith("ok-ch-a", { keepalive: false });
    net.up = true;
    controller.retry();
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
  });

  it("goes out at once when the network is back, and plays", async () => {
    const { controller, net, asked } = silent("drops");
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(16_000);
    const count = asked.length;
    net.up = true;
    controller.networkBack();
    await flush();
    expect(asked).toHaveLength(count + 1);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
  });

  it("brings the channel back by itself after the server has been away", async () => {
    const { controller, net } = silent("drops");
    net.up = true;
    controller.watch("ch-a");
    await flush();
    net.up = false;
    controller.sessionEnded("ok-ch-a", "server_stopping");
    await vi.advanceTimersByTimeAsync(20_000);
    expect(controller.getState()).toEqual({ status: "recovering", channelId: "ch-a" });
    net.up = true;
    await vi.advanceTimersByTimeAsync(15_000);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
  });

  it("starts anew when the session it made ran out before its answer got through", async () => {
    const { controller, deps, net, asked, seen } = silent("drops");
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(20_000);
    net.up = true;
    vi.mocked(deps.start).mockImplementationOnce(async (channelId, body) => {
      asked.push({ atMs: Date.now() - T0, channelId, body });
      return session({ id: "ran-out", state: "ended", end_reason: "expired" } as never);
    });
    await vi.advanceTimersByTimeAsync(15_000);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
    expect(asked.at(-1)!.body.attempt_id).not.toBe(asked.at(-2)!.body.attempt_id);
    expect(seen.some((state) => state.status === "refused")).toBe(false);
  });

  it("is not made for ever when each start is lost and has run out by its repeat", async () => {
    let calls = 0;
    const { controller, deps } = setup({
      start: vi.fn(async () => {
        if (++calls % 2) throw new TypeError("Failed to fetch");
        return session({ id: `s-${calls}`, state: "ended", end_reason: "expired" } as never);
      }),
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(60 * 60_000);
    expect(vi.mocked(deps.start).mock.calls.length).toBeLessThan(60);
    expect(controller.getState()).toMatchObject({ status: "refused" });
  });

  it.each([
    ["the account changed", new StaleApiRequestContextError()],
    ["a proxy turned it away", new V2TransportError("start", 403, "not a problem document")],
  ])("is not asked again after an answer that stays the same: %s", async (_what, error) => {
    const { controller, deps } = setup({ start: vi.fn(() => Promise.reject(error)) });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(60_000);
    expect(deps.start).toHaveBeenCalledTimes(1);
    expect(controller.getState()).toMatchObject({ status: "refused", refusal: { kind: "error" } });
  });

  it("does not hold the player up after leaving: the next watch starts at once, and what the hung start made is stopped", async () => {
    let answer: (value: TVLiveSession) => void = () => {};
    let calls = 0;
    const { controller, deps } = setup({
      start: vi.fn((channelId: string) => {
        calls += 1;
        if (calls === 1) return new Promise<TVLiveSession>((resolve) => (answer = resolve));
        return Promise.resolve(session({ id: `ok-${channelId}`, channel_id: channelId }));
      }),
    });
    controller.watch("ch-a");
    await flush();
    controller.leave();
    controller.watch("ch-b");
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });

    answer(session({ id: "made-by-the-hung-start", channel_id: "ch-a" }));
    await flush();
    expect(deps.stop).toHaveBeenCalledWith("made-by-the-hung-start", { keepalive: false });
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
  });
});

describe("heartbeats and the states of the page", () => {
  it("stops the session and its heartbeat once the page says the server cannot be reached", async () => {
    const { controller, deps } = setup({
      read: vi.fn(async () => {
        throw new TypeError("Failed to fetch");
      }),
    });
    controller.watch("ch-a");
    await flush();
    controller.playerFailed();
    await vi.advanceTimersByTimeAsync(11 * 60_000);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unreachable" },
    });
    expect(deps.stop).toHaveBeenCalledWith("session-1", { keepalive: false });
    const beats = vi.mocked(deps.heartbeat).mock.calls.length;
    await vi.advanceTimersByTimeAsync(120_000);
    expect(vi.mocked(deps.heartbeat).mock.calls.length).toBe(beats);
  });

  it("keeps the heartbeat in a hidden tab with a healthy picture, and sends none while offline", async () => {
    let hidden = true;
    let offline = false;
    const { controller, deps } = setup({ hidden: () => hidden, offline: () => offline });
    controller.watch("ch-a");
    await flush();
    await vi.advanceTimersByTimeAsync(31_000);
    expect(deps.heartbeat).toHaveBeenCalledTimes(2);
    hidden = false;
    offline = true;
    await vi.advanceTimersByTimeAsync(60_000);
    expect(deps.heartbeat).toHaveBeenCalledTimes(2);
    offline = false;
    await vi.advanceTimersByTimeAsync(16_000);
    expect(deps.heartbeat).toHaveBeenCalledTimes(3);
  });

  it("does not start a new session in a hidden tab that never had a picture: it waits until the tab is seen", async () => {
    let hidden = true;
    const { controller, starts } = setup({ hidden: () => hidden });
    controller.watch("ch-a");
    await flush();
    controller.sessionEnded("session-1", "expired");
    await vi.advanceTimersByTimeAsync(120_000);
    expect(starts).toHaveLength(1);
    hidden = false;
    await vi.advanceTimersByTimeAsync(2_500);
    expect(starts).toHaveLength(2);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
  });
});

describe("a hidden tab where nothing is running", () => {
  it.each(["the next channel's start gets no answer", "its player has failed"])(
    "gives a session up after ten minutes when %s",
    async (what) => {
      let hidden = false;
      const { controller, deps } = setup({ hidden: () => hidden });
      controller.watch("ch-a");
      await flush();
      hidden = true;
      if (what === "its player has failed") controller.playerFailed();
      else {
        vi.mocked(deps.start).mockRejectedValue(new TypeError("Failed to fetch"));
        controller.watch("ch-b");
      }
      await vi.advanceTimersByTimeAsync(9 * 60_000);
      expect(deps.stop).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(70_000);
      expect(deps.stop).toHaveBeenCalledWith("session-1", { keepalive: false });
      expect(controller.getState()).toMatchObject({ refusal: { kind: "unreachable" } });
      const beats = vi.mocked(deps.heartbeat).mock.calls.length;
      await vi.advanceTimersByTimeAsync(3 * 60 * 60_000);
      expect(deps.heartbeat).toHaveBeenCalledTimes(beats);
    },
  );
});

describe("a channel that was playing in a hidden tab, or in the small window over another", () => {
  /** Playing out of sight when the server goes away, which it does for `downMs`. */
  async function dropped(downMs: number, pausedFirst = false) {
    const kit = setup({ hidden: () => true });
    const ordinary = vi.mocked(kit.deps.start).getMockImplementation()!;
    kit.controller.watch("ch-a");
    await flush();
    kit.controller.playbackRunning();
    if (pausedFirst) kit.controller.setPaused(true);
    const backAt = Date.now() + downMs;
    vi.mocked(kit.deps.start).mockImplementation((channelId, body) =>
      Date.now() < backAt
        ? Promise.reject(new TypeError("Failed to fetch"))
        : ordinary(channelId, body),
    );
    kit.controller.sessionEnded("session-1", "server_stopping");
    return kit;
  }

  it("is brought back by itself", async () => {
    const { controller } = await dropped(5 * 60_000);
    await vi.advanceTimersByTimeAsync(5 * 60_000 + 20_000);
    expect(controller.getState()).toMatchObject({ status: "playing", loadKey: "session-2:2" });
  });

  it("is given up ten minutes after the drop, as anywhere else", async () => {
    const { controller, deps } = await dropped(60 * 60_000);
    await vi.advanceTimersByTimeAsync(10 * 60_000 + 20_000);
    expect(controller.getState()).toMatchObject({ refusal: { kind: "unreachable" } });
    const asked = vi.mocked(deps.start).mock.calls.length;
    await vi.advanceTimersByTimeAsync(60 * 60_000);
    expect(deps.start).toHaveBeenCalledTimes(asked);
  });

  it("stays quiet when the viewer had paused it", async () => {
    const { controller, deps } = await dropped(0, true);
    await vi.advanceTimersByTimeAsync(10 * 60_000);
    expect(deps.start).toHaveBeenCalledTimes(1);
    expect(controller.getState()).toMatchObject({ resting: true });
  });
});

describe("waits the server asks for", () => {
  it("honours a wait carried by an answer that is not a problem document", async () => {
    let calls = 0;
    const { controller, deps } = setup({
      read: vi.fn(async (id: string) => {
        if (++calls === 1)
          throw Object.assign(new Error("proxy said wait"), { retryAfterSeconds: 12 });
        return session({ id });
      }),
    });
    controller.watch("ch-a");
    await flush();
    controller.playerFailed();
    await vi.advanceTimersByTimeAsync(11_000);
    expect(deps.read).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(3_000);
    expect(controller.getState().status).toBe("playing");
  });

  it("does not cut them short when the network comes back", async () => {
    const refused = setup({
      start: vi.fn(() =>
        Promise.reject(
          v2Problem(503, "dependency_unavailable", "Resting.", { retryAfterSeconds: 300 }),
        ),
      ),
    });
    refused.controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(60_000);
    refused.controller.networkBack();
    await vi.advanceTimersByTimeAsync(230_000);
    expect(refused.deps.start).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(11_000);
    expect(refused.deps.start).toHaveBeenCalledTimes(2);

    const busy = setup({
      read: vi.fn(() =>
        Promise.reject(
          v2Problem(503, "dependency_unavailable", "Busy.", { retryAfterSeconds: 60 }),
        ),
      ),
    });
    busy.controller.watch("ch-a");
    await flush();
    busy.controller.playerFailed();
    await vi.advanceTimersByTimeAsync(2_000);
    expect(busy.deps.read).toHaveBeenCalledTimes(1);
    busy.controller.networkBack();
    await flush();
    expect(busy.deps.read).toHaveBeenCalledTimes(1);
  });

  it("waits longer each time a channel is stopped for not becoming ready", async () => {
    const at: number[] = [];
    const { controller } = setup({
      start: vi.fn(async () => {
        at.push(Date.now());
        return session({ state: "starting" });
      }),
      read: async () => session({ state: "starting" }),
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(5 * 60_000);
    const gaps = at.slice(1).map((time, index) => time - at[index]!);
    expect(gaps.length).toBeGreaterThanOrEqual(2);
    expect(gaps[1]!).toBeGreaterThan(gaps[0]! + 5_000);
  });
});

describe("smaller rules of a start", () => {
  it("sends no start at all when the viewer left before the request went out", async () => {
    let ready: (id: string) => void = () => {};
    const { controller, deps } = setup({
      installationId: () => new Promise<string>((resolve) => (ready = resolve)),
    });
    controller.watch("ch-a");
    await flush();
    controller.leave();
    ready("install-1");
    await vi.advanceTimersByTimeAsync(15_000);
    expect(deps.start).not.toHaveBeenCalled();
  });

  it("stops what a start made after the page was hidden for good with a request that can outlive the page", async () => {
    let answer: (value: TVLiveSession) => void = () => {};
    const { controller, deps } = setup({
      // The request cannot be aborted here, as one already on the wire cannot.
      start: vi.fn(() => new Promise<TVLiveSession>((resolve) => (answer = resolve))),
    });
    controller.watch("ch-a");
    await flush();
    controller.leave({ keepalive: true });
    answer(session({ id: "late" }));
    await flush();
    expect(deps.stop).toHaveBeenCalledWith("late", { keepalive: true });
  });

  it("counts a channel's time to become ready from its own start, not from when it was picked", async () => {
    let release: (value: TVLiveSession) => void = () => {};
    let calls = 0;
    const { controller } = setup({
      start: vi.fn((channelId: string) => {
        calls += 1;
        if (calls === 1) return new Promise<TVLiveSession>((resolve) => (release = resolve));
        return Promise.resolve(session({ id: "b", channel_id: channelId, state: "starting" }));
      }),
      read: async (id) => session({ id, state: "ready" }),
    });
    controller.watch("ch-a");
    await flush();
    controller.watch("ch-b");
    // The first start takes most of a minute to answer.
    await vi.advanceTimersByTimeAsync(34_000);
    release(session({ id: "a", channel_id: "ch-a" }));
    await vi.advanceTimersByTimeAsync(1_500);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
  });

  it("reads a session whose player failed before loading it again on the way back to it", async () => {
    let calls = 0;
    const { controller, deps } = setup({
      start: vi.fn(async (channelId: string) => {
        if (++calls === 2) throw v2Problem(409, "tv_stream_limit_reached", "Full.");
        return session({ id: `session-${calls}`, channel_id: channelId });
      }),
      read: vi.fn(async (id: string) =>
        session({ id, state: "ended", end_reason: "ingest_ended" }),
      ),
    });
    controller.watch("ch-a");
    await flush();
    controller.playerFailed();
    controller.watch("ch-b");
    await flush();
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(50);
    // Not the stale "ready" it held: the read says the session is over, and a new one starts.
    expect(deps.read).toHaveBeenCalledWith("session-1");
    expect(vi.mocked(deps.start).mock.calls.length).toBe(3);
  });
});

describe("a channel whose source the server may not connect to", () => {
  it("is final: no retry by itself, however long the page stays", async () => {
    const { controller, deps } = setup({
      start: vi.fn(async () => {
        throw v2Problem(
          422,
          "tv_source_refused",
          "The server may not connect to this channel's source.",
        );
      }),
    });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "source_refused" },
    });
    await vi.advanceTimersByTimeAsync(30 * 60_000);
    expect(deps.start).toHaveBeenCalledTimes(1);
  });
});

describe("follow-ups of the review", () => {
  it("keeps the stop that can outlive the page for a late start, also after a second leave", async () => {
    let answer: (value: TVLiveSession) => void = () => {};
    const { controller, deps } = setup({
      start: vi.fn(() => new Promise<TVLiveSession>((resolve) => (answer = resolve))),
    });
    controller.watch("ch-a");
    await flush();
    controller.leave({ keepalive: true });
    // The page's own cleanup leaves once more, without the option.
    controller.leave();
    answer(session({ id: "late" }));
    await flush();
    expect(deps.stop).toHaveBeenCalledWith("late", { keepalive: true });
  });
});
