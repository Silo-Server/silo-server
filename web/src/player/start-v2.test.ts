import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { PlayerConfig } from "./context/PlayerConfigContext";
import { PlayerFetchError } from "./player-fetch";
import { buildStartRequestV3 } from "./playback-session-wire-v3";
import {
  fixtureClientCapabilitiesV3,
  fixtureClientPlaybackContextV3,
  fixturePlanV3,
} from "./protocol-v3.fixtures";
import { resetSessionMutations, sessionInstallation } from "./session-mutations";
import { resetPlaybackCapabilitiesV2, startPlaybackV2 } from "./start-v2";

const startEnded = vi.hoisted(() => vi.fn());
vi.mock("./bandwidth-probe", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./bandwidth-probe")>()),
  cancelBandwidthProbe: () => startEnded,
}));

const config: PlayerConfig = {
  apiBaseUrl: "/api/v1",
  getAccessToken: () => "token",
  getProfileId: () => "profile",
  getDeviceHeaders: () => ({ "X-Silo-Device-Id": "device" }),
};
const capabilities = {
  installation_id: "7f7d1c6e-3b2f-4b7e-9a3d-2a4c7e1f0b11",
  revision: "r",
  state: "available",
  allowed: true,
  protocol_versions: [3],
  features: ["sequenced_progress_v1"],
  deliveries: ["original_http"],
};
const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
const fixtureStartRequestV3 = () =>
  buildStartRequestV3({
    fileId: 42,
    profileId: "profile",
    playbackAttemptId: "attempt-0123456789",
    qualityPreference: "auto",
    position: 0,
    forceStartPosition: false,
    clientCapabilities: fixtureClientCapabilitiesV3(),
    clientPlaybackContext: fixtureClientPlaybackContextV3(),
  });
const wireDecision = () => {
  const plan = fixturePlanV3();
  return {
    protocol_version: 3,
    server_features: ["sequenced_progress_v1"],
    outcome: "playable",
    session_id: plan.session_id,
    playback_plan: {
      ...plan,
      requested_media_file_id: String(plan.requested_media_file_id),
      effective_media_file_id: String(plan.effective_media_file_id),
      source: { ...plan.source, media_file_id: String(plan.source.media_file_id) },
    },
  };
};
const problem = (status: number, type: string) =>
  json({ type: `https://silo.example.test/problems/${type}`, detail: `${type} detail` }, status);

beforeEach(() => {
  resetPlaybackCapabilitiesV2();
  resetSessionMutations();
  startEnded.mockClear();
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("startPlaybackV2", () => {
  it("requires advertised support before starting playback with a fixed version", async () => {
    const fetcher = vi.fn().mockResolvedValueOnce(json(capabilities));
    vi.stubGlobal("fetch", fetcher);
    await expect(
      startPlaybackV2(config, {
        ...fixtureStartRequestV3(),
        allow_alternate_versions: false,
      }),
    ).rejects.toThrow("same version");
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("reads capabilities once, sends installation_id and string file_id, and registers the session", async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(json(wireDecision(), 201))
      .mockResolvedValueOnce(json(wireDecision(), 201));
    vi.stubGlobal("fetch", fetcher);
    const request = fixtureStartRequestV3();
    const decision = await startPlaybackV2(config, request);
    await startPlaybackV2(config, request);
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(fetcher.mock.calls[0]![0]).toBe("/api/v2/playback/capabilities");
    expect(fetcher.mock.calls[1]![0]).toBe("/api/v2/playback/start");
    const body = JSON.parse(fetcher.mock.calls[1]![1].body);
    expect(body.installation_id).toBe(capabilities.installation_id);
    expect(body.file_id).toBe(String(request.file_id));
    expect(body.playback_attempt_id).toBe(request.playback_attempt_id);
    expect(typeof decision.playback_plan!.effective_media_file_id).toBe("number");
    expect(typeof decision.playback_plan!.source.media_file_id).toBe("number");
    expect(sessionInstallation(decision.playback_plan!.session_id!)).toBe(
      capabilities.installation_id,
    );
  });

  it("retries the identical body on 502, 503, 504 and network failures within the budget", async () => {
    vi.useFakeTimers();
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(problem(503, "dependency_unavailable"))
      .mockResolvedValueOnce(new Response("bad gateway", { status: 502 }))
      .mockResolvedValueOnce(new Response("gateway timeout", { status: 504 }))
      .mockRejectedValueOnce(new TypeError("network"))
      .mockResolvedValueOnce(json(wireDecision(), 201));
    vi.stubGlobal("fetch", fetcher);
    const pending = startPlaybackV2(config, fixtureStartRequestV3());
    await vi.advanceTimersByTimeAsync(8_000);
    const decision = await pending;
    expect(decision.playback_plan).toBeDefined();
    expect(fetcher).toHaveBeenCalledTimes(6);
    expect(fetcher.mock.calls[1]![1].body).toBe(fetcher.mock.calls[5]![1].body);
  });

  // The server may already hold the lost start's session, so a 500 on the
  // retry is not final: the next retry replays the stored decision.
  it("retries a lost successful body with the identical start, past a 500", async () => {
    vi.useFakeTimers();
    const lost = json(wireDecision(), 201);
    vi.spyOn(lost, "text").mockRejectedValue(new TypeError("lost response body"));
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(lost)
      .mockResolvedValueOnce(problem(500, "internal_error"))
      .mockResolvedValueOnce(json(wireDecision(), 201));
    vi.stubGlobal("fetch", fetcher);
    const result = startPlaybackV2(config, fixtureStartRequestV3()).catch(
      (error: unknown) => error,
    );
    await vi.advanceTimersByTimeAsync(1_500);
    expect(await result).toMatchObject({ outcome: "playable" });
    expect(fetcher.mock.calls[1]![1].body).toBe(fetcher.mock.calls[3]![1].body);
  });

  it("bounds stalled response bodies and the final retry by the whole budget", async () => {
    vi.useFakeTimers();
    const started = Date.now();
    const requests: { at: number; body: unknown }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith("capabilities")) return json(capabilities);
        requests.push({ at: Date.now() - started, body: init!.body });
        const response = json(wireDecision(), 201);
        vi.spyOn(response, "text").mockImplementation(
          () =>
            new Promise<string>((_resolve, reject) => {
              init!.signal!.addEventListener("abort", () => reject(init!.signal!.reason), {
                once: true,
              });
            }),
        );
        return response;
      }),
    );
    let finished: number | undefined;
    const result = startPlaybackV2(config, fixtureStartRequestV3()).catch((error: unknown) => {
      finished = Date.now() - started;
      return error;
    });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(finished).toBe(60_000);
    expect(await result).toMatchObject({ name: "TimeoutError" });
    expect(requests).toHaveLength(2);
    expect(requests[0]!.body).toBe(requests[1]!.body);
    expect(sessionInstallation(wireDecision().session_id!)).toBeUndefined();
  });

  it("cancels during backoff without another request", async () => {
    vi.useFakeTimers();
    const controller = new AbortController();
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json(capabilities))
      .mockRejectedValue(new TypeError("lost reply"));
    vi.stubGlobal("fetch", fetcher);
    let finished = false;
    const result = startPlaybackV2(config, fixtureStartRequestV3(), {
      signal: controller.signal,
    }).catch((error: unknown) => {
      finished = true;
      return error;
    });
    await vi.advanceTimersByTimeAsync(100);
    controller.abort();
    await vi.advanceTimersByTimeAsync(0);
    expect(finished).toBe(true);
    expect(await result).toMatchObject({ name: "AbortError" });
    await vi.advanceTimersByTimeAsync(60_000);
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it("does not register a session when canceled while reading its decision", async () => {
    const controller = new AbortController();
    const response = json(wireDecision(), 201);
    vi.spyOn(response, "text").mockImplementation(async () => {
      controller.abort();
      return JSON.stringify(wireDecision());
    });
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(response);
    vi.stubGlobal("fetch", fetcher);
    await expect(
      startPlaybackV2(config, fixtureStartRequestV3(), { signal: controller.signal }),
    ).rejects.toMatchObject({ name: "AbortError" });
    expect(sessionInstallation(wireDecision().session_id!)).toBeUndefined();
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it("does not retry a 500, which reports an unexpected server failure", async () => {
    vi.useFakeTimers();
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(problem(500, "internal_error"))
      .mockResolvedValue(json(wireDecision(), 201));
    vi.stubGlobal("fetch", fetcher);
    const pending = startPlaybackV2(config, fixtureStartRequestV3()).catch((e: unknown) => e);
    await vi.advanceTimersByTimeAsync(1_000);
    const error = await pending;
    expect(error).toMatchObject({ status: 500, code: "internal_error" });
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it("does not retry a 4xx and reports the problem code", async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(problem(409, "idempotency_conflict"));
    vi.stubGlobal("fetch", fetcher);
    const error = await startPlaybackV2(config, fixtureStartRequestV3()).catch((e: unknown) => e);
    expect(error).toBeInstanceOf(PlayerFetchError);
    expect(error).toMatchObject({ status: 409, code: "idempotency_conflict" });
    expect(fetcher).toHaveBeenCalledTimes(2);
  });

  it("forgets memoized capabilities after installation_changed", async () => {
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(problem(409, "installation_changed"))
      .mockResolvedValueOnce(json({ ...capabilities, installation_id: "new" }))
      .mockResolvedValueOnce(json(wireDecision(), 201));
    vi.stubGlobal("fetch", fetcher);
    await expect(startPlaybackV2(config, fixtureStartRequestV3())).rejects.toMatchObject({
      code: "installation_changed",
    });
    await startPlaybackV2(config, fixtureStartRequestV3());
    expect(fetcher.mock.calls[2]![0]).toBe("/api/v2/playback/capabilities");
    expect(JSON.parse(fetcher.mock.calls[3]![1].body).installation_id).toBe("new");
  });

  it("retries a capabilities read that answered 500 before any start was sent", async () => {
    vi.useFakeTimers();
    const fetcher = vi
      .fn()
      .mockResolvedValueOnce(new Response("internal error", { status: 500 }))
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(json(wireDecision(), 201));
    vi.stubGlobal("fetch", fetcher);
    const pending = startPlaybackV2(config, fixtureStartRequestV3());
    await vi.advanceTimersByTimeAsync(500);
    expect(await pending).toMatchObject({ outcome: "playable" });
  });

  // F1: a capabilities read stalled behind the server's speed-test target.
  it("does not fail a start on a capabilities read that times out", async () => {
    vi.useFakeTimers();
    const timedOut = () => Promise.reject(new DOMException("signal timed out", "TimeoutError"));
    const fetcher = vi
      .fn()
      .mockImplementationOnce(timedOut)
      .mockResolvedValueOnce(json(capabilities))
      .mockResolvedValueOnce(json(wireDecision(), 201));
    vi.stubGlobal("fetch", fetcher);
    // Without capabilities to fall back on, the read is retried within the start's budget.
    const first = startPlaybackV2(config, fixtureStartRequestV3());
    await vi.advanceTimersByTimeAsync(500);
    expect(await first).toMatchObject({ outcome: "playable" });
    // Once they are stale, a refresh that times out starts with the last ones at once.
    vi.advanceTimersByTime(601_000);
    fetcher.mockImplementationOnce(timedOut).mockResolvedValueOnce(json(wireDecision(), 201));
    expect(await startPlaybackV2(config, fixtureStartRequestV3())).toMatchObject({
      outcome: "playable",
    });
    expect(JSON.parse(fetcher.mock.calls[4]![1].body).installation_id).toBe(
      capabilities.installation_id,
    );
  });
});
