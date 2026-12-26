import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import type { TVLiveSession } from "@/api/v2/tvLive";

import { flush, session, setup } from "./liveSession.test-support";

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
});
afterEach(() => vi.useRealTimers());

/** The first start succeeds; every later one is refused with a wait. */
function refusingAfterFirst(retryAfterSeconds: number) {
  const base = setup();
  const first = vi.mocked(base.deps.start).getMockImplementation()!;
  vi.mocked(base.deps.start).mockImplementation(async (channelId, body) => {
    if (base.starts.length === 0) return first(channelId, body);
    base.starts.push({ channelId, body });
    throw v2Problem(503, "dependency_unavailable", "Paused.", { retryAfterSeconds });
  });
  return base;
}
const ended = (id: string): TVLiveSession =>
  session({ id, state: "ended", end_reason: "replaced" } as Partial<TVLiveSession>);

describe("a refused change of channel", () => {
  it("names the channel to go back to, and goes on with its session when that still runs", async () => {
    const { controller, deps, starts } = refusingAfterFirst(5);
    controller.watch("ch-a");
    await flush();
    controller.watch("ch-b");
    await flush();
    expect(starts[1]!.body.replace_session_id).toBe("session-1");
    expect(controller.getState()).toMatchObject({
      status: "refused",
      channelId: "ch-b",
      backTo: "ch-a",
    });
    controller.watch("ch-a");
    await flush();
    expect(deps.read).toHaveBeenCalledWith("session-1");
    expect(controller.getState()).toMatchObject({
      status: "playing",
      channelId: "ch-a",
      session: { id: "session-1" },
    });
    expect(starts).toHaveLength(2);
    expect(deps.stop).not.toHaveBeenCalled();
  });

  it("starts that channel again when the server had to end its session for the change", async () => {
    const { controller, deps, starts, seen } = refusingAfterFirst(5);
    vi.mocked(deps.read).mockImplementation(async (id) => ended(id));
    controller.watch("ch-a");
    await flush();
    controller.watch("ch-b");
    await flush();
    vi.mocked(deps.start).mockImplementation(async (channelId, body) => {
      starts.push({ channelId, body });
      return session({ id: "session-new", channel_id: channelId });
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(10);
    expect(starts.map((start) => start.channelId)).toEqual(["ch-a", "ch-b", "ch-a"]);
    expect(controller.getState()).toMatchObject({
      status: "playing",
      channelId: "ch-a",
      session: { id: "session-new" },
    });
    expect(seen.some((state) => state.status === "ended")).toBe(false);
  });

  it("still goes back when the end of that session is heard of before the refusal", async () => {
    const { controller, deps, starts } = setup();
    let refuse: (error: unknown) => void = () => {};
    controller.watch("ch-a");
    await flush();
    vi.mocked(deps.start).mockImplementation(
      (channelId, body) =>
        new Promise((_resolve, reject) => {
          starts.push({ channelId, body });
          refuse = reject;
        }),
    );
    controller.watch("ch-b");
    await flush();
    controller.sessionEnded("session-1", "replaced");
    refuse(v2Problem(422, "tv_unsupported_source", "Cannot be played."));
    await flush();
    expect(controller.getState()).toMatchObject({ status: "refused", backTo: "ch-a" });
    vi.mocked(deps.start).mockImplementation(async (channelId, body) => {
      starts.push({ channelId, body });
      return session({ id: "session-new", channel_id: channelId });
    });
    controller.watch("ch-a");
    await flush();
    expect(starts.at(-1)!.body.replace_session_id).toBeUndefined();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
  });

  it("does not keep that session for good when nobody goes back", async () => {
    const { controller, deps } = refusingAfterFirst(5);
    controller.watch("ch-a");
    await flush();
    controller.watch("ch-b");
    await vi.advanceTimersByTimeAsync(3 * 60_000 + 1_000);
    expect(deps.stop).toHaveBeenCalledWith("session-1", { keepalive: false });
  });
});

describe("a change that was answered before the channel is ready", () => {
  /** On channel A with a picture; the change to B is answered `starting`, and `next` is what its reads say. */
  async function opening() {
    const next = { current: { state: "starting" } as Partial<TVLiveSession> };
    const kit = setup({
      read: vi.fn(async (id: string) =>
        id === "session-1" ? session({ id }) : { ...session({ id }), ...next.current },
      ),
    });
    kit.controller.watch("ch-a");
    await flush();
    vi.mocked(kit.deps.start).mockImplementation(async (channelId, body) => {
      kit.starts.push({ channelId, body });
      return session({
        id: `session-${kit.starts.length}`,
        channel_id: channelId,
        state: "starting",
      });
    });
    kit.controller.watch("ch-b");
    await flush();
    return { ...kit, next };
  }
  const beats = (deps: { heartbeat: unknown }, id: string) =>
    vi.mocked(deps.heartbeat as (id: string) => unknown).mock.calls.filter(([of]) => of === id)
      .length;

  it("keeps the channel that was playing alive until the new one is ready, and not after", async () => {
    const { controller, deps, next } = await opening();
    await vi.advanceTimersByTimeAsync(16_000);
    expect(controller.getState()).toMatchObject({ status: "starting", channelId: "ch-b" });
    expect(beats(deps, "session-1")).toBe(1);
    next.current = { state: "ready" };
    await vi.advanceTimersByTimeAsync(1_000);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(beats(deps, "session-1")).toBe(1);
    expect(deps.stop).not.toHaveBeenCalled();
  });

  it.each([
    [
      { type: "tv_stream_limit_reached", code: "conversion_off" },
      { kind: "stream_limit", limit: "conversion_off" },
    ],
    [{ type: "tv_unsupported_source" }, { kind: "unsupported" }],
    [
      { type: "dependency_unavailable", retry_after_seconds: 90 },
      { kind: "unavailable", retryAtMs: Date.parse("2026-01-02T09:01:31.000Z") },
    ],
  ])("takes a refusal that comes later as it takes a refused start: %j", async (refusal, kind) => {
    const { controller, next } = await opening();
    next.current = {
      state: "ended",
      end_reason: "ingest_ended",
      refusal,
    } as Partial<TVLiveSession>;
    await vi.advanceTimersByTimeAsync(1_000);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      channelId: "ch-b",
      refusal: kind,
      backTo: "ch-a",
    });
  });

  it("says that the source is full when a stream that goes first took the connection meanwhile", async () => {
    const { controller, next } = await opening();
    next.current = { state: "ended", end_reason: "outranked" };
    await vi.advanceTimersByTimeAsync(1_000);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      channelId: "ch-b",
      refusal: { kind: "stream_limit", limit: "source" },
    });
  });

  it("gives the unfinished one up when the viewer turns back, and goes on with the first", async () => {
    const { controller, deps, starts } = await opening();
    controller.watch("ch-a");
    await flush();
    expect(deps.stop).toHaveBeenCalledWith("session-2", { keepalive: false });
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { id: "session-1" },
    });
    expect(starts).toHaveLength(2);
  });

  it("replaces the one that was playing after several quick picks too, and stops the unfinished one", async () => {
    const { controller, starts, deps } = await opening();
    controller.watch("ch-c");
    controller.watch("ch-d");
    // Not stopped before the server has the next start.
    expect(deps.stop).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(400);
    expect(starts.slice(2)).toMatchObject([
      { channelId: "ch-d", body: { replace_session_id: "session-1" } },
    ]);
    expect(vi.mocked(deps.stop).mock.calls).toEqual([["session-2", { keepalive: false }]]);

    const other = await opening();
    other.controller.watch("ch-c");
    other.controller.leave();
    expect(other.deps.stop).toHaveBeenCalledWith("session-2", { keepalive: false });
  });

  it("goes back to the one that was playing when the viewer went on to a third and that is refused", async () => {
    const { controller, starts, next } = await opening();
    await vi.advanceTimersByTimeAsync(2_000);
    controller.watch("ch-c");
    await flush();
    expect(starts[2]).toMatchObject({
      channelId: "ch-c",
      body: { replace_session_id: "session-1" },
    });
    next.current = { state: "ended", end_reason: "unsupported_source" };
    await vi.advanceTimersByTimeAsync(1_000);
    expect(controller.getState()).toMatchObject({ status: "refused", backTo: "ch-a" });
  });
});

describe("going back while the switch is still on its way", () => {
  it("stays on opening when the channel left is given up meanwhile, and starts it without waiting for the switch", async () => {
    const { controller, deps, starts, seen } = setup();
    controller.watch("ch-a");
    await flush();
    vi.mocked(deps.start).mockImplementation(
      (channelId, body) =>
        new Promise(() => {
          starts.push({ channelId, body });
        }),
    );
    controller.watch("ch-b");
    await flush();
    controller.watch("ch-a");
    controller.sessionEnded("session-1", "replaced");
    await flush();
    expect(controller.getState()).toMatchObject({ status: "starting", channelId: "ch-a" });
    vi.mocked(deps.start).mockImplementation(async (channelId, body) => {
      starts.push({ channelId, body });
      return session({ id: "session-new", channel_id: channelId });
    });
    await vi.advanceTimersByTimeAsync(300);
    expect(starts.map((start) => start.channelId)).toEqual(["ch-a", "ch-b", "ch-a"]);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
    expect(seen.some((state) => state.status === "ended")).toBe(false);
  });
});

describe("a source that asks for a long wait", () => {
  it("waits as long as it was told, and says until when", async () => {
    const start = vi.fn(async () => {
      throw v2Problem(503, "dependency_unavailable", "Paused.", { retryAfterSeconds: 300 });
    });
    const { controller } = setup({ start });
    controller.watch("ch-b");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unavailable", retryAtMs: Date.now() + 300_000 },
    });
    await vi.advanceTimersByTimeAsync(299_000);
    expect(start).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1_500);
    expect(start).toHaveBeenCalledTimes(2);
  });
});
