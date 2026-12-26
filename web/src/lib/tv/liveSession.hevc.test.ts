// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
import type { TVLiveSession } from "@/api/v2/tvLive";

import { afterRefusal, liveCapabilities, markHevcFailed } from "./liveHevc";
import { browser } from "./liveHevc.test-support";
import { flush, limitProblem, session, setup } from "./liveSession.test-support";

const HEVC = {
  video_codecs: ["hevc" as const],
  dynamic_ranges: ["hdr10" as const, "hlg" as const],
  max_width: 3840,
  max_height: 2160,
};
const given = (codec: "hevc" | "h264") =>
  ({ video: { codec } }) as unknown as TVLiveSession["playback"];

/** The server lets an output rest, or can't reach the source: it answers both the same. */
const resting = (seconds: number) =>
  new V2ProblemError(
    "test",
    {
      type: "https://siloserver.org/docs/api/v2/problems/dependency_unavailable",
      title: "Not available",
      status: 503,
      detail: "Try again later.",
      instance: "urn:silo:request:test",
    } as never,
    seconds as never,
  );

const policyDenied = new V2ProblemError(
  "test",
  {
    type: "https://siloserver.org/docs/api/v2/problems/permission_denied",
    title: "Permission denied",
    status: 403,
    detail: "Playback is denied by server policy.",
    instance: "urn:silo:request:test",
  } as never,
  null,
);

type Answer = (hevc: boolean) => Error | Partial<TVLiveSession>;
const gives: Answer = (hevc) => ({ playback: given(hevc ? "hevc" : "h264") });

let channels = 0;
/**
 * A browser that takes HEVC, on a channel of its own: what is remembered of
 * a channel lasts until the page is loaded again. `answers` can be changed
 * under the running session.
 */
function hevcSetup(answers: Answer = gives, limitKbps = async (): Promise<number | null> => null) {
  const channelId = `ch-${++channels}`;
  const server = { answers };
  /** When each start was asked for in seconds, and as what. */
  const asked: string[] = [];
  const began = Date.now();
  const all = setup({
    capabilities: (id) => liveCapabilities(id, async () => true, limitKbps),
    onHevcFailed: markHevcFailed,
    afterRefusal,
  });
  const { deps, starts, controller } = all;
  vi.mocked(deps.start).mockImplementation(async (id, body) => {
    const hevc = Boolean(body.client_capabilities.video_codecs);
    asked.push(`${Math.round((Date.now() - began) / 1000)} ${hevc ? "hevc" : "h264"}`);
    const answer = server.answers(hevc);
    if (answer instanceof Error) throw answer;
    starts.push({ channelId: id, body });
    return session({ id: `session-${starts.length}`, channel_id: id, ...answer });
  });
  for (const again of [deps.read, deps.heartbeat])
    vi.mocked(again).mockImplementation(async (id: string) =>
      session({ id, playback: given("hevc") }),
    );
  controller.watch(channelId);
  return { ...all, channelId, server, asked };
}

beforeEach(() => {
  vi.useFakeTimers();
  browser();
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("a live channel in HEVC", () => {
  it("is asked for with what the player takes, and the same in a repeat of the start", async () => {
    let asked = 0;
    const { controller, deps } = setup({
      capabilities: async () => ({ ...HEVC, max_bitrate: ++asked }),
    });
    vi.mocked(deps.start).mockRejectedValueOnce(new TypeError("Failed to fetch"));
    controller.watch("ch-a");
    await vi.advanceTimersByTimeAsync(2_000);
    const bodies = vi.mocked(deps.start).mock.calls.map(([, body]) => body);
    expect(bodies).toHaveLength(2);
    expect(bodies[0]!.client_capabilities).toEqual({ ...HEVC, max_bitrate: 1 });
    expect(bodies[1]).toEqual(bodies[0]);
  });

  it("starts once more without HEVC when the browser can't show it, in place of the session that failed", async () => {
    const { controller, starts } = hevcSetup();
    await flush();
    controller.playerFailed("picture");
    expect(controller.getState().status).toBe("starting");
    await flush();
    expect(starts).toHaveLength(2);
    expect(starts[0]!.body.client_capabilities).toEqual(HEVC);
    expect(starts[1]!.body).toMatchObject({
      client_capabilities: {},
      replace_session_id: "session-1",
    });
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { id: "session-2", playback: { video: { codec: "h264" } } },
    });
    // The same failure on H.264 is the session's to look into, as before.
    controller.playerFailed("picture");
    expect(controller.getState().status).toBe("recovering");
    await vi.advanceTimersByTimeAsync(5_000);
    expect(starts).toHaveLength(2);
  });

  it("is given on the viewer's next try when it failed here and the server won't convert", async () => {
    const { controller, deps, server, asked, channelId } = hevcSetup();
    await flush();
    server.answers = (hevc) => (hevc ? gives(hevc) : limitProblem("conversion_off"));
    controller.playerFailed("picture");
    await vi.advanceTimersByTimeAsync(10 * 60_000);
    // Not by itself: it would fail again.
    expect(asked).toEqual(["0 hevc", "0 h264"]);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      channelId,
      refusal: { kind: "stream_limit", limit: "conversion_off", again: true },
    });
    expect(deps.stop).toHaveBeenCalledWith("session-1", { keepalive: false });
    controller.retry();
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { playback: { video: { codec: "hevc" } } },
    });
  });

  it("stays left out after it failed here when the server only has no place to convert free", async () => {
    const { controller, server, asked } = hevcSetup();
    await flush();
    server.answers = (hevc) => (hevc ? gives(hevc) : limitProblem("conversion_limit"));
    controller.playerFailed("picture");
    await flush();
    expect(controller.getState()).toMatchObject({ status: "refused" });
    server.answers = gives;
    controller.retry();
    await flush();
    expect(asked).toEqual(["0 hevc", "0 h264", "0 h264"]);
  });

  it("keeps HEVC when it was the connection that failed", async () => {
    const { controller, starts } = hevcSetup();
    await flush();
    controller.playerFailed();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { id: "session-1" },
    });
    expect(starts).toHaveLength(1);
  });

  it("is asked for as H.264 at once while the server lets the HEVC rest, and as HEVC again after", async () => {
    const { controller, asked, server, channelId } = hevcSetup((hevc) =>
      hevc ? resting(30) : gives(hevc),
    );
    await flush();
    expect(asked).toEqual(["0 hevc", "0 h264"]);
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { playback: { video: { codec: "h264" } } },
    });
    server.answers = gives;
    // Left and tuned again within the rest, and after it.
    for (const wait of [20_000, 10_000]) {
      controller.leave();
      await vi.advanceTimersByTimeAsync(wait);
      controller.watch(channelId);
      await flush();
    }
    expect(asked.slice(2)).toEqual(["20 h264", "30 hevc"]);
  });

  it("goes on as H.264 when the server gives the HEVC up as it starts, or while it plays", async () => {
    const { controller, deps, server, asked } = hevcSetup((hevc) =>
      hevc ? { state: "starting", playback: undefined } : gives(hevc),
    );
    vi.mocked(deps.read).mockImplementation(async (id) => {
      server.answers = (hevc) => (hevc ? resting(30) : gives(hevc));
      return session({ id, state: "ended", end_reason: "ingest_ended", refusal: undefined });
    });
    await vi.advanceTimersByTimeAsync(2_000);
    expect(asked).toEqual(["0 hevc", "1 h264"]);
    expect(controller.getState()).toMatchObject({ status: "playing" });

    const later = hevcSetup();
    await flush();
    later.server.answers = (hevc) => (hevc ? resting(60) : gives(hevc));
    later.controller.sessionEnded("session-1", "ingest_ended");
    await flush();
    expect(later.asked).toEqual(["0 hevc", "0 hevc", "0 h264"]);
    expect(later.controller.getState()).toMatchObject({
      status: "playing",
      session: { playback: { video: { codec: "h264" } } },
    });
  });

  it("waits for the HEVC when the server won't convert, with a try for the viewer, and not for ever", async () => {
    let rest = 15;
    const { controller, deps, server, asked } = hevcSetup();
    await flush();
    // As the server does it: each failure rests twice as long as the one before, up to ten minutes.
    server.answers = (hevc) =>
      hevc ? resting((rest = Math.min(600, rest * 2))) : limitProblem("conversion_off");
    controller.sessionEnded("session-1", "ingest_ended");
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unavailable", again: true },
    });
    await vi.advanceTimersByTimeAsync(100_000);
    expect(asked).toEqual([
      ...["0 hevc", "0 hevc", "0 h264"],
      ...["30 hevc", "30 h264", "90 hevc", "90 h264"],
    ]);
    // The channel isn't one that can't be played.
    expect(deps.onUnsupported).not.toHaveBeenCalled();

    // The viewer's own try, and the HEVC is there again.
    server.answers = (hevc) => (hevc ? gives(hevc) : limitProblem("conversion_off"));
    controller.retry();
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { playback: { video: { codec: "hevc" } } },
    });

    server.answers = (hevc) => (hevc ? resting(1) : limitProblem("conversion_off"));
    controller.sessionEnded("session-2", "ingest_ended");
    asked.length = 0;
    await vi.advanceTimersByTimeAsync(30 * 60_000);
    // Two questions a round, further apart each time, and then the viewer's.
    expect(asked.length).toBeLessThan(35);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unavailable" },
    });
    expect(controller.getState()).not.toHaveProperty("refusal.retryAtMs");
  });

  it.each([
    ["only a place to convert is missing", "conversion_limit"],
    ["the server is too busy to convert", "conversion_too_slow"],
  ])("waits for the HEVC as well when %s", async (_name, limit) => {
    const { controller, asked } = hevcSetup((hevc) => (hevc ? resting(30) : limitProblem(limit)));
    await flush();
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "unavailable", again: true },
    });
    await vi.advanceTimersByTimeAsync(30_000);
    expect(asked).toEqual(["0 hevc", "0 h264", "30 hevc", "30 h264"]);
  });

  it.each([
    // Neither can be had: whichever comes back first is asked for.
    [60, 20, "20 h264"],
    [20, 60, "20 hevc"],
  ])(
    "asks again after the shorter of two rests: HEVC %i s, H.264 %i s",
    async (hevc, h264, next) => {
      const { asked } = hevcSetup((isHevc) => resting(isHevc ? hevc : h264));
      await vi.advanceTimersByTimeAsync(19_000);
      expect(asked).toEqual(["0 hevc", "0 h264"]);
      await vi.advanceTimersByTimeAsync(1_000);
      expect(asked[2]).toBe(next);
    },
  );

  it.each<[string, Answer]>([
    ["can't convert", (hevc) => (hevc ? resting(30) : limitProblem("conversion_off"))],
    ["can't reach the source", () => resting(30)],
  ])(
    "is not asked for without a pause when the browser stops taking it and the server %s",
    async (_name, answers) => {
      const { controller, asked } = hevcSetup(answers);
      await vi.advanceTimersByTimeAsync(5_000);
      browser({ decodes: () => ({ smooth: false }) });
      await vi.advanceTimersByTimeAsync(11 * 60_000);
      const times = asked.map((each) => Number(each.split(" ")[0]));
      // After the first two, asked at once, each waits as long as the server says.
      for (let i = 2; i < times.length; i++) expect(times[i]! - times[i - 1]!).toBeGreaterThan(28);
      expect(controller.getState()).toMatchObject({ status: "refused" });
      expect(controller.getState()).not.toHaveProperty("refusal.retryAtMs");
    },
  );

  it.each<[string, Error | Partial<TVLiveSession>, number]>([
    [
      "an error the page doesn't know",
      new V2ProblemError(
        "test",
        {
          type: "https://siloserver.org/docs/api/v2/problems/internal_error",
          title: "Error",
          status: 500,
          detail: "Something failed.",
          instance: "urn:silo:request:test",
        } as never,
        null,
      ),
      0,
    ],
    ["no picture for 45 seconds", { state: "starting", playback: undefined }, 45],
  ])("goes on as H.264 when its start comes to %s", async (_name, answer, seconds) => {
    const { controller, deps, asked } = hevcSetup((hevc) => (hevc ? answer : gives(hevc)));
    vi.mocked(deps.read).mockImplementation(async (id: string) =>
      session({ id, state: "starting", playback: undefined }),
    );
    await vi.advanceTimersByTimeAsync(seconds * 1_000 + 2_000);
    expect(asked).toHaveLength(2);
    expect(asked[1]).toMatch(/ h264$/);
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { playback: { video: { codec: "h264" } } },
    });
  });

  it("can be had on the viewer's next try when only the settings were late and the server won't convert", async () => {
    let limitKbps = () => new Promise<number | null>(() => {});
    const { controller, asked } = hevcSetup(
      (hevc) => (hevc ? gives(hevc) : limitProblem("conversion_off")),
      () => limitKbps(),
    );
    await vi.advanceTimersByTimeAsync(2_000);
    expect(controller.getState()).toMatchObject({ status: "refused", refusal: { again: true } });
    limitKbps = async () => null;
    controller.retry();
    await flush();
    expect(asked).toEqual(["2 h264", "2 hevc"]);
    expect(controller.getState()).toMatchObject({ status: "playing" });
  });

  it("is asked for again on the viewer's own try after the playback policy denied it, and not before", async () => {
    const { controller, server, asked } = hevcSetup(() => policyDenied);
    await flush();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(asked).toEqual(["0 hevc"]);
    expect(controller.getState()).toMatchObject({ status: "refused", refusal: { kind: "denied" } });

    server.answers = gives;
    controller.retry();
    await flush();
    expect(asked).toEqual(["0 hevc", "60 hevc"]);
  });

  it("is not asked for as H.264 when the refusal is about the viewer", async () => {
    const { controller, asked } = hevcSetup(() => limitProblem("viewer_streams"));
    await vi.advanceTimersByTimeAsync(5_000);
    expect(asked).toEqual(["0 hevc"]);
    expect(controller.getState()).toMatchObject({
      status: "refused",
      refusal: { kind: "stream_limit" },
    });
  });

  it("stays paused when it fails under a paused picture, and starts without HEVC on Play", async () => {
    const { controller, deps, starts } = hevcSetup();
    await flush();
    controller.setPaused(true);
    controller.playerFailed("picture");
    vi.mocked(deps.heartbeat).mockClear();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(controller.getState()).toMatchObject({ status: "playing", resting: true });
    expect(starts).toHaveLength(1);
    // The session that failed is not kept alive for a stream nobody can see.
    expect(deps.heartbeat).not.toHaveBeenCalled();
    controller.retry();
    await flush();
    expect(starts[1]!.body.client_capabilities).toEqual({});
    expect(controller.getState()).toMatchObject({
      status: "playing",
      session: { id: "session-2" },
    });
  });
});
