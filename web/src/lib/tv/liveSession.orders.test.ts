import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import type { TVLiveSession } from "@/api/v2/tvLive";

import { flush, session, setup } from "./liveSession.test-support";

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
});
afterEach(() => vi.useRealTimers());

const over = (id: string, end_reason = "replaced") =>
  session({ id, state: "ended", end_reason } as Partial<TVLiveSession>);
const noAnswer = () => new Promise<TVLiveSession>(() => {});

/**
 * On channel A with a picture (`session-1`). `answers` are what the next
 * starts get, in order, and `records` what a read of a session says; one not
 * named is ready.
 */
async function onChannelA() {
  const answers: (() => Promise<TVLiveSession>)[] = [];
  const records = new Map<string, TVLiveSession>();
  const kit = setup({
    read: vi.fn(async (id: string) => records.get(id) ?? session({ id })),
  });
  const ordinary = vi.mocked(kit.deps.start).getMockImplementation()!;
  vi.mocked(kit.deps.start).mockImplementation((channelId, body) => {
    const made = ordinary(channelId, body);
    return answers.shift()?.() ?? made;
  });
  kit.controller.watch("ch-a");
  await flush();
  /** The next start is answered with a session that is not ready yet. */
  const opens = (id: string) => {
    records.set(id, session({ id, state: "starting" }));
    answers.push(async () => session({ id, state: "starting" }));
  };
  const beats = (id: string) =>
    vi.mocked(kit.deps.heartbeat).mock.calls.filter(([of]) => of === id).length;
  return { ...kit, answers, records, opens, beats };
}

describe("a channel gone back to before the change away from it was answered", () => {
  /** Its new session is `a2`, not ready yet; the one it had was ended for the change. */
  async function backOnA() {
    const kit = await onChannelA();
    kit.answers.push(noAnswer);
    kit.controller.watch("ch-b");
    await vi.advanceTimersByTimeAsync(1_000);
    kit.records.set("session-1", over("session-1"));
    kit.opens("a2");
    kit.controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(500);
    expect(kit.controller.getState()).toMatchObject({ status: "starting", channelId: "ch-a" });
    return kit;
  }

  it.each(["the events socket", "its own heartbeat"])(
    "goes on opening when the end of its old session is heard of late, from %s",
    async (from) => {
      const { controller, deps, records, seen } = await backOnA();
      if (from === "the events socket") controller.sessionEnded("session-1", "replaced");
      else
        vi.mocked(deps.heartbeat).mockImplementation(async (id) => {
          if (id === "session-1") throw v2Problem(410, "tv_session_ended", "Over.");
          return session({ id, state: "starting" });
        });
      await vi.advanceTimersByTimeAsync(16_000);
      records.set("a2", session({ id: "a2" }));
      await vi.advanceTimersByTimeAsync(1_000);
      expect(controller.getState()).toMatchObject({ status: "playing", session: { id: "a2" } });
      expect(seen.some((state) => state.status === "ended")).toBe(false);
    },
  );

  it("goes on with the session it had when its new start is refused and that one still runs", async () => {
    const { controller, records, starts } = await backOnA();
    records.set("session-1", session({ id: "session-1" }));
    records.set("a2", {
      ...over("a2", "ingest_ended"),
      refusal: { type: "tv_stream_limit_reached", code: "server" },
    } as TVLiveSession);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { id: "session-1" },
    });
    expect(starts).toHaveLength(3);
  });
});

describe("a start the viewer moved on from", () => {
  /** A plays, B is not ready yet, and C is refused before the server has looked at B. */
  async function refusedPastB() {
    const kit = await onChannelA();
    kit.opens("b1");
    kit.controller.watch("ch-b");
    await vi.advanceTimersByTimeAsync(2_000);
    kit.answers.push(async () => {
      throw v2Problem(503, "dependency_unavailable", "Busy.");
    });
    kit.controller.watch("ch-c");
    await flush();
    expect(kit.controller.getState()).toMatchObject({ status: "refused", backTo: "ch-a" });
    return kit;
  }

  it("is stopped once the next one is refused, or it would end the channel gone back to", async () => {
    const { controller, deps } = await refusedPastB();
    expect(deps.stop).toHaveBeenCalledWith("b1", { keepalive: false });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { id: "session-1" },
    });
  });

  it("does not stop the channel gone back to when it became ready first: that one is started again", async () => {
    const { controller, records, seen } = await refusedPastB();
    controller.watch("ch-a");
    await flush();
    records.set("session-1", over("session-1"));
    controller.sessionEnded("session-1", "replaced");
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
    expect(seen.some((state) => state.status === "ended")).toBe(false);
  });

  it("has no say any more ten seconds after the viewer's last change: that channel is shown as over", async () => {
    const { controller, starts } = await refusedPastB();
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(10_001);
    controller.sessionEnded("session-1", "replaced");
    await flush();
    expect(controller.getState()).toMatchObject({ status: "ended", reason: "replaced" });
    expect(starts).toHaveLength(3);
  });

  it("may be one of several: the channel picked last is started again three times, and no more", async () => {
    const { controller, starts } = await onChannelA();
    controller.watch("ch-b");
    await flush();
    for (const id of [2, 3, 4, 5]) {
      expect(controller.getState()).toMatchObject({ session: { id: `session-${id}` } });
      controller.sessionEnded(`session-${id}`, "replaced");
      await flush();
    }
    expect(controller.getState()).toMatchObject({ status: "ended", reason: "replaced" });
    expect(starts).toHaveLength(5);
  });

  // The server ends a player's unfinished start when the next one arrives, and
  // cannot know which of two that arrive together was picked last.
  it.each(["at once", "after it was answered"])(
    "does not stop the channel picked after it when it reaches the server later: that is ended %s, and started again",
    async (when) => {
      const { controller, answers, records, starts, opens, seen } = await onChannelA();
      answers.push(noAnswer);
      controller.watch("ch-b");
      await vi.advanceTimersByTimeAsync(1_000);
      if (when === "at once") answers.push(async () => over("c1"));
      else opens("c1");
      controller.watch("ch-c");
      await flush();
      records.set("c1", over("c1"));
      await vi.advanceTimersByTimeAsync(1_000);
      expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-c" });
      expect(starts.map((start) => start.channelId)).toEqual(["ch-a", "ch-b", "ch-c", "ch-c"]);
      expect(seen.some((state) => state.status === "refused")).toBe(false);
    },
  );
});

it("starts the channel on screen again when the first pick, let go, replaces it late", async () => {
  const { controller, deps, starts } = setup();
  const ordinary = vi.mocked(deps.start).getMockImplementation()!;
  vi.mocked(deps.start).mockImplementationOnce((channelId, body) => {
    void ordinary(channelId, body);
    return noAnswer();
  });
  controller.watch("ch-b");
  await vi.advanceTimersByTimeAsync(1_000);
  controller.watch("ch-c");
  await flush();
  controller.sessionEnded("session-2", "replaced");
  await flush();
  expect(starts.map((start) => start.channelId)).toEqual(["ch-b", "ch-c", "ch-c"]);
  expect(controller.getState()).toMatchObject({ status: "playing", session: { id: "session-3" } });
});

it("loads a channel once when an event has it read again while a read is on its way", async () => {
  const { controller, deps, opens, seen } = await onChannelA();
  opens("b1");
  controller.watch("ch-b");
  await flush();
  const reads: ((value: TVLiveSession) => void)[] = [];
  vi.mocked(deps.read).mockImplementation(() => new Promise((resolve) => reads.push(resolve)));
  await vi.advanceTimersByTimeAsync(1_000);
  controller.sessionEnded("b1", "expired");
  for (const answer of reads) answer(session({ id: "b1" }));
  await vi.advanceTimersByTimeAsync(5_000);
  const loaded = seen.filter((state) => state.status === "playing" && state.channelId === "ch-b");
  expect(reads).toHaveLength(2);
  expect(new Set(loaded.map((state) => state.status === "playing" && state.loadKey)).size).toBe(1);
});

it("does not start a refused channel again once the viewer is on another that has not said what it is", async () => {
  const { controller, deps } = setup({
    start: vi.fn(() => Promise.reject(v2Problem(503, "dependency_unavailable", "Away."))),
  });
  controller.watch("ch-a");
  await flush();
  controller.unsettled("ch-b");
  await vi.advanceTimersByTimeAsync(2 * 60_000);
  expect(deps.start).toHaveBeenCalledTimes(1);
  // Back on it, it is a new watch.
  controller.watch("ch-a");
  await flush();
  expect(deps.start).toHaveBeenCalledTimes(2);
});

it("does not start it again either while the ended session of the channel gone back to is remembered", async () => {
  const { controller, deps, answers, opens, records } = await onChannelA();
  opens("b1");
  controller.watch("ch-b");
  await flush();
  controller.sessionEnded("session-1", "replaced");
  records.set("b1", over("b1", "unsupported_source"));
  await vi.advanceTimersByTimeAsync(1_000);
  expect(controller.getState()).toMatchObject({ status: "refused", backTo: "ch-a" });
  answers.push(async () => {
    throw v2Problem(503, "dependency_unavailable", "Away.");
  });
  controller.watch("ch-a");
  await flush();
  controller.unsettled("ch-c");
  await vi.advanceTimersByTimeAsync(2 * 60_000);
  expect(deps.start).toHaveBeenCalledTimes(3);
});
