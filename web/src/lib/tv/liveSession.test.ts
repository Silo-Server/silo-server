import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import type { TVLiveSession, TVLiveSessionStart } from "@/api/v2/tvLive";

import { START_GIVE_UP_MS, START_WAIT_SECONDS } from "./liveSessionRules";
import { flush, limitProblem, session, setup } from "./liveSession.test-support";

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
});
afterEach(() => vi.useRealTimers());

describe("starting a live channel", () => {
  it("starts a session and hands out its address once it is ready", async () => {
    const { controller, starts } = setup();
    controller.watch("ch-a");
    expect(controller.getState()).toMatchObject({ status: "starting", channelId: "ch-a" });
    await flush();

    const state = controller.getState();
    expect(state).toMatchObject({ status: "playing", channelId: "ch-a" });
    expect(state.status === "playing" && state.session.master_url).toBe(
      "/api/v2/tv/live/s/grant-session-1/master.m3u8",
    );
    expect(starts[0]!.body).toMatchObject({
      installation_id: "install-1",
      player_instance_id: "id-1",
      attempt_id: "id-2",
    });
    expect(starts[0]!.body).not.toHaveProperty("replace_session_id");
  });

  it("reads a starting session until it is ready, and gives no address before", async () => {
    let reads = 0;
    const { controller, seen } = setup({
      start: async () => session({ state: "starting" }),
      read: async () => session({ state: ++reads < 3 ? "starting" : "ready" }),
    });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState().status).toBe("starting");
    await vi.advanceTimersByTimeAsync(2_000);
    expect(controller.getState().status).toBe("starting");
    await vi.advanceTimersByTimeAsync(1_000);
    expect(controller.getState().status).toBe("playing");
    expect(seen.filter((state) => state.status === "playing")).toHaveLength(1);
  });

  it("asks a server that holds its answer once, and plays as soon as it comes", async () => {
    let answer = (_: TVLiveSession) => {};
    const { controller, deps } = setup({
      start: async () => session({ state: "starting" }),
      holdsReads: () => true,
      read: vi.fn(() => new Promise<TVLiveSession>((resolve) => (answer = resolve))),
    });
    controller.watch("ch-a");
    await flush();
    await vi.advanceTimersByTimeAsync(4_300);
    expect(deps.read).toHaveBeenCalledExactlyOnceWith(
      "session-1",
      START_WAIT_SECONDS,
      expect.any(AbortSignal),
    );
    answer(session({ state: "ready" }));
    await flush();
    expect(controller.getState().status).toBe("playing");
  });

  it("ends a held read when the viewer goes on to another channel, or leaves", async () => {
    const signals: AbortSignal[] = [];
    const { controller } = setup({
      start: async () => session({ state: "starting" }),
      holdsReads: () => true,
      read: (_id, _wait, signal) => {
        signals.push(signal!);
        return new Promise(() => {});
      },
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(100);
    controller.watch("ch-b");
    await vi.advanceTimersByTimeAsync(1_000);
    expect(signals.map((signal) => signal.aborted)).toEqual([true, false]);
    controller.leave();
    expect(signals.map((signal) => signal.aborted)).toEqual([true, true]);
  });

  it("does not ask in a loop when the answer is not held after all", async () => {
    const read = vi.fn(async () => session({ state: "starting" }));
    const { controller } = setup({
      start: async () => session({ state: "starting" }),
      holdsReads: () => true,
      read,
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(5_000);
    expect(read.mock.calls.length).toBeLessThanOrEqual(6);
  });

  it("reads as before once a server has refused a read that is to be held", async () => {
    const read = vi.fn(async (_id: string, waitSeconds?: number) => {
      if (waitSeconds) throw v2Problem(422, "validation_failed", "Unknown query parameter.");
      return session({ state: "ready" });
    });
    const { controller } = setup({
      start: async () => session({ state: "starting" }),
      holdsReads: () => true,
      read,
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(2_000);
    expect(controller.getState().status).toBe("playing");
    expect(read.mock.calls.map(([, wait]) => wait)).toEqual([START_WAIT_SECONDS, undefined]);
  });

  it("gives up a channel that never becomes ready, stops it, and tries again later", async () => {
    const { controller, deps } = setup({
      start: vi.fn(async () => session({ state: "starting" })),
      read: async () => session({ state: "starting" }),
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(START_GIVE_UP_MS + 2_000);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unavailable" },
    });
    expect(deps.stop).toHaveBeenCalledWith("session-1", { keepalive: false });
    await vi.advanceTimersByTimeAsync(6_000);
    expect(deps.start).toHaveBeenCalledTimes(2);
  });

  it("repeats a start whose answer was lost with the same attempt id", async () => {
    let calls = 0;
    const attempts: string[] = [];
    const { controller } = setup({
      start: async (_channel, body) => {
        attempts.push(body.attempt_id);
        if (++calls === 1) throw new TypeError("Failed to fetch");
        return session();
      },
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(1_500);
    expect(controller.getState().status).toBe("playing");
    expect(attempts).toEqual(["id-2", "id-2"]);
  });

  it("makes a new attempt id after a refusal", async () => {
    let calls = 0;
    const attempts: string[] = [];
    const { controller } = setup({
      start: async (_channel, body) => {
        attempts.push(body.attempt_id);
        if (++calls === 1) throw limitProblem("source");
        return session();
      },
    });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "stream_limit", limit: "source" },
    });
    // A full limit is not tried again by itself: only the viewer's press does.
    await vi.advanceTimersByTimeAsync(120_000);
    expect(calls).toBe(1);
    controller.retry();
    await flush();
    expect(controller.getState().status).toBe("playing");
    expect(attempts[1]).not.toBe(attempts[0]);
  });

  it("says a channel cannot be played and never asks again by itself", async () => {
    const { controller, deps } = setup({
      start: vi.fn(async () => {
        throw v2Problem(422, "tv_unsupported_source", "Cannot be played.");
      }),
    });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unsupported" },
    });
    expect(deps.onUnsupported).toHaveBeenCalledWith("ch-a");
    await vi.advanceTimersByTimeAsync(300_000);
    expect(deps.start).toHaveBeenCalledTimes(1);
  });

  it("waits as long as the server asks when the source cannot be reached, then starts anew", async () => {
    let calls = 0;
    const attempts: string[] = [];
    const { controller } = setup({
      start: async (_channel, body) => {
        attempts.push(body.attempt_id);
        if (++calls === 1)
          throw v2Problem(503, "dependency_unavailable", "Not reachable.", {
            retryAfterSeconds: 20,
          });
        return session();
      },
    });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unavailable" },
    });
    await vi.advanceTimersByTimeAsync(19_000);
    expect(calls).toBe(1);
    await vi.advanceTimersByTimeAsync(1_500);
    expect(controller.getState().status).toBe("playing");
    expect(attempts[1]).not.toBe(attempts[0]);
  });

  it.each([
    ["not_found", 404, "not_found"],
    ["capability_disabled", 409, "disabled"],
    ["capability_unsupported", 501, "disabled"],
  ])("reads %s as %s", async (type, status, kind) => {
    const { controller } = setup({
      start: async () => {
        throw v2Problem(status, type, "No.");
      },
    });
    controller.watch("ch-a");
    await flush();
    expect(controller.getState()).toMatchObject({ status: "refused", refusal: { kind } });
  });
});

describe("switching channels", () => {
  it("names the session it replaces, and keeps one player id for the player's life", async () => {
    const { controller, starts, deps } = setup();
    controller.watch("ch-a");
    await flush();
    controller.watch("ch-b");
    await flush();

    expect(starts[1]).toMatchObject({
      channelId: "ch-b",
      body: { replace_session_id: "session-1", player_instance_id: "id-1" },
    });
    expect(starts[1]!.body.attempt_id).not.toBe(starts[0]!.body.attempt_id);
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
    // The server ended the old session itself: no stop is sent for it.
    expect(deps.stop).not.toHaveBeenCalled();
  });

  it("drops the answer of a start the viewer has already left, and stops what it made", async () => {
    let release: (value: TVLiveSession) => void = () => {};
    const { controller, deps } = setup({
      start: vi.fn(() => new Promise<TVLiveSession>((resolve) => (release = resolve))),
    });
    controller.watch("ch-a");
    await flush();
    controller.leave();
    release(session({ id: "late" }));
    await flush();
    expect(controller.getState()).toEqual({ status: "idle" });
    expect(deps.stop).toHaveBeenCalledWith("late", { keepalive: false });
  });
});

describe("a running session", () => {
  it("heartbeats at the interval the session gives, saying whether it is paused", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    await vi.advanceTimersByTimeAsync(15_000);
    expect(deps.heartbeat).toHaveBeenLastCalledWith(
      "session-1",
      false,
      expect.anything(),
      expect.any(AbortSignal),
    );
    controller.setPaused(true);
    await vi.advanceTimersByTimeAsync(15_000);
    expect(deps.heartbeat).toHaveBeenLastCalledWith(
      "session-1",
      true,
      expect.anything(),
      expect.any(AbortSignal),
    );
    expect(deps.heartbeat).toHaveBeenCalledTimes(2);
  });

  it("stops the session when the viewer leaves, and can outlive the page for a closing tab", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    controller.leave({ keepalive: true });
    expect(deps.stop).toHaveBeenCalledWith("session-1", { keepalive: true });
    expect(controller.getState()).toEqual({ status: "idle" });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(deps.heartbeat).not.toHaveBeenCalled();
  });

  it.each(["its heartbeat", "the events socket", "the player"])(
    "keeps a paused picture when its session ran out, heard of from %s, until the viewer plays it",
    async (from) => {
      const over = async (id: string) =>
        session({ id, state: "ended", end_reason: "expired" } as Partial<TVLiveSession>);
      const { controller, deps, starts, seen } = setup({ read: vi.fn(over) });
      controller.watch("ch-a");
      await flush();
      const before = controller.getState();
      controller.setPaused(true);
      if (from === "its heartbeat") vi.mocked(deps.heartbeat).mockImplementation(over);
      else if (from === "the events socket") controller.sessionEnded("session-1", "expired");
      else controller.playerFailed();
      await vi.advanceTimersByTimeAsync(30 * 60_000);
      // The same load: the player on screen is the one the viewer paused.
      expect(controller.getState()).toEqual({ ...before, resting: true });
      expect(starts).toHaveLength(1);

      controller.retry();
      await vi.advanceTimersByTimeAsync(10);
      expect(controller.getState()).toMatchObject({
        status: "playing",
        session: { id: "session-2" },
      });
      expect(controller.getState()).not.toHaveProperty("resting");
      expect(seen.some((state) => state.status === "ended")).toBe(false);
    },
  );

  it("starts a new session in place of a paused one that lives when its player had failed meanwhile", async () => {
    const { controller, deps, starts } = setup();
    controller.watch("ch-a");
    await flush();
    controller.setPaused(true);
    controller.playerFailed();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(controller.getState()).toMatchObject({ status: "playing", resting: true });
    // It is still this player's, and still paused.
    expect(deps.heartbeat).toHaveBeenLastCalledWith(
      "session-1",
      true,
      expect.anything(),
      expect.anything(),
    );
    controller.retry();
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", loadKey: "session-2:2" });
    expect(starts[1]!.body.replace_session_id).toBe("session-1");
  });

  it("starts again on Play when only the player has noticed that the session is over, whatever ended it", async () => {
    const { controller, starts } = setup({
      read: vi.fn(async (id: string) =>
        session({ id, state: "ended", end_reason: "stopped_by_admin" } as Partial<TVLiveSession>),
      ),
    });
    controller.watch("ch-a");
    await flush();
    controller.setPaused(true);
    controller.playerFailed();
    controller.retry();
    await vi.advanceTimersByTimeAsync(10);
    expect(controller.getState()).toMatchObject({ status: "playing", loadKey: "session-2:2" });
    expect(starts).toHaveLength(2);
  });

  it("leaves a picture at rest there when the server says why only later", async () => {
    const { controller, starts } = setup();
    controller.watch("ch-a");
    await flush();
    controller.setPaused(true);
    controller.playerFailed();
    controller.sessionEnded("session-1", "server_stopping");
    await vi.advanceTimersByTimeAsync(60_000);
    expect(controller.getState()).toMatchObject({ status: "playing", resting: true });
    expect(starts).toHaveLength(1);
  });

  it("does not start again by itself when another stream took its connection", async () => {
    const { controller, starts } = setup();
    controller.watch("ch-a");
    await flush();
    controller.sessionEnded("session-1", "outranked");
    await vi.advanceTimersByTimeAsync(60_000);
    expect(controller.getState()).toMatchObject({ status: "ended", reason: "outranked" });
    expect(starts).toHaveLength(1);
  });

  it.each([
    "ingest_ended",
    "upstream_lost",
    "server_stopping",
    "source_changed",
    "stopped_by_admin",
    "access_changed",
    "repeating_clip",
    "outranked",
    "unsupported_source",
    "replaced",
  ] as const)("keeps a paused picture when its session ended as %s too", async (reason) => {
    const { controller, starts } = setup();
    controller.watch("ch-a");
    await flush();
    controller.setPaused(true);
    controller.sessionEnded("session-1", reason);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(controller.getState()).toMatchObject({ status: "playing", resting: true });
    expect(starts).toHaveLength(1);
    controller.retry();
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", loadKey: "session-2:2" });
  });

  it("reads why a session ended when a heartbeat says it is over", async () => {
    const { controller } = setup({
      heartbeat: async () => {
        throw v2Problem(410, "tv_session_ended", "Ended.");
      },
      read: async () => session({ state: "ended", end_reason: "access_changed" }),
    });
    controller.watch("ch-a");
    await flush();
    await vi.advanceTimersByTimeAsync(15_000);
    expect(controller.getState()).toEqual({
      status: "ended",
      channelId: "ch-a",
      reason: "access_changed",
    });
  });

  it.each(["expired", "ingest_ended", "upstream_lost", "server_stopping"] as const)(
    "starts again by itself after %s, with a new attempt",
    async (reason) => {
      const { controller, starts } = setup();
      controller.watch("ch-a");
      await flush();
      controller.sessionEnded("session-1", reason);
      await flush();
      expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
      expect(starts).toHaveLength(2);
      expect(starts[1]!.body.attempt_id).not.toBe(starts[0]!.body.attempt_id);
      expect(starts[1]!.body).not.toHaveProperty("replace_session_id");
    },
  );

  it.each(["access_changed", "profile_changed", "signed_out", "replaced", "stopped"] as const)(
    "does not start again after %s",
    async (reason) => {
      const { controller, starts } = setup();
      controller.watch("ch-a");
      await flush();
      // Not in the first seconds, when it could be this viewer's own change (liveSession.orders.test.ts).
      await vi.advanceTimersByTimeAsync(10_000);
      controller.sessionEnded("session-1", reason);
      await flush();
      expect(controller.getState()).toEqual({ status: "ended", channelId: "ch-a", reason });
      expect(starts).toHaveLength(1);
    },
  );

  it("stops starting again when the channel keeps ending", async () => {
    const { controller, starts } = setup();
    controller.watch("ch-a");
    await flush();
    for (let round = 1; round <= 4; round++) {
      controller.sessionEnded(`session-${round}`, "ingest_ended");
      await flush();
    }
    expect(controller.getState()).toEqual({
      status: "ended",
      channelId: "ch-a",
      reason: "ingest_ended",
    });
    expect(starts).toHaveLength(4);
  });

  it("tells the lineup to reload when the channel's source was changed", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    controller.sessionEnded("session-1", "source_changed");
    expect(deps.onLineupChanged).toHaveBeenCalled();
    expect(controller.getState()).toMatchObject({ status: "ended", reason: "source_changed" });
  });

  it("ignores an end of a session that is not this player's", async () => {
    const { controller } = setup();
    controller.watch("ch-a");
    await flush();
    controller.sessionEnded("someone-else", "signed_out");
    expect(controller.getState().status).toBe("playing");
  });
});

describe("quick channel changes", () => {
  /** A server that answers each start only when the test lets it. */
  function gated() {
    const pending: {
      channelId: string;
      body: TVLiveSessionStart;
      answer: (value?: unknown) => void;
    }[] = [];
    const live = new Set<string>();
    let made = 0;
    const kit = setup({
      start: vi.fn(
        (channelId: string, body: TVLiveSessionStart) =>
          new Promise<TVLiveSession>((resolve, reject) => {
            pending.push({
              channelId,
              body,
              answer: (error) => {
                if (error) return reject(error);
                // The server ends the session a start replaces.
                if (body.replace_session_id) live.delete(body.replace_session_id);
                const id = `s-${++made}-${channelId}`;
                live.add(id);
                resolve(session({ id, channel_id: channelId }));
              },
            });
          }),
      ),
      stop: vi.fn(async (id: string) => {
        live.delete(id);
      }),
    });
    return { ...kit, pending, live };
  }

  it("starts the channel picked last at once while an earlier start is unanswered, and stops what that one makes", async () => {
    const { controller, pending, live } = gated();
    controller.watch("ch-x");
    await flush();
    pending[0]!.answer();
    await flush();

    controller.watch("ch-dead");
    await vi.advanceTimersByTimeAsync(5_000);
    controller.watch("ch-b");
    await flush();
    expect(pending[2]).toMatchObject({
      channelId: "ch-b",
      body: { replace_session_id: "s-1-ch-x", player_instance_id: "id-1" },
    });
    pending[2]!.answer();
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });

    pending[1]!.answer();
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-b" });
    // Every session the page started is the one playing, replaced, or stopped.
    expect([...live]).toEqual(["s-2-ch-b"]);
  });

  it("settles on the last of several quick picks, without starting the ones between", async () => {
    const { controller, pending } = gated();
    for (const channelId of ["ch-a", "ch-b", "ch-c", "ch-d"]) {
      controller.watch(channelId);
      await vi.advanceTimersByTimeAsync(100);
    }
    expect(controller.getState()).toMatchObject({ status: "starting", channelId: "ch-d" });
    await vi.advanceTimersByTimeAsync(300);
    expect(pending.map((start) => start.channelId)).toEqual(["ch-a", "ch-d"]);
  });

  it("stops what a start made when the viewer left before it answered, whatever else is held", async () => {
    const { controller, pending, live, deps } = gated();
    controller.watch("ch-x");
    await flush();
    pending[0]!.answer();
    await flush();
    controller.watch("ch-a");
    await flush();
    controller.leave();
    pending[1]!.answer();
    await flush();
    expect([...live]).toEqual([]);
    expect(deps.stop).toHaveBeenCalledWith("s-2-ch-a", { keepalive: false });
    expect(controller.getState()).toEqual({ status: "idle" });
  });

  it("starts the channel watched before anew when the viewer turns back while a start may still replace its session", async () => {
    const { controller, pending, live } = gated();
    controller.watch("ch-x");
    await flush();
    pending[0]!.answer();
    await flush();
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(1_000);
    controller.watch("ch-x");
    await flush();
    pending[1]!.answer();
    pending[2]!.answer();
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-x" });
    expect([...live]).toEqual(["s-3-ch-x"]);
  });
});

describe("a player that cannot go on", () => {
  it("waits before it reads the session, then loads again when the session lives", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    const before = controller.getState();
    void controller.playerFailed();
    expect(controller.getState()).toMatchObject({ status: "recovering", channelId: "ch-a" });
    expect(deps.read).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1_100);
    const after = controller.getState();
    expect(deps.read).toHaveBeenCalledTimes(1);
    expect(after.status).toBe("playing");
    expect(before.status === "playing" && after.status === "playing" && after.loadKey).not.toBe(
      before.status === "playing" && before.loadKey,
    );
  });

  it("shows why the session ended when the read says it is over", async () => {
    const { controller } = setup({
      read: async (id) => session({ id, state: "ended", end_reason: "source_changed" }),
    });
    controller.watch("ch-a");
    await flush();
    void controller.playerFailed();
    await vi.advanceTimersByTimeAsync(1_100);
    expect(controller.getState()).toMatchObject({ status: "ended", reason: "source_changed" });
  });

  it("does not hammer a server it cannot reach: reads further apart, and after ten minutes it says so", async () => {
    const { controller, deps } = setup({
      read: vi.fn(async () => {
        throw new TypeError("Failed to fetch");
      }),
    });
    controller.watch("ch-a");
    await flush();
    void controller.playerFailed();
    await vi.advanceTimersByTimeAsync(20_000);
    // 1 s, 2 s, 4 s, 8 s: four reads in the first 20 seconds, and no reload.
    expect(vi.mocked(deps.read).mock.calls.length).toBeLessThanOrEqual(4);
    expect(controller.getState().status).toBe("recovering");
    await vi.advanceTimersByTimeAsync(9 * 60_000);
    expect(controller.getState().status).toBe("recovering");
    await vi.advanceTimersByTimeAsync(2 * 60_000);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unreachable" },
    });
    // Every 15 seconds at the most.
    const reads = vi.mocked(deps.read).mock.calls.length;
    expect(reads).toBeLessThanOrEqual(45);
    await vi.advanceTimersByTimeAsync(300_000);
    expect(vi.mocked(deps.read).mock.calls.length).toBe(reads);
  });

  it("backs off the same way when the session lives and the player keeps failing", async () => {
    const { controller, seen } = setup();
    controller.watch("ch-a");
    await flush();
    const loads = () =>
      new Set(seen.flatMap((state) => (state.status === "playing" ? [state.loadKey] : []))).size;
    const start = loads();
    for (let second = 0; second < 20; second++) {
      void controller.playerFailed();
      await vi.advanceTimersByTimeAsync(1_000);
    }
    expect(loads() - start).toBeLessThanOrEqual(4);
  });

  it("stops a channel that never plays despite successful heartbeats between failures", async () => {
    const { controller, deps } = setup();
    controller.watch("ch-a");
    await flush();
    for (let load = 0; load < 7; load++) {
      // The session is healthy for over a minute but the player shows no frames.
      await vi.advanceTimersByTimeAsync(100_000);
      controller.playerFailed();
    }
    expect(deps.heartbeat).toHaveBeenCalled();
    expect(deps.stop).toHaveBeenCalledTimes(1);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unreachable" },
    });
  });

  it("tries again at once when the viewer asks, and plays when the server is back", async () => {
    let down = true;
    const { controller } = setup({
      read: async (id) => {
        if (down) throw new TypeError("Failed to fetch");
        return session({ id });
      },
    });
    controller.watch("ch-a");
    await flush();
    void controller.playerFailed();
    await vi.advanceTimersByTimeAsync(11 * 60_000);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unreachable" },
    });
    down = false;
    controller.retry();
    await flush();
    expect(controller.getState()).toMatchObject({ status: "playing", channelId: "ch-a" });
  });

  it("waits as long as the server asks before the next read", async () => {
    let calls = 0;
    const { controller, deps } = setup({
      read: vi.fn(async (id: string) => {
        if (++calls === 1)
          throw v2Problem(503, "dependency_unavailable", "Busy.", { retryAfterSeconds: 12 });
        return session({ id });
      }),
    });
    controller.watch("ch-a");
    await flush();
    void controller.playerFailed();
    await vi.advanceTimersByTimeAsync(11_000);
    expect(deps.read).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(3_000);
    expect(controller.getState().status).toBe("playing");
  });

  it.each(["offline", "hidden"])(
    "asks nothing while the browser is %s, and goes on when it is back",
    async (how) => {
      let away = true;
      const { controller, deps } = setup({ [how]: () => away });
      controller.watch("ch-a");
      await flush();
      void controller.playerFailed();
      await vi.advanceTimersByTimeAsync(60_000);
      expect(deps.read).not.toHaveBeenCalled();
      expect(controller.getState().status).toBe("recovering");
      away = false;
      controller.networkBack();
      await flush();
      expect(controller.getState().status).toBe("playing");
    },
  );
});

describe("a channel that stays dead", () => {
  it("stops trying by itself after ten minutes and leaves the next try to the viewer", async () => {
    const { controller, deps } = setup({
      start: vi.fn(async () => {
        throw v2Problem(503, "dependency_unavailable", "Not reachable.");
      }),
    });
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(30 * 60_000);
    const state = controller.getState();
    expect(state).toMatchObject({ status: "refused", refusal: { kind: "unavailable" } });
    expect(state.status === "refused" && state.refusal).not.toHaveProperty("retryAtMs");
    expect(vi.mocked(deps.start).mock.calls.length).toBeLessThanOrEqual(14);
    const made = vi.mocked(deps.start).mock.calls.length;
    await vi.advanceTimersByTimeAsync(30 * 60_000);
    expect(vi.mocked(deps.start).mock.calls.length).toBe(made);
  });
});
