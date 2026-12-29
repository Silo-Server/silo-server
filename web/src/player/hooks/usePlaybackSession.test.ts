import { act, renderHook, waitFor } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";

import { forgetBandwidthEstimate } from "../bandwidth-probe";
import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
import { buildReplanRequestV3, VIDEO_CLIENT_FEATURES_V3 } from "../playback-session-wire-v3";
import {
  fixtureClientCapabilitiesV3,
  fixtureClientPlaybackContextV3,
  fixturePlanV3,
  fixtureSubtitleInventoryItemV3,
} from "../protocol-v3.fixtures";
import type { PlanV3 } from "../protocol-v3";
import type { PlayerFileVersion } from "../types";
import { resetSessionMutations } from "../session-mutations";
import { resetCodecDetectionForTests } from "./useCodecDetection";
import {
  FAILURE_PROGRESSIVE_DROP_REPEATED,
  RECONNECT_BASE_DELAY_MS,
  RECONNECT_MAX_ATTEMPTS,
  RECONNECT_MAX_DELAY_MS,
  reconnectDelayMs,
  usePlaybackSession,
  type UsePlaybackSessionResult,
} from "./usePlaybackSession";

// These hook tests exercise plan adoption and replacement against a transport
// boundary. The v2 start/replan helpers are covered by their own tests; here
// they forward to the same fetch stubs under the v2 base.
vi.mock("../start-v2", () => ({
  startPlaybackV2: async (config: PlayerConfig, body: unknown) => {
    const { playerFetch } = await import("../player-fetch");
    const { registerSessionMutations } = await import("../session-mutations");
    const decision = await playerFetch<import("../protocol-v3").DecisionResponseV3>(
      { ...config, apiBaseUrl: "/api/v2" },
      "/playback/start",
      { method: "POST", body: JSON.stringify(body) },
    );
    const sessionId = decision.playback_plan?.session_id ?? decision.session_id;
    if (decision.playback_plan && sessionId) registerSessionMutations(sessionId, "installation");
    return decision;
  },
}));
vi.mock("../lifecycle-v2", () => ({
  replanV2: async (config: PlayerConfig, sessionId: string, body: unknown) => {
    const { playerFetch } = await import("../player-fetch");
    return playerFetch({ ...config, apiBaseUrl: "/api/v2" }, `/playback/${sessionId}/replan`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  },
}));

const playerConfig: PlayerConfig = {
  apiBaseUrl: "/api/v1",
  getAccessToken: () => "token",
  getProfileId: () => "profile-1",
  getDeviceHeaders: () => ({ "X-Silo-Device-Id": "test-device" }),
  getProfileToken: () => null,
};

function wrapper({ children }: { children: ReactNode }) {
  return createElement(PlayerConfigProvider, { config: playerConfig, children });
}

function jsonResponse(body: unknown, init: ResponseInit = {}) {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
    ...init,
  });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((settle) => {
    resolve = settle;
  });
  return { promise, resolve };
}

const OUTPUT_CHANGE = ["playback_plan_v3", "output_change_v1"];

/** A playable start reply; `serverFeatures` defaults to plain plan v3. */
function playable(
  sessionId: string,
  plan = fixturePlanV3({ session_id: sessionId }),
  serverFeatures = ["playback_plan_v3"],
) {
  return {
    protocol_version: 3,
    server_features: serverFeatures,
    outcome: "playable",
    session_id: sessionId,
    playback_plan: plan,
  };
}

/** Renders the hook for request-1 on file 7 at Auto quality. */
function renderSession() {
  return renderHook(() => usePlaybackSession("request-1", [], [], 7, 0, false, "auto"), {
    wrapper,
  });
}

/**
 * Serves a playable start for session-1, answers its replans with `replan`,
 * and accepts route events and stops.
 */
function sessionFetch(
  replan: (init?: RequestInit) => Response | Promise<Response>,
  startPlan = fixturePlanV3(),
) {
  return vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url.endsWith("/playback/start")) {
      return jsonResponse(playable("session-1", startPlan), { status: 201 });
    }
    if (url.endsWith("/playback/session-1/replan")) return replan(init);
    if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
    if (init?.method === "DELETE") return jsonResponse({ outcome: "stopped" });
    throw new Error(`Unexpected request: ${url}`);
  });
}

afterEach(() => {
  resetCodecDetectionForTests();
  resetSessionMutations();
  forgetBandwidthEstimate();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const replanBase = {
  plan: fixturePlanV3(),
  playbackAttemptId: "attempt-0123456789",
  replanRequestId: "replan-0123456789",
  planAttemptId: "plan-attempt-0123456789",
  qualityPreference: "auto",
  positionSeconds: 120,
  attemptedPlanKeys: [],
  attemptCount: 1,
  clientCapabilities: fixtureClientCapabilitiesV3(),
  clientPlaybackContext: fixtureClientPlaybackContextV3(),
};

describe("buildReplanRequestV3", () => {
  it("echoes the plan's identity so the server can detect a stale plan", () => {
    expect(buildReplanRequestV3({ ...replanBase, operation: "track_change" })).toMatchObject({
      protocol_version: 3,
      operation: "track_change",
      failed_plan_id: "plan:0123456789abcdef",
      plan_attempt_key: "v3:0123456789abcdef",
      position_seconds: 120,
    });
  });

  // A replan that sends `client_features` replaces the negotiated list, so a
  // replan which advertised less than the start did would silently withdraw the
  // promise the server gates the invalidation command on.
  it("re-advertises the same features a start negotiated", () => {
    expect(
      buildReplanRequestV3({
        ...replanBase,
        operation: "failure_recovery",
        extraClientFeatures: VIDEO_CLIENT_FEATURES_V3,
      }).client_features,
    ).toEqual([
      "playback_plan_v3",
      "plan_invalidated_v1",
      "marker_thumbnails_v1",
      "paused_timeout_v1",
      "multipart_item_timeline_v1",
    ]);
  });

  it("clears the subtitle selection when the subtitle override is null", () => {
    const plan = fixturePlanV3({
      selected_tracks: {
        audio: { id: "file:7:audio:0", index: 0 },
        subtitle: { id: "file:7:subtitle:2", index: 2 },
      },
    });

    const body = buildReplanRequestV3({
      ...replanBase,
      plan,
      operation: "track_change",
      subtitle: null,
    });

    expect(body.selected_tracks).not.toHaveProperty("subtitle");
    expect(body.selected_tracks.audio).toEqual({ id: "file:7:audio:0", index: 0 });
  });

  it("carries the loop guard and the failure classification on a recovery", () => {
    const body = buildReplanRequestV3({
      ...replanBase,
      operation: "failure_recovery",
      attemptedPlanKeys: ["v3:aaaaaaaaaaaaaaaa"],
      attemptCount: 2,
      failure: { classification: "decoder_error", message: "no decoder" },
    });

    expect(body).toMatchObject({
      operation: "failure_recovery",
      attempted_plan_keys: ["v3:aaaaaaaaaaaaaaaa"],
      attempt_count: 2,
      failure: { classification: "decoder_error", message: "no decoder" },
    });
  });
});

describe("usePlaybackSession quality changes", () => {
  it("rolls back a rejected quality and keeps it out of later replans", async () => {
    const plan = fixturePlanV3();
    let replanCount = 0;
    const fetchMock = sessionFetch(() => {
      replanCount += 1;
      if (replanCount === 1) {
        return jsonResponse({ message: "temporary failure" }, { status: 500 });
      }
      return jsonResponse(
        playable(
          "session-1",
          fixturePlanV3({
            plan_id: "plan:fedcba9876543210",
            plan_attempt_key: "v3:fedcba9876543210",
          }),
        ),
      );
    }, plan);
    vi.stubGlobal("fetch", fetchMock);
    const { result, unmount } = renderHook(
      () => usePlaybackSession("request-1", [], [], 7, 0, false, "original"),
      { wrapper },
    );

    await waitFor(() => expect(result.current.plan).not.toBeNull());
    // A stored "original" is the legacy spelling of Auto.
    expect(result.current.qualityPreference).toBe("auto");

    act(() => result.current.changeQuality("720p", 120));
    await waitFor(() => {
      expect(result.current.replanning).toBe(false);
      expect(result.current.qualityPreference).toBe("auto");
      expect(result.current.error).toBeTruthy();
    });

    act(() => result.current.refreshSubtitles(120));
    await waitFor(() => expect(replanCount).toBe(2));

    const replanBodies = fetchMock.mock.calls
      .filter(([url]) => String(url).endsWith("/playback/session-1/replan"))
      .map(([, init]) => JSON.parse(String(init?.body)) as { quality_preference: string });
    expect(replanBodies.map((body) => body.quality_preference)).toEqual(["720p", "auto"]);

    const startBody = JSON.parse(
      String(
        fetchMock.mock.calls.find(([url]) => String(url).endsWith("/playback/start"))?.[1]?.body,
      ),
    ) as Record<string, unknown>;
    expect(startBody.quality_preference).toBe("auto");

    unmount();
  });

  it("replans Auto with the lower estimate a stall step-down recorded", async () => {
    const plan = fixturePlanV3();
    const fetchMock = sessionFetch(() => {
      return jsonResponse(
        playable(
          "session-1",
          fixturePlanV3({
            plan_id: "plan:fedcba9876543210",
            plan_attempt_key: "v3:fedcba9876543210",
          }),
        ),
      );
    }, plan);
    vi.stubGlobal("fetch", fetchMock);
    const bodiesTo = (suffix: string) =>
      fetchMock.mock.calls
        .filter(([url]) => String(url).endsWith(suffix))
        .map(([, init]) => JSON.parse(String(init?.body)) as Record<string, unknown>);

    // The viewer's saved maximum is 8 Mbps.
    const { result, unmount } = renderHook(
      () => usePlaybackSession("request-1", [], [], 7, 0, false, "auto", 8_000),
      { wrapper },
    );
    await waitFor(() => expect(result.current.plan).not.toBeNull());
    // Nothing was measured yet, so Auto starts without an estimate.
    expect(bodiesTo("/playback/start")[0]).not.toHaveProperty("bandwidth_estimate_kbps");
    expect(bodiesTo("/playback/start")[0]?.bandwidth_cap_kbps).toBe(8_000);

    // What the buffering controller sends when Auto keeps stalling.
    act(() =>
      result.current.changeQuality("auto", 120, {
        operation: "quality_change",
        quality_preference: "auto",
        bandwidth_estimate_kbps: 4200,
        bandwidth_estimate_source: "observed_rebuffer",
      }),
    );
    await waitFor(() => expect(bodiesTo("/playback/session-1/replan")).toHaveLength(1));
    expect(bodiesTo("/playback/session-1/replan")[0]).toMatchObject({
      operation: "quality_change",
      quality_preference: "auto",
      bandwidth_estimate_kbps: 4_200,
      bandwidth_cap_kbps: 8_000,
    });
    await waitFor(() => expect(result.current.replanning).toBe(false));

    // The cap stays the viewer's own saved maximum on a fixed quality too.
    act(() => result.current.changeQuality("720p", 130));
    await waitFor(() => expect(bodiesTo("/playback/session-1/replan")).toHaveLength(2));
    expect(bodiesTo("/playback/session-1/replan")[1]).toMatchObject({
      quality_preference: "720p",
      bandwidth_cap_kbps: 8_000,
    });

    unmount();
  });

  it("replans active playback when the network tier changes cap or quality", async () => {
    let planCount = 0;
    const fetchMock = sessionFetch(() => {
      planCount += 1;
      return jsonResponse(
        playable(
          "session-1",
          fixturePlanV3({
            plan_id: `plan:tier-${planCount}`,
            plan_attempt_key: `v3:tier-${planCount}`,
          }),
        ),
      );
    }, fixturePlanV3());
    vi.stubGlobal("fetch", fetchMock);
    const bodiesTo = (suffix: string) =>
      fetchMock.mock.calls
        .filter(([url]) => String(url).endsWith(suffix))
        .map(([, init]) => JSON.parse(String(init?.body)) as Record<string, unknown>);

    const { result, rerender, unmount } = renderHook(
      ({
        quality,
        cap,
        tier,
      }: {
        quality: string;
        cap: number | null;
        tier: "unmetered" | "metered" | "low_data";
      }) =>
        usePlaybackSession(
          "request-1",
          [],
          [],
          7,
          0,
          false,
          quality,
          cap,
          undefined,
          undefined,
          undefined,
          undefined,
          true,
          "always",
          false,
          tier,
        ),
      {
        wrapper,
        initialProps: {
          quality: "auto",
          cap: 10_000 as number | null,
          tier: "metered" as "unmetered" | "metered" | "low_data",
        },
      },
    );
    await waitFor(() => expect(result.current.plan).not.toBeNull());
    expect(bodiesTo("/playback/start")[0]?.bandwidth_cap_kbps).toBe(10_000);

    // Settings resolving on the same tier must not trigger a replan.
    rerender({ quality: "auto", cap: 12_000, tier: "metered" });
    await Promise.resolve();
    expect(bodiesTo("/playback/session-1/replan")).toHaveLength(0);

    // Enabling Data Saver lowers the active cap from 10 Mbps to 2 Mbps.
    rerender({ quality: "auto", cap: 2_000, tier: "low_data" });
    await waitFor(() => expect(bodiesTo("/playback/session-1/replan")).toHaveLength(1));
    expect(bodiesTo("/playback/session-1/replan")[0]).toMatchObject({
      operation: "quality_change",
      quality_preference: "auto",
      bandwidth_cap_kbps: 2_000,
    });
    await waitFor(() => expect(result.current.replanning).toBe(false));

    // A manual quality pick stays in place while a later tier change updates the cap.
    act(() => result.current.changeQuality("720p", 90));
    await waitFor(() => expect(bodiesTo("/playback/session-1/replan")).toHaveLength(2));
    await waitFor(() => expect(result.current.replanning).toBe(false));

    rerender({ quality: "auto", cap: null, tier: "unmetered" });
    await waitFor(() => expect(bodiesTo("/playback/session-1/replan")).toHaveLength(3));
    expect(bodiesTo("/playback/session-1/replan")[2]).toMatchObject({
      operation: "quality_change",
      quality_preference: "720p",
    });
    expect(bodiesTo("/playback/session-1/replan")[2]).not.toHaveProperty("bandwidth_cap_kbps");

    unmount();
  });

  describe("under a saved 2 Mbps cap", () => {
    type Tier = "unmetered" | "metered" | "low_data";
    const menu = [
      { label: "original", preserves_source: true, bitrate_kbps: 25_000 },
      { label: "2160p-low", preserves_source: false, height: 2160, bitrate_kbps: 10_000 },
      { label: "1080p-medium", preserves_source: false, height: 1080, bitrate_kbps: 6_000 },
      { label: "720p-low", preserves_source: false, height: 720, bitrate_kbps: 1_500 },
    ];
    const refusal = () => jsonResponse({ message: "temporary failure" }, { status: 500 });

    /** Plays Auto and returns the quality and cap of every start and replan sent. */
    async function playCapped(replies: Array<() => Response | Promise<Response>> = []) {
      let planCount = 0;
      const plan = () => {
        planCount += 1;
        return fixturePlanV3({
          plan_id: `plan:pick-${planCount}`,
          plan_attempt_key: `v3:pick-${planCount}`,
          available_qualities: menu,
        });
      };
      const fetchMock = sessionFetch(
        () => replies.shift()?.() ?? jsonResponse(playable("session-1", plan())),
        plan(),
      );
      vi.stubGlobal("fetch", fetchMock);
      const rendered = renderHook(
        ({ request, cap, tier }: { request: string; cap: number; tier: Tier }) =>
          usePlaybackSession(
            request,
            [],
            [],
            7,
            0,
            false,
            "auto",
            cap,
            undefined,
            undefined,
            undefined,
            undefined,
            true,
            "always",
            false,
            tier,
          ),
        {
          wrapper,
          initialProps: { request: "request-1", cap: 2_000, tier: "metered" as Tier },
        },
      );
      const sent = () =>
        fetchMock.mock.calls
          .filter(([url]) => /\/playback\/(start|session-1\/replan)$/.test(String(url)))
          .map(([, init]) => {
            const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
            return [body.quality_preference, body.bandwidth_cap_kbps ?? null];
          });
      /** Runs a change and returns the quality and cap of the one request it sent. */
      const requestFrom = async (change: () => void) => {
        const before = sent().length;
        act(change);
        await waitFor(() => {
          expect(sent()).toHaveLength(before + 1);
          expect(rendered.result.current.replanning).toBe(false);
          expect(rendered.result.current.replacing).toBe(false);
        });
        return sent()[before];
      };
      await waitFor(() => expect(rendered.result.current.plan).not.toBeNull());
      expect(sent()).toEqual([["auto", 2_000]]);
      return { ...rendered, sent, requestFrom, fetchMock };
    }

    it("sends no cap with a picked rung until the viewer goes back to Auto", async () => {
      const { result, rerender, sent, requestFrom, unmount } = await playCapped();

      const picked = ["2160p-low", null];
      expect(await requestFrom(() => result.current.changeQuality("2160p-low", 30))).toEqual(
        picked,
      );
      // Nor do later replans and a restart of the title.
      expect(await requestFrom(() => result.current.switchAudioTrack(1, 40))).toEqual(picked);
      expect(await requestFrom(() => result.current.switchVersion(8, 50))).toEqual(picked);

      // The pick stands when the network's own cap changes, so nothing reloads.
      const settled = sent().length;
      rerender({ request: "request-1", cap: 1_000, tier: "low_data" });
      await act(async () => {
        await Promise.resolve();
      });
      expect(sent()).toHaveLength(settled);
      expect(result.current.savedCapIgnored).toBe(true);

      expect(await requestFrom(() => result.current.changeQuality("auto", 60))).toEqual([
        "auto",
        1_000,
      ]);
      expect(result.current.savedCapIgnored).toBe(false);

      // Another title starts from the saved settings.
      await requestFrom(() => result.current.changeQuality("2160p-low", 70));
      expect(
        await requestFrom(() => rerender({ request: "request-2", cap: 1_000, tier: "low_data" })),
      ).toEqual(["auto", 1_000]);

      unmount();
    });

    async function holdVersionSwitch({
      result,
      fetchMock,
    }: Awaited<ReturnType<typeof playCapped>>) {
      const replacement = fixturePlanV3({
        session_id: "session-2",
        requested_media_file_id: 8,
        effective_media_file_id: 8,
        timeline: {
          ...fixturePlanV3().timeline,
          source_start_seconds: 50,
          player_start_seconds: 50,
        },
        available_qualities: menu,
      });
      const starting = deferred<void>();
      const start = deferred<Response>();
      const pick = deferred<Response>();
      const playableReply = () => jsonResponse(playable("session-2", replacement));
      const requests: Record<string, unknown>[] = [];
      vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.endsWith("/playback/start")) {
          starting.resolve();
          return start.promise;
        }
        if (url.endsWith("/session-2/replan")) {
          requests.push(JSON.parse(String(init?.body)));
          if (requests.length === 1) return pick.promise;
          return playableReply();
        }
        return fetchMock(input, init);
      });
      act(() => result.current.switchVersion(8, 50));
      await starting.promise;
      return {
        requests,
        releaseStart: async () => {
          await act(async () => start.resolve(playableReply()));
          await waitFor(() => expect(result.current.sessionId).toBe("session-2"));
        },
        releasePick: async (reply = playableReply()) => {
          await act(async () => pick.resolve(reply));
        },
      };
    }

    it("applies Auto to the new session when picked during a version switch", async () => {
      const session = await playCapped();
      const { result, requestFrom, sent, unmount } = session;
      await requestFrom(() => result.current.changeQuality("2160p-low", 30));
      const { releaseStart, releasePick, requests } = await holdVersionSwitch(session);
      await act(async () => result.current.changeQuality("auto", 51));
      await releaseStart();
      expect(result.current.qualityPreference).toBe("auto");
      expect(result.current.savedCapIgnored).toBe(true);
      expect(sent()).toHaveLength(2);
      await waitFor(() => expect(requests).toHaveLength(1));
      expect(requests).toMatchObject([
        { operation: "quality_change", quality_preference: "auto", bandwidth_cap_kbps: 2_000 },
      ]);

      await releasePick();
      await waitFor(() => expect(result.current.savedCapIgnored).toBe(false));
      act(() => result.current.switchAudioTrack(1, 60));
      await waitFor(() => expect(requests).toHaveLength(2));
      expect(requests[1]).toMatchObject({ quality_preference: "auto", bandwidth_cap_kbps: 2_000 });
      unmount();
    });

    it("keeps the latest seek on a version pick that then waits behind old audio", async () => {
      const audio = deferred<Response>();
      const session = await playCapped([() => audio.promise]);
      const { result, sent, unmount } = session;
      act(() => result.current.switchAudioTrack(1, 40));
      await waitFor(() => expect(sent()).toHaveLength(2));

      const { releaseStart, releasePick, requests } = await holdVersionSwitch(session);
      act(() => result.current.changeQuality("2160p-low", 51));
      act(() => result.current.reportSeek(75));
      act(() => result.current.reportSeek(30));
      await releaseStart();
      await act(async () => audio.resolve(jsonResponse(playable("session-1"))));
      await waitFor(() => expect(requests).toHaveLength(1));
      expect(requests[0]).toMatchObject({
        operation: "quality_change",
        quality_preference: "2160p-low",
        position_seconds: 30,
      });
      await releasePick();
      unmount();
    });

    it("folds repeated server reanchors into the version pick without reopening the old file", async () => {
      const session = await playCapped();
      const { result, sent, unmount } = session;
      const { releaseStart, releasePick, requests } = await holdVersionSwitch(session);
      act(() => result.current.changeQuality("2160p-low", 51));
      act(() => {
        void result.current.reanchorSeek(90);
        void result.current.reanchorSeek(0);
      });
      await releaseStart();
      await waitFor(() => expect(requests).toHaveLength(1));
      expect(requests[0]).toMatchObject({ operation: "quality_change", position_seconds: 0 });
      expect(sent()).toHaveLength(1);
      await releasePick();
      unmount();
    });

    it("ignores a reanchor reply from the old session after the version starts", async () => {
      const reanchor = deferred<Response>();
      const session = await playCapped([() => reanchor.promise]);
      const { result, sent, unmount } = session;
      const { releaseStart, releasePick, requests } = await holdVersionSwitch(session);
      act(() => {
        void result.current.reanchorSeek(40);
      });
      await waitFor(() => expect(sent()).toHaveLength(2));
      act(() => result.current.changeQuality("2160p-low", 41));
      act(() => result.current.reportSeek(30));
      await releaseStart();
      await act(async () => reanchor.resolve(jsonResponse(playable("session-1"))));
      expect(result.current.sessionId).toBe("session-2");
      await waitFor(() => expect(requests).toHaveLength(1));
      expect(requests[0]).toMatchObject({ operation: "quality_change", position_seconds: 30 });
      await releasePick();
      unmount();
    });

    it.each([
      { failure: "before", first: "start" },
      { failure: "during", first: "start" },
      { failure: "during", first: "audio" },
    ])(
      "keeps a pick when the old decoder fails $failure a switch ($first finishes first)",
      async ({ failure, first }) => {
        const audio = deferred<Response>();
        const session = await playCapped([() => audio.promise]);
        const { result, sent, unmount } = session;
        act(() => result.current.switchAudioTrack(1, 40));
        await waitFor(() => expect(sent()).toHaveLength(2));

        const failDecoder = () =>
          act(() => result.current.recoverFromFailure({ classification: "decoder_error" }, 45));
        if (failure === "before") {
          failDecoder();
          // Recovery still takes priority on the session that failed.
          const blocked = vi.fn();
          act(() => result.current.changeQuality("1080p-medium", 46, undefined, blocked));
          expect(blocked).toHaveBeenCalledWith(undefined);
          expect(result.current.qualityPreference).toBe("auto");
        }
        const { releaseStart, releasePick, requests } = await holdVersionSwitch(session);
        if (failure === "during") failDecoder();
        act(() => result.current.changeQuality("2160p-low", 51));
        if (first === "start") await releaseStart();
        await act(async () => audio.resolve(jsonResponse(playable("session-1"))));
        if (first === "audio") await releaseStart();

        await waitFor(() => expect(requests).toHaveLength(1));
        expect(requests[0]).toMatchObject({
          operation: "quality_change",
          quality_preference: "2160p-low",
        });
        expect(requests[0]).not.toHaveProperty("bandwidth_cap_kbps");
        await releasePick();
        await waitFor(() => expect(result.current.savedCapIgnored).toBe(true));
        expect(sent()).toHaveLength(2);
        unmount();
      },
    );

    it("recovers the new version at its adopted quality while the old tier request waits", async () => {
      const tier = deferred<Response>();
      const session = await playCapped([() => tier.promise]);
      const { result, rerender, sent, unmount } = session;
      rerender({ request: "request-1", cap: 1_500, tier: "low_data" });
      await waitFor(() => expect(sent()[1]).toEqual(["auto", 1_500]));

      act(() => result.current.changeQuality("2160p-low", 40));
      const { releaseStart, releasePick, requests } = await holdVersionSwitch(session);
      act(() => result.current.changeQuality("1080p-medium", 51));
      await releaseStart();
      expect(result.current.savedCapIgnored).toBe(true);

      // Recovery displaces 1080p Medium. Only the new session's 2160p Low
      // can still play, even though the old session's Auto has no reply yet.
      act(() => result.current.recoverFromFailure({ classification: "decoder_error" }, 52));
      await act(async () => tier.resolve(jsonResponse(playable("session-1"))));
      await waitFor(() => expect(requests).toHaveLength(1));
      expect(requests[0]).toMatchObject({
        operation: "failure_recovery",
        quality_preference: "2160p-low",
      });
      expect(requests[0]).not.toHaveProperty("bandwidth_cap_kbps");
      await releasePick();
      expect(result.current.qualityPreference).toBe("2160p-low");
      expect(result.current.savedCapIgnored).toBe(true);
      unmount();
    });

    it.each([
      { outcome: "accepted", cap: 1_000 },
      { outcome: "superseded", cap: 1_000 },
      { outcome: "refused", cap: 1_500 },
    ])("defers a tier change behind a queued pick ($outcome)", async ({ outcome, cap }) => {
      const audio = deferred<Response>();
      const session = await playCapped([() => audio.promise]);
      const { result, sent, rerender, unmount } = session;
      act(() => result.current.switchAudioTrack(1, 40));
      await waitFor(() => expect(sent()).toHaveLength(2));

      const { releaseStart, releasePick, requests } = await holdVersionSwitch(session);
      act(() => result.current.changeQuality("2160p-low", 51));
      if (outcome === "refused") {
        act(() => {
          void result.current.reanchorSeek(30);
        });
      }
      rerender({ request: "request-1", cap, tier: "low_data" });
      await releaseStart();
      if (outcome === "superseded") {
        expect(result.current.qualityPreference).toBe("2160p-low");
        act(() => result.current.changeQuality("1080p-medium", 52));
      }
      const latest = outcome === "superseded" ? "1080p-medium" : "2160p-low";
      await act(async () => audio.resolve(jsonResponse(playable("session-1"))));
      await waitFor(() => expect(requests).toHaveLength(1));
      expect(requests[0]).toMatchObject({
        operation: "quality_change",
        quality_preference: latest,
      });
      expect(requests[0]).not.toHaveProperty("bandwidth_cap_kbps");
      expect(result.current.savedCapIgnored).toBe(false);

      if (outcome === "refused") {
        expect(requests[0]?.position_seconds).toBe(30);
        await releasePick(jsonResponse({ message: "conflict" }, { status: 409 }));
        await waitFor(() => expect(requests).toHaveLength(2));
        expect(requests[1]).toMatchObject({
          quality_preference: "auto",
          bandwidth_cap_kbps: cap,
          position_seconds: 30,
        });
        await waitFor(() => expect(result.current.networkTierRevision).toBe(1));
        expect(result.current.savedCapIgnored).toBe(false);
      } else {
        await releasePick();
        await waitFor(() => expect(result.current.savedCapIgnored).toBe(true));
        expect(result.current.qualityPreference).toBe(latest);
        expect(requests).toHaveLength(1);
      }
      unmount();
    });

    it("uses playback progress after a local seek when an in-flight pick is refused", async () => {
      const pick = deferred<Response>();
      const { result, sent, fetchMock, rerender, unmount } = await playCapped([() => pick.promise]);
      act(() => result.current.changeQuality("2160p-low", 51));
      await waitFor(() => expect(sent()).toHaveLength(2));
      rerender({ request: "request-1", cap: 1_500, tier: "low_data" });
      act(() => result.current.reportSeek(30));
      act(() => result.current.updatePlaybackState(36, true));
      await act(async () => pick.resolve(jsonResponse({ message: "conflict" }, { status: 409 })));
      await waitFor(() => expect(result.current.networkTierRevision).toBe(1));
      const replans = fetchMock.mock.calls.filter(([url]) => String(url).endsWith("/replan"));
      expect(JSON.parse(String(replans[1]?.[1]?.body))).toMatchObject({
        quality_preference: "auto",
        position_seconds: 36,
      });
      unmount();
    });

    it("rechecks an alternate file on a relaxed tier only when the saved cap applies", async () => {
      const alternate = () =>
        jsonResponse(
          playable(
            "session-1",
            fixturePlanV3({ effective_media_file_id: 8, available_qualities: menu }),
          ),
        );
      const { result, rerender, requestFrom, sent, unmount } = await playCapped([
        alternate,
        alternate,
      ]);
      await requestFrom(() => result.current.changeQuality("2160p-low", 30));
      const revision = result.current.planRevision;
      await act(async () => rerender({ request: "request-1", cap: 2_000, tier: "unmetered" }));
      expect(sent()).toHaveLength(2);
      expect(result.current.planRevision).toBe(revision);
      expect(result.current.networkTierRevision).toBe(0);

      rerender({ request: "request-1", cap: 2_000, tier: "metered" });
      await requestFrom(() => result.current.changeQuality("auto", 40));
      expect(
        await requestFrom(() => rerender({ request: "request-1", cap: 2_000, tier: "unmetered" })),
      ).toEqual(["auto", 2_000]);
      expect(result.current.networkTierRevision).toBe(1);
      unmount();
    });

    it("ignores saved cap changes while a return to Auto is pending and then refused", async () => {
      let refuseAuto!: (response: Response) => void;
      const pendingAuto = new Promise<Response>((resolve) => {
        refuseAuto = resolve;
      });
      const replies: Array<() => Response | Promise<Response>> = [];
      const { result, rerender, sent, requestFrom, unmount } = await playCapped(replies);
      await requestFrom(() => result.current.changeQuality("2160p-low", 30));
      const adoptedPlan = result.current.plan;

      replies.push(() => pendingAuto);
      act(() => result.current.changeQuality("auto", 40));
      await waitFor(() => expect(sent()).toHaveLength(3));
      expect(sent()[2]).toEqual(["auto", 2_000]);
      rerender({ request: "request-1", cap: 1_000, tier: "metered" });

      expect(result.current.qualityPreference).toBe("auto");
      expect(result.current.plan).toBe(adoptedPlan);
      expect(result.current.savedCapIgnored).toBe(true);

      await act(async () => refuseAuto(refusal()));
      await waitFor(() => expect(result.current.replanning).toBe(false));
      expect(result.current.qualityPreference).toBe("2160p-low");
      expect(result.current.plan).toBe(adoptedPlan);
      expect(result.current.savedCapIgnored).toBe(true);
      expect(sent()).toHaveLength(3);

      unmount();
    });

    it("keeps the session's cap for offered and buffering step-downs and after a refused pick", async () => {
      const { result, requestFrom, unmount } = await playCapped([refusal]);

      await requestFrom(() => result.current.changeQuality("2160p-low", 30));
      expect(result.current.qualityPreference).toBe("auto");
      expect(await requestFrom(() => result.current.switchAudioTrack(1, 40))).toEqual([
        "auto",
        2_000,
      ]);

      // A Watch Party's lower-quality offer does not lift the saved cap.
      expect(
        await requestFrom(() =>
          result.current.changeQuality("1080p-medium", 50, undefined, undefined, true),
        ),
      ).toEqual(["1080p-medium", 2_000]);
      expect(result.current.savedCapIgnored).toBe(false);

      // Picking the marked row in the menu changes its cap policy.
      expect(await requestFrom(() => result.current.changeQuality("1080p-medium", 55))).toEqual([
        "1080p-medium",
        null,
      ]);
      expect(result.current.savedCapIgnored).toBe(true);

      // Neither does a buffering step-down put it back on a pick.
      expect(
        await requestFrom(() =>
          result.current.changeQuality("720p-low", 70, {
            operation: "quality_change",
            quality_preference: "720p-low",
          }),
        ),
      ).toEqual(["720p-low", null]);

      unmount();
    });
  });

  it("preserves a queued track pick when the network tier changes during an in-flight replan", async () => {
    let resolveFirstReplan!: (response: Response) => void;
    let replanCount = 0;
    const fetchMock = sessionFetch(() => {
      replanCount += 1;
      if (replanCount === 1) {
        return new Promise<Response>((resolve) => {
          resolveFirstReplan = resolve;
        });
      }
      return jsonResponse(
        playable(
          "session-1",
          fixturePlanV3({
            plan_id: `plan:track-tier-${replanCount}`,
            plan_attempt_key: `v3:track-tier-${replanCount}`,
          }),
        ),
      );
    }, fixturePlanV3());
    vi.stubGlobal("fetch", fetchMock);
    const bodiesTo = (suffix: string) =>
      fetchMock.mock.calls
        .filter(([url]) => String(url).endsWith(suffix))
        .map(([, init]) => JSON.parse(String(init?.body)) as Record<string, unknown>);

    const { result, rerender, unmount } = renderHook(
      ({ cap, tier }: { cap: number | null; tier: "unmetered" | "metered" | "low_data" }) =>
        usePlaybackSession(
          "request-1",
          [],
          [],
          7,
          0,
          false,
          "auto",
          cap,
          undefined,
          undefined,
          undefined,
          undefined,
          true,
          "always",
          false,
          tier,
        ),
      {
        wrapper,
        initialProps: {
          cap: 10_000 as number | null,
          tier: "metered" as "unmetered" | "metered" | "low_data",
        },
      },
    );
    await waitFor(() => expect(result.current.plan).not.toBeNull());

    // Start an audio switch, then queue a subtitle switch behind it.
    act(() => result.current.switchAudioTrack(1, 30));
    await waitFor(() => expect(bodiesTo("/playback/session-1/replan")).toHaveLength(1));
    act(() => result.current.changeSubtitleTrack(2, 30));

    // Toggle Data Saver while the first replan is still in flight.
    rerender({ cap: 2_000, tier: "low_data" });

    // Resolving the first replan must dispatch the queued subtitle pick with the new 2 Mbps cap.
    act(() =>
      resolveFirstReplan(
        jsonResponse(
          playable(
            "session-1",
            fixturePlanV3({
              plan_id: "plan:track-tier-1",
              plan_attempt_key: "v3:track-tier-1",
            }),
          ),
        ),
      ),
    );
    await waitFor(() => expect(bodiesTo("/playback/session-1/replan")).toHaveLength(3));
    expect(bodiesTo("/playback/session-1/replan")[1]).toMatchObject({
      operation: "track_change",
      bandwidth_cap_kbps: 2_000,
      selected_tracks: { subtitle: { id: "", index: 2 } },
    });
    expect(bodiesTo("/playback/session-1/replan")[2]).toMatchObject({
      operation: "quality_change",
      bandwidth_cap_kbps: 2_000,
    });

    unmount();
  });

  it("retires the over-cap session when a stricter Data Saver replan is refused", async () => {
    const fetchMock = sessionFetch(
      () =>
        jsonResponse({
          protocol_version: 3,
          server_features: ["playback_plan_v3", "output_change_v1"],
          outcome: "transcoding_disabled",
          playback_plan: null,
          terminal: {
            reason: "transcoding_disabled",
            message: "Transcoding is disabled on this server.",
            retryable: false,
          },
        }),
      fixturePlanV3(),
    );
    vi.stubGlobal("fetch", fetchMock);

    const { result, rerender, unmount } = renderHook(
      ({ cap, tier }: { cap: number | null; tier: "unmetered" | "metered" | "low_data" }) =>
        usePlaybackSession(
          "request-1",
          [],
          [],
          7,
          0,
          false,
          "auto",
          cap,
          undefined,
          undefined,
          undefined,
          undefined,
          true,
          "always",
          false,
          tier,
        ),
      {
        wrapper,
        initialProps: {
          cap: 10_000 as number | null,
          tier: "metered" as "unmetered" | "metered" | "low_data",
        },
      },
    );
    await waitFor(() => expect(result.current.plan).not.toBeNull());

    rerender({ cap: 2_000, tier: "low_data" });
    await waitFor(() => expect(result.current.errorReason).toBe("transcoding_disabled"));
    expect(result.current.plan).toBeNull();
    expect(result.current.streamUrl).toBeNull();

    unmount();
  });
});

describe("usePlaybackSession initial bitmap subtitles", () => {
  it("retries a refused bitmap subtitle start without subtitles", async () => {
    const fallbackPlan = fixturePlanV3({ session_id: "session-2" });
    const startBodies: Array<Record<string, unknown>> = [];
    let replanCount = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/playback/start")) {
        startBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        if (startBodies.length === 1) {
          return jsonResponse({
            protocol_version: 3,
            server_features: ["playback_plan_v3"],
            outcome: "terminal",
            session_id: "session-1",
            terminal: {
              reason: "hdr_transcode_unsupported",
              message: "Enable HDR transcoding to use this subtitle.",
            },
          });
        }
        return jsonResponse(playable("session-2", fallbackPlan), { status: 201 });
      }
      if (url.endsWith("/playback/session-2/replan")) {
        replanCount += 1;
        return jsonResponse(
          playable(
            "session-2",
            fixturePlanV3({
              session_id: "session-2",
              plan_id: `plan:replan-${replanCount}`,
            }),
          ),
        );
      }
      if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
      if (init?.method === "DELETE") return jsonResponse({ outcome: "stopped" });
      throw new Error(`Unexpected request: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const { result, unmount } = renderHook(
      () =>
        usePlaybackSession(
          "request-1",
          [],
          [],
          7,
          0,
          false,
          "auto",
          null,
          undefined,
          null,
          { 7: 0 },
          { 7: 0 },
        ),
      { wrapper },
    );

    await waitFor(() => expect(result.current.plan?.plan_id).toBe(fallbackPlan.plan_id));
    expect(startBodies).toHaveLength(2);
    expect(startBodies[0]).toMatchObject({ subtitle_track_index: 0 });
    expect(startBodies[1]).not.toHaveProperty("subtitle_track_index");
    expect(startBodies[0]?.playback_attempt_id).not.toBe(startBodies[1]?.playback_attempt_id);
    expect(result.current.planRevision).toBe(1);
    expect(result.current.error).toBeNull();
    expect(result.current.initialSubtitleErrorTitle).toBe("This HDR format can't be converted");
    expect(result.current.initialSubtitleError).toContain("dynamic range can't be converted");

    act(() => result.current.changeQuality("1080p", 30));
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:replan-1"));
    expect(result.current.initialSubtitleError).toContain("dynamic range can't be converted");

    act(() => result.current.changeSubtitleTrack(0, 45));
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:replan-2"));
    expect(result.current.initialSubtitleErrorTitle).toBeNull();
    expect(result.current.initialSubtitleError).toBeNull();
    unmount();
  });
});

describe("usePlaybackSession output capability changes", () => {
  /**
   * Serves a playable session-hdr start, answers its replans with `replan`,
   * accepts route events, and records the sessions it stops.
   */
  function hdrFetch(
    replan: (init?: RequestInit) => Response | Promise<Response>,
    stoppedSessions: string[] = [],
    stop: () => Response | Promise<Response> = () => jsonResponse({ outcome: "stopped" }),
    startPlan?: PlanV3,
  ) {
    return vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/playback/start")) {
        return jsonResponse(playable("session-hdr", startPlan, OUTPUT_CHANGE));
      }
      if (url.endsWith("/playback/session-hdr/replan")) return replan(init);
      if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
      if (init?.method === "DELETE") {
        stoppedSessions.push(url);
        return stop();
      }
      throw new Error(`Unexpected request: ${url}`);
    });
  }

  function outputProbe(initialHDR: boolean) {
    let hdr = initialHDR;
    const listeners = new Set<() => void>();
    const query = {
      get matches() {
        return hdr;
      },
      addEventListener: (_: string, listener: () => void) => listeners.add(listener),
      removeEventListener: (_: string, listener: () => void) => listeners.delete(listener),
    };
    vi.stubGlobal("matchMedia", () => query);
    // Decode answers are probed independently of the media query, so move the
    // simulated decoder along with the output this fixture switches between.
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((mime) =>
      hdr && mime === 'video/mp4; codecs="dvh1.08.06"' ? "probably" : "",
    );
    return (nextHDR: boolean) => {
      hdr = nextHDR;
      for (const listener of listeners) listener();
    };
  }

  it("replans an active HDR route with its tracks and paused state after moving to SDR", async () => {
    const setHDR = outputProbe(true);
    const audio = { id: "file:7:audio:1", index: 1 };
    const subtitle = { id: "file:7:subtitle:2", index: 2 };
    const initialPlan = fixturePlanV3({
      session_id: "session-hdr",
      selected_tracks: { audio, subtitle },
    });
    const replanBodies: Array<{
      operation: string;
      position_seconds: number;
      selected_tracks: { audio?: typeof audio; subtitle?: typeof subtitle };
      client_capabilities: { hdr: boolean };
    }> = [];
    let startCount = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/playback/start")) {
        startCount += 1;
        return jsonResponse(playable("session-hdr", initialPlan, OUTPUT_CHANGE));
      }
      if (url.endsWith("/playback/session-hdr/replan")) {
        replanBodies.push(JSON.parse(String(init?.body)) as (typeof replanBodies)[number]);
        return jsonResponse(
          playable(
            "session-hdr",
            fixturePlanV3({
              session_id: "session-hdr",
              plan_id: "plan:outputchanged001",
              plan_attempt_key: "v3:outputchanged001",
              selected_tracks: { audio, subtitle },
            }),
            OUTPUT_CHANGE,
          ),
        );
      }
      if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
      if (init?.method === "DELETE") return jsonResponse({ outcome: "stopped" });
      throw new Error(`Unexpected request: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.sessionId).toBe("session-hdr"));
    act(() => {
      result.current.reportFirstFrame();
      result.current.updatePlaybackState(300, true);
      result.current.updatePlaybackState(321, false);
    });

    act(() => setHDR(false));

    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:outputchanged001"));
    expect(startCount).toBe(1);
    expect(replanBodies).toHaveLength(1);
    expect(replanBodies[0]).toMatchObject({
      operation: "output_change",
      position_seconds: 321,
      selected_tracks: { audio, subtitle },
      client_capabilities: { hdr: false },
    });
    expect(result.current.sessionId).toBe("session-hdr");
    expect(result.current.shouldAutoPlay).toBe(false);
    unmount();
  });

  describe("when the window moves to another display", () => {
    const plan = (overrides: Partial<PlanV3> = {}) => {
      const base = fixturePlanV3({ session_id: "session-hdr" });
      return { ...base, source: { ...base.source, dynamic_range: "sdr" }, ...overrides };
    };

    async function playOnSDRDisplay(
      startPlan: PlanV3,
      answer = (): Response | Promise<Response> =>
        jsonResponse(playable("session-hdr", startPlan, OUTPUT_CHANGE)),
    ) {
      const setHDR = outputProbe(false);
      // The decoders stay the same; only the display changes.
      vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
      const replans: Array<{ operation: string; client_capabilities: { hdr: boolean } }> = [];
      vi.stubGlobal(
        "fetch",
        hdrFetch(
          (init) => {
            replans.push(JSON.parse(String(init?.body)) as (typeof replans)[number]);
            return answer();
          },
          [],
          undefined,
          startPlan,
        ),
      );
      const hook = renderSession();
      await waitFor(() => expect(hook.result.current.sessionId).toBe("session-hdr"));
      const moveTo = async (hdr: boolean) => {
        // The displays also scale the page differently.
        vi.stubGlobal("devicePixelRatio", hdr ? 1.5 : 1);
        act(() => setHDR(hdr));
        await act(async () => {
          await new Promise((resolve) => setTimeout(resolve, 0));
        });
      };
      return { ...hook, moveTo, replans };
    }

    it("keeps an SDR file's stream and sends the new display with the next replan", async () => {
      const { result, unmount, moveTo, replans } = await playOnSDRDisplay(plan());

      await moveTo(true);
      await moveTo(false);
      await moveTo(true);
      expect(replans).toEqual([]);
      expect(result.current.planRevision).toBe(1);

      act(() => result.current.changeQuality("720p", 30));
      await waitFor(() => expect(replans).toHaveLength(1));
      expect(replans[0]).toMatchObject({
        operation: "quality_change",
        client_capabilities: { hdr: true },
      });
      unmount();
    });

    it.each<[string, PlanV3]>([
      ["an HDR file", plan({ source: { ...plan().source, dynamic_range: "hdr10" } })],
      ["an SDR version played instead of the requested file", plan({ requested_media_file_id: 8 })],
    ])("replans %s", async (_, startPlan) => {
      const { unmount, moveTo, replans } = await playOnSDRDisplay(startPlan);

      await moveTo(true);
      await waitFor(() => expect(replans.map((r) => r.operation)).toEqual(["output_change"]));
      unmount();
    });

    it.each<[string, PlanV3, (session: UsePlaybackSessionResult) => void, string[], number]>([
      [
        "replans a quality change",
        plan(),
        (session) => session.changeQuality("720p", 30),
        ["quality_change", "output_change"],
        3,
      ],
      // The server answers a seek with the recipe it already had.
      ["keeps a seek", plan(), (session) => void session.reanchorSeek(30), ["seek_reanchor"], 2],
      [
        "keeps the stream through a subtitle pick",
        plan({ delivery: "original_http" }),
        (session) => session.changeSubtitleTrack(null, 30),
        ["track_change"],
        1,
      ],
    ])(
      "%s made on an SDR file before the new display was probed",
      async (_, startPlan, request, expected, revision) => {
        // Only the HDR10 probe proves this browser's HEVC support, so a report
        // sent while it runs again leaves HEVC out.
        let probing = Promise.resolve();
        Object.defineProperty(navigator, "mediaCapabilities", {
          configurable: true,
          value: { decodingInfo: () => probing.then(() => ({ supported: true, smooth: true })) },
        });
        onTestFinished(() => void Reflect.deleteProperty(navigator, "mediaCapabilities"));
        const { result, unmount, moveTo, replans } = await playOnSDRDisplay(startPlan);
        let finishProbe: (() => void) | undefined;
        probing = new Promise((resolve) => (finishProbe = resolve));

        await moveTo(true);
        act(() => request(result.current));
        await waitFor(() => {
          expect(replans).toHaveLength(1);
          expect(result.current.replanning).toBe(false);
        });
        await act(async () => {
          finishProbe?.();
          await new Promise((resolve) => setTimeout(resolve, 20));
        });

        await waitFor(() => expect(replans.map((r) => r.operation)).toEqual(expected));
        await waitFor(() => expect(result.current.planRevision).toBe(revision));
        unmount();
      },
    );

    it("reopens an HDR original for the new display when only a subtitle pick gets through", async () => {
      const base = plan();
      const hdrPlan = plan({
        delivery: "original_http",
        source: { ...base.source, dynamic_range: "hdr10" },
      });
      let answers = 0;
      const { result, unmount, moveTo, replans } = await playOnSDRDisplay(hdrPlan, () =>
        ++answers === 1
          ? jsonResponse({ error: "temporary failure" }, { status: 503 })
          : jsonResponse(playable("session-hdr", hdrPlan, OUTPUT_CHANGE)),
      );

      await moveTo(true);
      await waitFor(() => expect(result.current.replanning).toBe(false));
      act(() => result.current.changeSubtitleTrack(null, 30));
      await waitFor(() =>
        expect(replans.map((r) => r.operation)).toEqual(["output_change", "track_change"]),
      );
      await waitFor(() => expect(result.current.planRevision).toBe(2));
      unmount();
    });

    it("replans when a replan in flight brings an HDR file", async () => {
      const hdrPlan = plan({ source: { ...plan().source, dynamic_range: "hdr10" } });
      let resolveReplan: ((response: Response) => void) | undefined;
      const { result, unmount, moveTo, replans } = await playOnSDRDisplay(
        plan(),
        () => new Promise<Response>((resolve) => (resolveReplan = resolve)),
      );

      act(() => result.current.changeQuality("720p", 30));
      await waitFor(() => expect(replans).toHaveLength(1));
      await moveTo(true);
      await act(async () => {
        resolveReplan?.(jsonResponse(playable("session-hdr", hdrPlan, OUTPUT_CHANGE)));
      });

      await waitFor(() =>
        expect(replans.map((r) => r.operation)).toEqual(["quality_change", "output_change"]),
      );
      unmount();
    });

    it("replans a stream that failed", async () => {
      const { result, unmount, moveTo, replans } = await playOnSDRDisplay(plan(), () =>
        jsonResponse({
          protocol_version: 3,
          server_features: OUTPUT_CHANGE,
          outcome: "terminal",
          terminal: { reason: "no_playable_route", message: "No route" },
        }),
      );

      act(() => result.current.recoverFromFailure({ classification: "decoder_failure" }, 30));
      await waitFor(() => expect(result.current.error).not.toBeNull());
      await moveTo(true);

      await waitFor(() =>
        expect(replans.map((r) => r.operation)).toEqual(["failure_recovery", "output_change"]),
      );
      unmount();
    });
  });

  it("uses the latest capabilities when an output change queues behind another replan", async () => {
    const setHDR = outputProbe(true);
    let resolveFirstReplan: ((response: Response) => void) | undefined;
    const firstReplanResponse = new Promise<Response>((resolve) => {
      resolveFirstReplan = resolve;
    });
    const replanBodies: Array<{
      operation: string;
      position_seconds: number;
      client_capabilities: { hdr: boolean };
    }> = [];
    const fetchMock = hdrFetch((init) => {
      replanBodies.push(JSON.parse(String(init?.body)) as (typeof replanBodies)[number]);
      if (replanBodies.length === 1) return firstReplanResponse;
      return jsonResponse(
        playable(
          "session-hdr",
          fixturePlanV3({
            session_id: "session-hdr",
            plan_id: "plan:queuedoutput0001",
            plan_attempt_key: "v3:queuedoutput0001",
          }),
          OUTPUT_CHANGE,
        ),
      );
    });
    vi.stubGlobal("fetch", fetchMock);

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.sessionId).toBe("session-hdr"));

    act(() => result.current.refreshSubtitles(120));
    await waitFor(() => expect(replanBodies).toHaveLength(1));
    act(() => setHDR(false));
    act(() => {
      void result.current.reanchorSeek(555);
    });
    expect(replanBodies).toHaveLength(1);

    await act(async () => {
      resolveFirstReplan?.(
        jsonResponse(
          playable(
            "session-hdr",
            fixturePlanV3({
              session_id: "session-hdr",
              plan_id: "plan:trackrefresh0001",
              plan_attempt_key: "v3:trackrefresh0001",
            }),
            OUTPUT_CHANGE,
          ),
        ),
      );
      await firstReplanResponse;
    });

    await waitFor(() => expect(replanBodies).toHaveLength(2));
    expect(replanBodies[1]).toMatchObject({
      operation: "output_change",
      position_seconds: 555,
      client_capabilities: { hdr: false },
    });
    unmount();
  });

  it("keeps the active plan when an output refresh request fails", async () => {
    const setHDR = outputProbe(true);
    const stoppedSessions: string[] = [];
    const fetchMock = hdrFetch(() => {
      return jsonResponse({ error: "temporary failure" }, { status: 503 });
    }, stoppedSessions);
    vi.stubGlobal("fetch", fetchMock);

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.sessionId).toBe("session-hdr"));
    const activePlan = result.current.plan;

    act(() => setHDR(false));

    await waitFor(() => expect(result.current.replanning).toBe(false));
    expect(result.current.plan).toBe(activePlan);
    expect(result.current.sessionId).toBe("session-hdr");
    expect(result.current.error).toBeNull();
    expect(stoppedSessions).toEqual([]);
    unmount();
  });

  it("resumes a queued quality change at a seek made while it waited", async () => {
    let resolveFirstReplan: ((response: Response) => void) | undefined;
    const firstReplanResponse = new Promise<Response>((resolve) => {
      resolveFirstReplan = resolve;
    });
    const replanBodies: Array<{ quality_preference: string; position_seconds: number }> = [];
    const fetchMock = sessionFetch((init) => {
      replanBodies.push(JSON.parse(String(init?.body)) as (typeof replanBodies)[number]);
      if (replanBodies.length === 1) return firstReplanResponse;
      return jsonResponse(playable("session-1"));
    });
    vi.stubGlobal("fetch", fetchMock);

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.sessionId).toBe("session-1"));

    act(() => result.current.changeQuality("720p", 120));
    await waitFor(() => expect(replanBodies).toHaveLength(1));
    act(() => result.current.changeQuality("480p", 121));
    act(() => result.current.reportSeek(30));

    await act(async () => {
      resolveFirstReplan?.(jsonResponse(playable("session-1")));
      await firstReplanResponse;
    });

    await waitFor(() => expect(replanBodies).toHaveLength(2));
    expect(replanBodies[1]).toMatchObject({ quality_preference: "480p", position_seconds: 30 });
    unmount();
  });
});

describe("usePlaybackSession version switches", () => {
  const versionWithAudio = (fileId: number, languages: Array<string | undefined>) =>
    ({
      file_id: fileId,
      audio_tracks: languages.map((language) => ({ language, codec: "aac" })),
    }) as PlayerFileVersion;

  // The server cannot match a saved pick whose track names no language, so it
  // would play the other file's default track.
  it.each([
    { when: "before Play", index: 1 },
    { when: "in the player", index: 0 },
  ])("carries an untagged audio pick made $when to another version and back", async (pick) => {
    const starts: Array<{ file_id: number; audio_track_index?: number }> = [];
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/playback/start")) {
        const body = JSON.parse(String(init?.body)) as (typeof starts)[number];
        starts.push(body);
        // File 99 always plays its first track, whatever was asked for.
        const index = body.file_id === 99 ? 0 : (body.audio_track_index ?? 0);
        return jsonResponse(
          playable(
            `session-${starts.length}`,
            fixturePlanV3({
              session_id: `session-${starts.length}`,
              requested_media_file_id: body.file_id,
              effective_media_file_id: body.file_id,
              selected_tracks: { audio: { id: `file:${body.file_id}:audio:${index}`, index } },
            }),
          ),
          { status: 201 },
        );
      }
      if (url.endsWith("/replan")) return jsonResponse({}, { status: 500 });
      if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
      return jsonResponse({ outcome: "stopped" });
    });
    vi.stubGlobal("fetch", fetchMock);
    const versions = [
      versionWithAudio(7, [undefined, undefined]),
      versionWithAudio(99, [undefined, "und"]),
    ];
    const { result, unmount } = renderHook(
      () =>
        usePlaybackSession("request-1", versions, [], 7, 0, false, "auto", undefined, undefined, 1),
      { wrapper },
    );
    await waitFor(() => expect(result.current.mediaFileId).toBe(7));
    if (pick.index !== 1) act(() => result.current.switchAudioTrack(pick.index, 0));

    act(() => result.current.switchVersion(99, 0));
    await waitFor(() => expect(result.current.mediaFileId).toBe(99));
    act(() => result.current.switchVersion(7, 0));
    await waitFor(() => expect(result.current.mediaFileId).toBe(7));

    expect(starts.map((start) => start.audio_track_index)).toEqual([1, pick.index, pick.index]);
    unmount();
  });

  it("clears and stops the previous session when a replacement start request fails", async () => {
    const startBodies: Array<{ playback_attempt_id: string; start_position?: number }> = [];
    const stoppedSessions: string[] = [];
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/playback/start")) {
        const body = JSON.parse(String(init?.body)) as {
          playback_attempt_id: string;
          start_position?: number;
        };
        startBodies.push(body);
        if (startBodies.length === 2) {
          return jsonResponse(
            { error: "internal_error", message: "replacement failed" },
            { status: 500 },
          );
        }
        return jsonResponse(playable("session-1"), { status: 201 });
      }
      if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
      if (init?.method === "DELETE") {
        stoppedSessions.push(url);
        return jsonResponse({ outcome: "stopped" });
      }
      throw new Error(`Unexpected request: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    // The pre-play pick names track 1 on file 7. File 99 can have its tracks
    // in the opposite order, so the server must resolve the new file's audio.
    const { result, unmount } = renderHook(
      () =>
        usePlaybackSession(
          "request-1",
          [versionWithAudio(7, ["es", "en"]), versionWithAudio(99, ["en", "es"])],
          [],
          7,
          0,
          false,
          "auto",
          undefined,
          undefined,
          1,
        ),
      { wrapper },
    );
    await waitFor(() => expect(result.current.plan).not.toBeNull());

    act(() => result.current.switchVersion(99, 0));
    await waitFor(() => expect(startBodies).toHaveLength(2));
    await waitFor(() => expect(result.current.sessionId).toBeNull());
    const originalStart = startBodies[0];
    const replacementStart = startBodies[1];
    if (!originalStart || !replacementStart) throw new Error("expected two start requests");
    expect(originalStart).toHaveProperty("audio_track_index", 1);
    expect(replacementStart).not.toHaveProperty("audio_track_index");
    expect(replacementStart.start_position).toBe(0);
    expect(replacementStart.playback_attempt_id).not.toBe(originalStart.playback_attempt_id);
    expect(result.current.plan).toBeNull();
    expect(result.current.streamUrl).toBeNull();
    expect(result.current.sessionId).toBeNull();
    expect(result.current.error).toContain("could not start playback");
    expect(stoppedSessions).toEqual(["/api/v2/playback/session-1"]);

    unmount();
  });
});

describe("usePlaybackSession replans", () => {
  it("returns to the original audio track when picked before the first change lands", async () => {
    let release!: () => void;
    const first = new Promise<void>((resolve) => {
      release = resolve;
    });
    const picks: number[] = [];
    vi.stubGlobal(
      "fetch",
      sessionFetch(async (init) => {
        const { selected_tracks } = JSON.parse(String(init?.body)) as {
          selected_tracks: { audio: { index: number } };
        };
        const { index } = selected_tracks.audio;
        picks.push(index);
        if (picks.length === 1) await first;
        const plan = fixturePlanV3({
          plan_id: `plan:audio-${index}`,
          selected_tracks: { audio: { id: `file:7:audio:${index}`, index } },
        });
        return jsonResponse(playable("session-1", plan));
      }),
    );
    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan).not.toBeNull());
    act(() => result.current.switchAudioTrack(1, 30));
    await waitFor(() => expect(picks).toEqual([1]));
    act(() => {
      result.current.switchAudioTrack(0, 31);
      release();
    });
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:audio-0"));
    expect(picks).toEqual([1, 0]);
    expect(result.current.audioTrackIndex).toBe(0);
    unmount();
  });

  it.each([
    ["in flight", false],
    ["queued", true],
  ])("sends an audio pick on a new version while the old version's is %s", async (_, queued) => {
    let startNew!: () => void;
    const newStart = new Promise<void>((resolve) => {
      startNew = resolve;
    });
    let failOld!: () => void;
    const oldReplan = new Promise<void>((resolve) => {
      failOld = resolve;
    });
    const replans: string[] = [];
    let starts = 0;
    const plan = (session: string, file: number, index: number) =>
      fixturePlanV3({
        plan_id: `plan:${session}:audio-${index}`,
        session_id: session,
        requested_media_file_id: file,
        effective_media_file_id: file,
        selected_tracks: { audio: { id: `file:${file}:audio:${index}`, index } },
      });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.endsWith("/playback/start")) {
          starts += 1;
          if (starts === 1) return jsonResponse(playable("session-1", plan("session-1", 7, 0)));
          await newStart;
          return jsonResponse(playable("session-2", plan("session-2", 99, 0)));
        }
        if (url.endsWith("/replan")) {
          const session = url.includes("session-2") ? "session-2" : "session-1";
          replans.push(session);
          if (session === "session-2") {
            return jsonResponse(playable("session-2", plan("session-2", 99, 1)));
          }
          await oldReplan;
          return jsonResponse({ error: "temporary failure" }, { status: 503 });
        }
        if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
        if (init?.method === "DELETE") return jsonResponse({ outcome: "stopped" });
        throw new Error(`Unexpected request: ${url}`);
      }),
    );
    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.sessionId).toBe("session-1"));

    // An open quality change makes the old version's pick wait behind it.
    if (queued) act(() => result.current.changeQuality("720p", 30));
    act(() => result.current.switchVersion(99, 30));
    await waitFor(() => expect(starts).toBe(2));
    act(() => result.current.switchAudioTrack(1, 30));
    await waitFor(() => expect(replans).toEqual(["session-1"]));
    await act(async () => startNew());
    await waitFor(() => expect(result.current.sessionId).toBe("session-2"));

    act(() => {
      result.current.switchAudioTrack(1, 31);
      failOld();
    });
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:session-2:audio-1"));
    expect(replans).toEqual(["session-1", "session-2"]);
    unmount();
  });

  it("coalesces reanchor seeks behind an in-flight replan and keeps the latest position", async () => {
    const initialPlan = fixturePlanV3();
    const firstReplannedPlan = fixturePlanV3({
      plan_id: "plan:1111111111111111",
      plan_attempt_key: "v3:1111111111111111",
    });
    let resolveFirstReplan: ((response: Response) => void) | undefined;
    const firstReplanResponse = new Promise<Response>((resolve) => {
      resolveFirstReplan = resolve;
    });
    const replanBodies: Array<{ operation: string; position_seconds: number }> = [];
    const fetchMock = sessionFetch((init) => {
      replanBodies.push(
        JSON.parse(String(init?.body)) as { operation: string; position_seconds: number },
      );
      if (replanBodies.length === 1) return firstReplanResponse;
      return jsonResponse(
        playable(
          "session-1",
          fixturePlanV3({
            plan_id: "plan:2222222222222222",
            plan_attempt_key: "v3:2222222222222222",
          }),
        ),
      );
    }, initialPlan);
    vi.stubGlobal("fetch", fetchMock);

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan).not.toBeNull());

    act(() => result.current.refreshSubtitles(120));
    await waitFor(() => expect(replanBodies).toHaveLength(1));

    act(() => {
      void result.current.reanchorSeek(300);
      void result.current.reanchorSeek(450);
    });
    expect(replanBodies).toHaveLength(1);

    await act(async () => {
      resolveFirstReplan?.(jsonResponse(playable("session-1", firstReplannedPlan)));
      await firstReplanResponse;
    });

    await waitFor(() => expect(replanBodies).toHaveLength(2));
    expect(
      replanBodies.map(({ operation, position_seconds }) => ({ operation, position_seconds })),
    ).toEqual([
      { operation: "track_change", position_seconds: 120 },
      { operation: "seek_reanchor", position_seconds: 450 },
    ]);

    unmount();
  });

  it("surfaces an error after the failure-recovery cap is exhausted", async () => {
    let replanCount = 0;
    const fetchMock = sessionFetch(() => {
      replanCount += 1;
      return jsonResponse(playable("session-1"));
    });
    vi.stubGlobal("fetch", fetchMock);

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.planRevision).toBe(1));

    for (let attempt = 0; attempt < 8; attempt += 1) {
      act(() => {
        result.current.recoverFromFailure({ classification: "decoder_error" }, 120 + attempt);
      });
      await waitFor(() => expect(result.current.planRevision).toBe(attempt + 2));
    }

    act(() => {
      result.current.recoverFromFailure({ classification: "decoder_error" }, 200);
    });
    await waitFor(() => {
      expect(result.current.errorTitle).toBe("Playback failed");
      expect(result.current.error).toBe("Playback failed after repeated recovery attempts.");
    });
    expect(replanCount).toBe(8);

    unmount();
  });
});

describe("usePlaybackSession server-invalidated plans", () => {
  function invalidationFetchMock(replanBodies: Array<Record<string, unknown>>, replan: unknown) {
    return sessionFetch((init) => {
      replanBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
      return jsonResponse(replan);
    });
  }

  it("recovers off the invalidated plan and excludes its attempt key", async () => {
    const replanBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      "fetch",
      invalidationFetchMock(
        replanBodies,
        playable(
          "session-1",
          fixturePlanV3({
            plan_id: "plan:2222222222222222",
            plan_attempt_key: "v3:2222222222222222",
            delivery: "server_transcode_hls",
          }),
        ),
      ),
    );

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:0123456789abcdef"));

    let outcome: boolean | undefined;
    await act(async () => {
      outcome = await result.current.invalidatePlan(
        "plan:0123456789abcdef",
        "video_copy_unsafe",
        450,
      );
    });

    // The server only pushes the command to a session that promised to handle
    // it, so the promise has to be on the wire for any of this to be reachable.
    const startCall = vi
      .mocked(fetch)
      .mock.calls.find(([url]) => String(url).endsWith("/playback/start"));
    const startBody = JSON.parse(String(startCall?.[1]?.body)) as { client_features: string[] };
    expect(startBody.client_features).toContain("plan_invalidated_v1");

    expect(outcome).toBe(true);
    expect(replanBodies).toHaveLength(1);
    expect(replanBodies[0]).toMatchObject({
      operation: "failure_recovery",
      failed_plan_id: "plan:0123456789abcdef",
      position_seconds: 450,
      // The invalidated route is excluded by key, so the replacement plan
      // cannot be the same copy route the server just disqualified.
      attempted_plan_keys: ["v3:0123456789abcdef"],
      failure: { classification: "video_copy_unsafe" },
    });
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:2222222222222222"));

    unmount();
  });

  /**
   * A start and a replan whose response is held open, so a test can act while
   * the client has a decision in flight — the state the server is always in
   * when it pushes an invalidation: it commits the replacement plan and starts
   * the copy-safety scan behind it before the response is on the wire.
   */
  function gatedReplanFetchMock(
    replanBodies: Array<Record<string, unknown>>,
    replans: unknown[],
    gate: Promise<void>,
  ) {
    return sessionFetch(async (init) => {
      replanBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
      if (replanBodies.length === 1) await gate;
      return jsonResponse(replans.shift());
    });
  }

  // The server commits the replacement plan and starts the scan behind it
  // before the client can read the response, so the invalidation can name a
  // plan this client has not adopted yet. Deciding against the plan on screen
  // would complete the command as a no-op and then let the pending response
  // install the very route the server withdrew.
  it("waits out an in-flight replan and recovers off the plan it adopts", async () => {
    const replanBodies: Array<Record<string, unknown>> = [];
    const gate = deferred<void>();
    vi.stubGlobal(
      "fetch",
      gatedReplanFetchMock(
        replanBodies,
        [
          playable(
            "session-1",
            fixturePlanV3({
              plan_id: "plan:2222222222222222",
              plan_attempt_key: "v3:2222222222222222",
            }),
          ),
          playable(
            "session-1",
            fixturePlanV3({
              plan_id: "plan:3333333333333333",
              plan_attempt_key: "v3:3333333333333333",
              delivery: "server_transcode_hls",
            }),
          ),
        ],
        gate.promise,
      ),
    );

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:0123456789abcdef"));

    act(() => {
      result.current.changeQuality("720p", 100);
    });
    await waitFor(() => expect(replanBodies).toHaveLength(1));

    let invalidation: Promise<boolean> | undefined;
    act(() => {
      invalidation = result.current.invalidatePlan(
        "plan:2222222222222222",
        "video_copy_unsafe",
        100,
      );
    });
    // Nothing may be decided yet: the plan the command names is still in the
    // response the client has not read.
    expect(replanBodies).toHaveLength(1);

    let outcome: boolean | undefined;
    await act(async () => {
      gate.resolve();
      outcome = await invalidation;
    });

    expect(outcome).toBe(true);
    expect(replanBodies).toHaveLength(2);
    expect(replanBodies[1]).toMatchObject({
      operation: "failure_recovery",
      failed_plan_id: "plan:2222222222222222",
      // The plan that was invalidated mid-adoption is the one excluded, not the
      // one that was on screen when the command arrived.
      attempted_plan_keys: ["v3:2222222222222222"],
      failure: { classification: "video_copy_unsafe" },
    });
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:3333333333333333"));

    unmount();
  });

  // The mirror image: the client really did move past the invalidated plan
  // while the command was in flight. Waiting must not turn that into a replan —
  // it would evict a route the server never complained about.
  it("stays a no-op for a plan the in-flight replan replaced", async () => {
    const replanBodies: Array<Record<string, unknown>> = [];
    const gate = deferred<void>();
    vi.stubGlobal(
      "fetch",
      gatedReplanFetchMock(
        replanBodies,
        [
          playable(
            "session-1",
            fixturePlanV3({
              plan_id: "plan:2222222222222222",
              plan_attempt_key: "v3:2222222222222222",
            }),
          ),
        ],
        gate.promise,
      ),
    );

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:0123456789abcdef"));

    act(() => {
      result.current.changeQuality("720p", 100);
    });
    await waitFor(() => expect(replanBodies).toHaveLength(1));

    let invalidation: Promise<boolean> | undefined;
    act(() => {
      invalidation = result.current.invalidatePlan(
        "plan:0123456789abcdef",
        "video_copy_unsafe",
        100,
      );
    });

    let outcome: boolean | undefined;
    await act(async () => {
      gate.resolve();
      outcome = await invalidation;
    });

    // Reported as handled, with no second replan: the invalidated route is gone.
    expect(outcome).toBe(true);
    expect(replanBodies).toHaveLength(1);
    expect(result.current.plan?.plan_id).toBe("plan:2222222222222222");

    unmount();
  });
});

describe("usePlaybackSession mid-stream reconnect", () => {
  type Body = Record<string, unknown>;

  /**
   * Serves the first start, then hands every replan (and any later start) to
   * the test. A reply that throws stands in for a server that cannot be
   * reached: `fetch` rejects with a TypeError.
   */
  function reconnectHarness(options: {
    replan: () => Response | Promise<Response>;
    restart?: (body: Body) => Response | Promise<Response>;
    initialPlan?: ReturnType<typeof fixturePlanV3>;
  }) {
    const startBodies: Body[] = [];
    const replanBodies: Body[] = [];
    const stopped: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.endsWith("/playback/start")) {
          const body = JSON.parse(String(init?.body)) as Body;
          startBodies.push(body);
          if (startBodies.length > 1 && options.restart) return options.restart(body);
          return jsonResponse(playable("session-1", options.initialPlan), { status: 201 });
        }
        if (url.endsWith("/replan")) {
          replanBodies.push(JSON.parse(String(init?.body)) as Body);
          return options.replan();
        }
        if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
        if (init?.method === "DELETE") {
          stopped.push(url);
          return jsonResponse({ outcome: "stopped" });
        }
        throw new Error(`Unexpected request: ${url}`);
      }),
    );
    return { startBodies, replanBodies, stopped };
  }

  const unreachable = (): Response => {
    throw new TypeError("Failed to fetch");
  };

  async function startPlaying(played = true) {
    const rendered = renderSession();
    await waitFor(() => expect(rendered.result.current.planRevision).toBe(1));
    // The stream played: a network failure from here on is a lost connection.
    act(() => rendered.result.current.updatePlaybackState(100, played));
    // RTL's waitFor polls on real timers; from here the test drives time.
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date"] });
    return rendered;
  }

  async function advance(ms: number) {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(ms);
    });
  }

  afterEach(() => {
    vi.useRealTimers();
  });

  it("waits for the server and resumes the same route at the saved position", async () => {
    let serverUp = false;
    const harness = reconnectHarness({
      replan: () =>
        serverUp
          ? jsonResponse(
              playable(
                "session-1",
                fixturePlanV3({
                  plan_id: "plan:1111111111111111",
                  timeline: { ...fixturePlanV3().timeline, player_start_seconds: 120 },
                }),
              ),
            )
          : unreachable(),
    });
    const { result, unmount } = await startPlaying();

    act(() => result.current.recoverConnection(120, true));
    expect(result.current.connectionStatus).toBe("reconnecting");
    // The player pauses while the server is away; the adopted plan must not
    // inherit that pause.
    act(() => result.current.updatePlaybackState(120, false));

    await advance(RECONNECT_BASE_DELAY_MS);
    expect(harness.replanBodies).toHaveLength(1);
    expect(result.current.connectionStatus).toBe("reconnecting");
    expect(result.current.error).toBeNull();
    expect(result.current.planRevision).toBe(1);

    serverUp = true;
    await advance(reconnectDelayMs(1));
    expect(harness.replanBodies).toHaveLength(2);
    expect(result.current.connectionStatus).toBe("connected");
    expect(result.current.planRevision).toBe(2);
    expect(result.current.plan?.plan_id).toBe("plan:1111111111111111");
    expect(result.current.initialPosition).toBe(120);
    expect(result.current.shouldAutoPlay).toBe(true);
    expect(result.current.sessionId).toBe("session-1");

    // The connection failed, not the route: the request keeps it eligible.
    const body = harness.replanBodies[1];
    expect(body?.operation).toBe("track_change");
    expect(body?.position_seconds).toBe(120);
    expect(body?.attempted_plan_keys).toEqual([]);
    expect(body?.failure).toBeUndefined();
    expect(harness.startBodies).toHaveLength(1);
    expect(harness.stopped).toEqual([]);

    // Nothing else is scheduled once playback is back.
    await advance(RECONNECT_MAX_DELAY_MS * 2);
    expect(harness.replanBodies).toHaveLength(2);

    unmount();
  });

  it("reopens a progressive remux on the same route and keeps the routes that failed", async () => {
    const enginePlan = fixturePlanV3({
      delivery: "original_http",
      plan_attempt_key: "v3:engine000000000",
    });
    const remuxPlan = fixturePlanV3({
      plan_id: "plan:2222222222222222",
      delivery: "server_remux_progressive",
      plan_attempt_key: "v3:remux0000000000",
      stream: { ...fixturePlanV3().stream, url: "/stream/session-1/remux?seek=100" },
    });
    const harness = reconnectHarness({
      initialPlan: enginePlan,
      // Recovery moves to the remux; the server answers a reanchor with the
      // same plan, reopened at the position.
      replan: () => jsonResponse(playable("session-1", remuxPlan)),
    });
    const { result, unmount } = await startPlaying();

    act(() =>
      result.current.recoverFromFailure({ classification: "browser_engine_startup_timeout" }, 100),
    );
    await advance(0);
    expect(result.current.plan?.delivery).toBe("server_remux_progressive");

    act(() => result.current.recoverConnection(120, true));
    await advance(RECONNECT_BASE_DELAY_MS);

    // A no-op track_change would replan the route and could return the
    // engine plan that already failed.
    expect(harness.replanBodies[1]?.operation).toBe("seek_reanchor");
    expect(harness.replanBodies[1]?.position_seconds).toBe(120);
    expect(result.current.connectionStatus).toBe("connected");
    expect(result.current.plan?.plan_id).toBe(remuxPlan.plan_id);

    // The reconnect kept the attempt's history: a later recovery still
    // excludes the engine plan.
    act(() => result.current.recoverFromFailure({ classification: "decoder_error" }, 125));
    await advance(0);
    expect(harness.replanBodies[2]?.operation).toBe("failure_recovery");
    expect(harness.replanBodies[2]?.attempted_plan_keys).toEqual([
      "v3:engine000000000",
      "v3:remux0000000000",
    ]);

    unmount();
  });

  describe("a progressive remux that drops again after its reopen", () => {
    // Playback started at 0. The reconnect reopens the remux on the keyframe
    // at 2.002 before the drop at 2.8.
    const remuxPlan = fixturePlanV3({
      plan_id: "plan:3333333333333333",
      delivery: "server_remux_progressive",
      plan_attempt_key: "v3:remux1111111111",
      timeline: { ...fixturePlanV3().timeline, stream_origin_seconds: 0, player_start_seconds: 0 },
    });
    const reopenedPlan = fixturePlanV3({
      plan_id: "plan:5555555555555555",
      delivery: "server_remux_progressive",
      plan_attempt_key: "v3:remux1111111111",
      stream: { ...fixturePlanV3().stream, url: "/stream/session-1/remux?seek=2.8" },
      timeline: {
        ...fixturePlanV3().timeline,
        stream_origin_seconds: 2.002,
        player_start_seconds: 0.798,
      },
    });
    const hlsPlan = fixturePlanV3({
      plan_id: "plan:4444444444444444",
      delivery: "server_remux_hls",
      plan_attempt_key: "v3:hls00000000000",
    });

    async function dropAndReopen(
      secondDropAt: number,
      {
        recovery = () => jsonResponse(playable("session-1", hlsPlan)),
        afterRecovery = () => jsonResponse(playable("session-1", reopenedPlan)),
        restart,
        playing = true,
        played = true,
        beforeDrop,
      }: {
        recovery?: () => Response;
        afterRecovery?: () => Response;
        restart?: () => Response;
        playing?: boolean;
        /** False: the streams showed frames but never played. */
        played?: boolean;
        beforeDrop?: (session: UsePlaybackSessionResult) => void;
      } = {},
    ) {
      const harness = reconnectHarness({
        initialPlan: remuxPlan,
        // A reanchor reopens the remux until a recovery excludes it. That
        // recovery gets `recovery`, and replans after it `afterRecovery`.
        replan: () => {
          const bodies = harness.replanBodies;
          const recoveryAt = bodies.findIndex((body) => body.operation === "failure_recovery");
          if (recoveryAt < 0) return jsonResponse(playable("session-1", reopenedPlan));
          return recoveryAt === bodies.length - 1 ? recovery() : afterRecovery();
        },
        restart,
      });
      const rendered = await startPlaying(played);
      act(() => rendered.result.current.recoverConnection(2.8, played));
      await advance(RECONNECT_BASE_DELAY_MS);
      expect(harness.replanBodies[0]?.operation).toBe("seek_reanchor");
      expect(rendered.result.current.connectionStatus).toBe("connected");

      // The reopened stream plays, and the element is reported paused before
      // the drop: by Chromium, or by the viewer when `playing` is false.
      act(() => {
        rendered.result.current.reportFirstFrame();
        rendered.result.current.updatePlaybackState(2.8, played);
        beforeDrop?.(rendered.result.current);
        rendered.result.current.updatePlaybackState(secondDropAt, false);
      });
      act(() => rendered.result.current.recoverConnection(secondDropAt, playing));
      act(() => rendered.result.current.updatePlaybackState(secondDropAt, false));
      await advance(reconnectDelayMs(1));
      return { harness, ...rendered };
    }

    it("reports the route failed when it drops at the same point", async () => {
      const { harness, result, unmount } = await dropAndReopen(2.8);

      const body = harness.replanBodies[1];
      expect(body?.operation).toBe("failure_recovery");
      expect(body?.position_seconds).toBe(2.8);
      expect(body?.failure).toMatchObject({ classification: FAILURE_PROGRESSIVE_DROP_REPEATED });
      expect(body?.attempted_plan_keys).toEqual(["v3:remux1111111111"]);
      expect(result.current.connectionStatus).toBe("connected");
      expect(result.current.plan?.delivery).toBe("server_remux_hls");
      expect(result.current.shouldAutoPlay).toBe(true);

      unmount();
    });

    it("reopens it again when it played on past the previous drop", async () => {
      const { harness, result, unmount } = await dropAndReopen(9);

      expect(harness.replanBodies[1]?.operation).toBe("seek_reanchor");
      expect(harness.replanBodies[1]?.failure).toBeUndefined();
      expect(result.current.plan?.delivery).toBe("server_remux_progressive");

      unmount();
    });
  });

  it("starts a new session at the saved position when the old one did not survive a restart", async () => {
    const harness = reconnectHarness({
      replan: () =>
        jsonResponse(
          { error: "playback_session_not_found", message: "Playback session not found" },
          { status: 404 },
        ),
      restart: () => jsonResponse(playable("session-2"), { status: 201 }),
    });
    const { result, unmount } = await startPlaying();

    act(() => result.current.recoverConnection(240, false));
    await advance(RECONNECT_BASE_DELAY_MS);

    expect(harness.replanBodies).toHaveLength(1);
    expect(harness.startBodies).toHaveLength(2);
    const restart = harness.startBodies[1];
    expect(restart?.start_position).toBe(240);
    expect(restart?.file_id).toBe(7);
    expect(restart?.audio_track_index).toBe(0);
    expect(restart?.playback_attempt_id).not.toBe(harness.startBodies[0]?.playback_attempt_id);
    expect(result.current.sessionId).toBe("session-2");
    expect(result.current.connectionStatus).toBe("connected");
    // The viewer had paused before the drop, so playback stays paused.
    expect(result.current.shouldAutoPlay).toBe(false);
    expect(harness.stopped).toEqual(["/api/v2/playback/session-1"]);

    unmount();
  });

  // A progress report can find the session gone after the hook adopted another
  // one, or while a version switch that retired it is still starting. Neither
  // may start a reconnect of its own.
  it("ignores a lost session reported for a session already replaced", async () => {
    const harness = reconnectHarness({
      replan: () =>
        jsonResponse(
          { error: "not_found", message: "Playback session not found" },
          { status: 404 },
        ),
    });
    const { result, unmount } = await startPlaying();

    act(() => {
      expect(result.current.recoverConnection(240, false, "replaced-session")).toBe(false);
    });
    await advance(RECONNECT_BASE_DELAY_MS);

    expect(harness.replanBodies).toHaveLength(0);
    expect(harness.startBodies).toHaveLength(1);
    expect(result.current.connectionStatus).toBe("connected");

    unmount();
  });

  it("leaves a lost session to the replan already in flight for it", async () => {
    let answerReplan: (response: Response) => void = () => {};
    const harness = reconnectHarness({
      replan: () =>
        new Promise<Response>((resolve) => {
          answerReplan = resolve;
        }),
    });
    const { result, unmount } = await startPlaying();

    act(() => {
      result.current.changeQuality("720p", 100);
    });
    act(() => {
      expect(result.current.recoverConnection(240, false, result.current.sessionId ?? "")).toBe(
        false,
      );
    });
    await advance(RECONNECT_BASE_DELAY_MS * 4);

    expect(harness.replanBodies).toHaveLength(1);
    expect(harness.startBodies).toHaveLength(1);
    expect(result.current.connectionStatus).toBe("connected");

    answerReplan(
      jsonResponse({ error: "not_found", message: "Playback session not found" }, { status: 404 }),
    );
    unmount();
  });

  it("ends instead of starting a new session when an administrator ended the session", async () => {
    const harness = reconnectHarness({
      replan: () =>
        jsonResponse(
          {
            type: "https://siloserver.org/docs/api/v2/problems/playback_session_ended",
            title: "Playback session ended",
            status: 410,
            detail: "An administrator ended this playback session",
          },
          { status: 410 },
        ),
      restart: () => jsonResponse(playable("session-2"), { status: 201 }),
    });
    const { result, unmount } = await startPlaying();

    act(() => result.current.recoverConnection(240, true));
    await advance(RECONNECT_BASE_DELAY_MS);

    expect(harness.replanBodies).toHaveLength(1);
    expect(harness.startBodies).toHaveLength(1);
    expect(result.current.connectionStatus).toBe("ended");
    expect(result.current.sessionId).toBe("session-1");

    // Nothing retries an ended session.
    await advance(RECONNECT_MAX_DELAY_MS * 2);
    expect(harness.replanBodies).toHaveLength(1);
    expect(harness.startBodies).toHaveLength(1);

    unmount();
  });

  it("starts a new session when the server's installation changed", async () => {
    let restarts = 0;
    const harness = reconnectHarness({
      // A replan always carries the old session's installation, so the
      // server refuses it every time.
      replan: () =>
        jsonResponse(
          { error: "installation_changed", message: "Playback installation changed" },
          { status: 409 },
        ),
      // The first start still used cached capabilities; the start helper
      // drops them on this refusal, so the next start succeeds.
      restart: () => {
        restarts += 1;
        return restarts === 1
          ? jsonResponse(
              { error: "installation_changed", message: "Playback installation changed" },
              { status: 409 },
            )
          : jsonResponse(playable("session-2"), { status: 201 });
      },
    });
    const { result, unmount } = await startPlaying();

    act(() => result.current.recoverConnection(150, true));
    await advance(RECONNECT_BASE_DELAY_MS);
    expect(harness.replanBodies).toHaveLength(1);
    expect(harness.startBodies).toHaveLength(2);
    expect(result.current.connectionStatus).toBe("reconnecting");

    await advance(reconnectDelayMs(1));
    expect(harness.startBodies).toHaveLength(3);
    expect(harness.startBodies[2]?.start_position).toBe(150);
    expect(result.current.sessionId).toBe("session-2");
    expect(result.current.connectionStatus).toBe("connected");

    unmount();
  });

  it("restarts with the subtitle the viewer had on", async () => {
    const harness = reconnectHarness({
      initialPlan: fixturePlanV3({
        selected_tracks: {
          audio: { id: "file:7:audio:1", index: 1 },
          subtitle: { id: "file:7:subtitle:0", index: 0 },
        },
        subtitle: { mode: "render", inventory: [fixtureSubtitleInventoryItemV3()] },
      }),
      replan: () => jsonResponse({ error: "playback_session_not_found" }, { status: 404 }),
      restart: () => jsonResponse(playable("session-2"), { status: 201 }),
    });
    const { result, unmount } = await startPlaying();

    act(() => result.current.recoverConnection(90, true));
    await advance(RECONNECT_BASE_DELAY_MS);

    expect(result.current.sessionId).toBe("session-2");
    expect(harness.startBodies[1]?.subtitle_track_index).toBe(0);
    expect(harness.startBodies[1]?.audio_track_index).toBe(1);

    unmount();
  });

  it("backs off, gives up with a retry, and recovers when the viewer tries again", async () => {
    let serverUp = false;
    const harness = reconnectHarness({
      replan: () => (serverUp ? jsonResponse(playable("session-1")) : unreachable()),
    });
    const { result, unmount } = await startPlaying();

    act(() => result.current.recoverConnection(300, true));
    // Reporting again while a cycle runs does not start a second one.
    act(() => result.current.recoverConnection(310, true));

    let elapsed = 0;
    for (let attempt = 0; attempt < RECONNECT_MAX_ATTEMPTS; attempt += 1) {
      await advance(reconnectDelayMs(attempt) - 1);
      expect(harness.replanBodies).toHaveLength(attempt);
      await advance(1);
      expect(harness.replanBodies).toHaveLength(attempt + 1);
      elapsed += reconnectDelayMs(attempt);
    }
    expect(elapsed).toBeLessThanOrEqual(150_000);
    expect(harness.replanBodies.every((body) => body.position_seconds === 300)).toBe(true);

    expect(result.current.connectionStatus).toBe("lost");
    expect(result.current.connectionErrorTitle).toBe("Connection lost");
    expect(result.current.connectionError).toContain("try again");
    expect(result.current.connectionError).not.toContain("start playback");
    // The stream that played is kept so the viewer can retry from it.
    expect(result.current.plan).not.toBeNull();
    expect(result.current.error).toBeNull();

    await advance(RECONNECT_MAX_DELAY_MS * 4);
    expect(harness.replanBodies).toHaveLength(RECONNECT_MAX_ATTEMPTS);

    serverUp = true;
    act(() => result.current.retryConnection());
    expect(result.current.connectionStatus).toBe("reconnecting");
    await advance(0);
    expect(harness.replanBodies).toHaveLength(RECONNECT_MAX_ATTEMPTS + 1);
    expect(harness.replanBodies.at(-1)?.position_seconds).toBe(300);
    expect(result.current.connectionStatus).toBe("connected");
    expect(result.current.planRevision).toBe(2);

    unmount();
  });

  it("reconnects when recovering a broken stream cannot reach the server", async () => {
    let serverUp = false;
    const harness = reconnectHarness({
      replan: () => (serverUp ? jsonResponse(playable("session-1")) : unreachable()),
    });
    const { result, unmount } = await startPlaying();

    act(() => result.current.recoverFromFailure({ classification: "decoder_error" }, 75));
    await advance(0);
    expect(harness.replanBodies[0]?.operation).toBe("failure_recovery");
    expect(result.current.connectionStatus).toBe("reconnecting");
    expect(result.current.error).toBeNull();

    // Transport failures while reconnecting do not start route recovery.
    act(() => result.current.recoverFromFailure({ classification: "decoder_error" }, 75));
    await advance(0);
    expect(harness.replanBodies).toHaveLength(1);

    serverUp = true;
    await advance(RECONNECT_BASE_DELAY_MS);
    expect(harness.replanBodies[1]?.operation).toBe("track_change");
    expect(harness.replanBodies[1]?.position_seconds).toBe(75);
    expect(result.current.connectionStatus).toBe("connected");

    unmount();
  });
});

async function startSession() {
  const hook = renderHook(() => usePlaybackSession("request-1", [], [], 7, 0, false, "auto"), {
    wrapper,
  });
  await waitFor(() => expect(hook.result.current.planRevision).toBe(1));
  return hook;
}

/** Records every request body, optionally holding the first replan until release. */
function recordingServer({ holdFirstReplan = false, holdSecondStart = false } = {}) {
  const plan = fixturePlanV3({ session_id: "session-1" });
  const decision = (planId: string) =>
    jsonResponse({
      protocol_version: 3,
      server_features: ["playback_plan_v3", "buffering_quality_v1"],
      outcome: "playable",
      session_id: "session-1",
      playback_plan: { ...plan, plan_id: planId, plan_attempt_key: `v3:${planId}` },
    });
  let release: (() => void) | undefined;
  const held = new Promise<Response>((resolve) => {
    release = () => resolve(decision("plan:held0001"));
  });
  let releaseStart: ((refused?: boolean) => void) | undefined;
  const heldStart = new Promise<Response>((resolve) => {
    releaseStart = (refused) =>
      resolve(
        refused
          ? jsonResponse({
              protocol_version: 3,
              server_features: ["playback_plan_v3", "buffering_quality_v1"],
              outcome: "adaptation_unavailable",
              session_id: "session-1",
            })
          : decision("plan:start0002"),
      );
  });
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url.endsWith("/playback/start")) {
      const count = fetchMock.mock.calls.filter(([u]) =>
        String(u).endsWith("/playback/start"),
      ).length;
      return holdSecondStart && count === 2 ? heldStart : decision(plan.plan_id);
    }
    if (url.endsWith("/replan")) {
      const count = fetchMock.mock.calls.filter(([u]) => String(u).endsWith("/replan")).length;
      return holdFirstReplan && count === 1 ? held : decision(`plan:next000${count}`);
    }
    if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
    if (init?.method === "DELETE") return jsonResponse({ outcome: "stopped" });
    throw new Error(`Unexpected request: ${url}`);
  });
  vi.stubGlobal("fetch", fetchMock);
  const bodiesTo = (suffix: string) =>
    fetchMock.mock.calls
      .filter(([url]) => String(url).endsWith(suffix))
      .map(([, init]) => JSON.parse(String(init?.body)) as Record<string, unknown>);
  return {
    bodiesTo,
    release: () => release?.(),
    releaseStart: (refused?: boolean) => releaseStart?.(refused),
  };
}

const lowering = {
  operation: "quality_change",
  quality_preference: "auto",
  bandwidth_estimate_kbps: 44100,
  bandwidth_estimate_source: "observed_rebuffer",
} as const;
const restore = {
  operation: "quality_change",
  quality_preference: "auto",
  learned_limit: "clear",
} as const;

it("refuses a lowering while another replan is in flight, and sends a Restore after it", async () => {
  const server = recordingServer({ holdFirstReplan: true });
  const { result, unmount } = await startSession();
  act(() => result.current.changeSubtitleTrack(null, 120));
  await waitFor(() => expect(server.bodiesTo("/replan")).toHaveLength(1));

  // The lowering is not queued: the controller hears it was never sent.
  const lowered = vi.fn();
  act(() => result.current.changeQuality("auto", 121, lowering, lowered));
  expect(lowered).toHaveBeenCalledWith(undefined, false);

  const restored = vi.fn();
  act(() => result.current.changeQuality("auto", 122, restore, restored));
  await act(async () => server.release());
  await waitFor(() => expect(server.bodiesTo("/replan")).toHaveLength(2));
  expect(server.bodiesTo("/replan")[1]).toMatchObject({
    operation: "quality_change",
    learned_limit: "clear",
  });
  expect(server.bodiesTo("/replan")[1]).not.toHaveProperty("bandwidth_estimate_kbps");
  await waitFor(() => expect(restored).toHaveBeenCalledWith(3));
  unmount();
});

// S3: Auto under any budget may swap in a lower-bitrate sibling version, so a
// file the viewer chose, or a Watch Party's, starts with alternates refused.
it.each([
  {
    name: "a version picked before Play",
    party: false,
    picked: true,
    switchTo: null,
    sent: [false],
  },
  { name: "a version switch", party: false, picked: false, switchTo: 99, sent: [undefined, false] },
])("pins the file of $name", async ({ party, picked, switchTo, sent }) => {
  const server = recordingServer();
  const { result, unmount } = renderHook(
    () =>
      usePlaybackSession(
        "request-1",
        [],
        [],
        7,
        0,
        false,
        "auto",
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        !party,
        "always",
        picked,
      ),
    { wrapper },
  );
  await waitFor(() => expect(result.current.planRevision).toBe(1));
  if (switchTo !== null) act(() => result.current.switchVersion(switchTo, 120));
  await waitFor(() => expect(server.bodiesTo("/playback/start")).toHaveLength(sent.length));
  expect(server.bodiesTo("/playback/start").map((body) => body.allow_alternate_versions)).toEqual(
    sent,
  );
  unmount();
});

describe("usePlaybackSession announced subtitle tracks", () => {
  const stored = (index: number, id: number, language: string) =>
    fixtureSubtitleInventoryItemV3({
      track_id: `file:7:subtitle:${index}`,
      combined_index: index,
      source: "downloaded",
      language,
      label: language,
      stored_subtitle_id: id,
      url: `/stream/session-1/subtitles/${index}.vtt?file_id=7&downloaded_subtitle_id=${id}`,
    });

  // The plan lists stored subtitles 1 (en) and 2 (es) at ordinals 0 and 1.
  // When a stored subtitle is deleted the server's later ordinals shift down,
  // so an announced track can land on an ordinal this plan gives another
  // stored subtitle. Only an append or a re-announcement of the same stored
  // subtitle may be folded in; anything else means the plan is stale.
  it.each([
    { name: "appends a new track", track: stored(2, 3, "fr"), folds: true },
    { name: "replaces a re-announced track", track: stored(1, 2, "es"), folds: true },
    {
      name: "refetches when a different stored track holds the ordinal",
      track: stored(1, 3, "fr"),
      folds: false,
    },
    {
      name: "refetches when the announced track would leave a gap",
      track: stored(3, 3, "fr"),
      folds: false,
    },
  ])("$name", async ({ track, folds }) => {
    const initial = [stored(0, 1, "en"), stored(1, 2, "es")];
    const selected = { id: "file:7:subtitle:1", index: 1 };
    const replanBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      "fetch",
      sessionFetch(
        (init) => {
          replanBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
          return new Promise<Response>(() => {});
        },
        fixturePlanV3({
          subtitle: { mode: "render", inventory: initial },
          selected_tracks: { ...fixturePlanV3().selected_tracks, subtitle: selected },
        }),
      ),
    );
    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan).not.toBeNull());

    act(() => result.current.applySubtitleTrack(track));

    const inventory = result.current.plan?.subtitle.inventory ?? [];
    if (folds) {
      expect(inventory.find((item) => item.combined_index === track.combined_index)).toEqual(track);
      expect(replanBodies).toEqual([]);
    } else {
      expect(inventory).toEqual(initial);
      await waitFor(() => expect(replanBodies).toHaveLength(1));
      // The refetch carries the viewer's subtitle over; the server keeps it
      // on the same stored subtitle.
      expect(replanBodies[0]).toMatchObject({
        operation: "track_change",
        selected_tracks: { subtitle: selected },
      });
    }
    unmount();
  });

  // A conflicting announcement refetches the plan, and the viewer picks from
  // the menu before it lands. The menu still lists en (stored 1) at 0 and es
  // (stored 2) at 1; the refetch shows en deleted, es at 0 and fr (stored 3)
  // at 1. A finished translation is picked at its server ordinal instead, and
  // names its stored subtitle.
  it.each([
    {
      name: "moves a menu pick made during a refetch to its ordinal",
      storedId: undefined,
      want: 0,
    },
    { name: "keeps a pick that names its stored subtitle", storedId: 3, want: 1 },
  ])("$name", async ({ storedId, want }) => {
    const initial = [stored(0, 1, "en"), stored(1, 2, "es")];
    const refreshed = fixturePlanV3({
      plan_id: "plan:refreshedinv0002",
      plan_attempt_key: "v3:refreshedinv0002",
      subtitle: { mode: "render", inventory: [stored(0, 2, "es"), stored(1, 3, "fr")] },
    });
    let resolveRefresh: ((response: Response) => void) | undefined;
    const refreshResponse = new Promise<Response>((resolve) => {
      resolveRefresh = resolve;
    });
    const replanBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      "fetch",
      sessionFetch(
        (init) => {
          replanBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
          return replanBodies.length === 1 ? refreshResponse : new Promise<Response>(() => {});
        },
        fixturePlanV3({ subtitle: { mode: "render", inventory: initial } }),
      ),
    );
    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan).not.toBeNull());

    act(() => result.current.applySubtitleTrack(stored(1, 3, "fr")));
    await waitFor(() => expect(replanBodies).toHaveLength(1));
    act(() => result.current.changeSubtitleTrack(1, 31, storedId));
    await act(async () => {
      resolveRefresh?.(jsonResponse(playable("session-1", refreshed)));
      await refreshResponse;
    });

    await waitFor(() => expect(replanBodies).toHaveLength(2));
    expect(replanBodies[1]).toMatchObject({
      operation: "track_change",
      selected_tracks: { subtitle: { index: want } },
    });
    unmount();
  });
});

describe("usePlaybackSession page unload", () => {
  function pagehide(persisted: boolean) {
    const event = new Event("pagehide");
    Object.defineProperty(event, "persisted", { value: persisted });
    window.dispatchEvent(event);
  }

  it("stops on a real unload but keeps a page entering the back-forward cache", async () => {
    const fetchMock = sessionFetch(() => {
      throw new Error("unexpected replan");
    });
    vi.stubGlobal("fetch", fetchMock);
    const stopCalls = () =>
      fetchMock.mock.calls.filter(([, init]) => init?.method === "DELETE").map(([, init]) => init);

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.sessionId).toBe("session-1"));

    act(() => pagehide(true));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(stopCalls()).toHaveLength(0);

    act(() => pagehide(false));
    await waitFor(() => expect(stopCalls()).toHaveLength(1));
    expect(stopCalls()[0]?.keepalive).toBe(true);
    unmount();
  });
});

describe("usePlaybackSession subtitle changes on the original file", () => {
  const original = (overrides: Partial<PlanV3> = {}) =>
    fixturePlanV3({
      delivery: "original_http",
      stream: {
        url: "/stream/session-1?st=first",
        protocol: "http_progressive",
        container: "mp4",
        mime_type: "video/mp4",
        headers: {},
        header_refresh: "none",
      },
      subtitle: { mode: "off", inventory: [] },
      ...overrides,
    });
  const subtitle = { id: "file:7:subtitle:0", index: 0 };

  // The server answers a subtitle pick on the playing file with a new plan: a
  // newly signed token and a start where the viewer was. A subtitle the player
  // draws keeps the stream the element plays. A stream that failed, while the
  // pick was in flight or before it with its recovery refused, is gone, so the
  // answer replaces it instead.
  it.each([
    { name: "keeps the stream for a subtitle the player draws", failed: "never" },
    { name: "opens a new stream when the playing one failed meanwhile", failed: "meanwhile" },
    { name: "opens a new stream when the playing one failed before", failed: "before" },
  ] as const)("$name", async ({ failed }) => {
    const answer = original({
      plan_id: "plan:next",
      plan_attempt_key: "v3:next",
      stream: { ...original().stream, url: "/stream/session-1?st=second" },
      timeline: { ...original().timeline, source_start_seconds: 45, player_start_seconds: 45 },
      selected_tracks: { ...original().selected_tracks, subtitle },
      subtitle: { mode: "render", inventory: [] },
    });
    let answerPick: ((response: Response) => void) | undefined;
    const replanBodies: Array<{ operation: string }> = [];
    vi.stubGlobal(
      "fetch",
      sessionFetch((init) => {
        const body = JSON.parse(String(init?.body)) as { operation: string };
        replanBodies.push(body);
        if (body.operation === "failure_recovery") {
          if (failed === "meanwhile") return new Promise<Response>(() => {});
          return jsonResponse({
            protocol_version: 3,
            server_features: ["playback_plan_v3"],
            outcome: "terminal",
            terminal: { reason: "transcoding_disabled", message: "Transcoding disabled" },
          });
        }
        return new Promise<Response>((resolve) => {
          answerPick = resolve;
        });
      }, original()),
    );
    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan).not.toBeNull());
    const before = {
      planRevision: result.current.planRevision,
      streamUrl: result.current.streamUrl,
      initialPosition: result.current.initialPosition,
    };

    if (failed === "before") {
      act(() => result.current.recoverFromFailure({ classification: "decoder_error" }, 44));
      await waitFor(() => expect(result.current.error).not.toBeNull());
    }
    act(() => result.current.changeSubtitleTrack(0, 45));
    await waitFor(() => expect(answerPick).toBeDefined());
    if (failed === "meanwhile") {
      act(() => result.current.recoverFromFailure({ classification: "decoder_error" }, 46));
    }
    await act(async () => answerPick?.(jsonResponse(playable("session-1", answer))));

    await waitFor(() => expect(result.current.plan?.plan_id).toBe("plan:next"));
    expect(result.current.plan?.selected_tracks.subtitle).toEqual(subtitle);
    expect(result.current.replanning).toBe(false);
    expect(replanBodies.map(({ operation }) => operation)).toEqual(
      failed === "before" ? ["failure_recovery", "track_change"] : ["track_change"],
    );
    const after = {
      planRevision: result.current.planRevision,
      streamUrl: result.current.streamUrl,
      initialPosition: result.current.initialPosition,
    };
    if (failed === "never") {
      expect(after).toEqual(before);
    } else {
      expect(after.planRevision).toBe(before.planRevision + 1);
      expect(after.streamUrl).toContain("st=second");
    }
    unmount();
  });
});

describe("a tuned TV channel", () => {
  it("starts as a tv play at the channel's position, with client-owned progress, leaving the version to the server", async () => {
    const fetchMock = sessionFetch(() => jsonResponse(playable("session-1")));
    vi.stubGlobal("fetch", fetchMock);
    // The channel moved on between the tune and the start.
    const livePosition = vi.fn(() => 2057.5);

    const { result, unmount } = renderHook(
      () =>
        usePlaybackSession(
          "tv:channel:program:1",
          [],
          [],
          4217,
          0,
          true,
          "auto",
          null,
          undefined,
          null,
          undefined,
          undefined,
          true,
          "always",
          false,
          undefined,
          { livePosition },
        ),
      { wrapper },
    );
    await waitFor(() => expect(result.current.plan).not.toBeNull());

    const startBody = JSON.parse(
      String(
        fetchMock.mock.calls.find(([url]) => String(url).endsWith("/playback/start"))?.[1]?.body,
      ),
    ) as Record<string, unknown>;
    expect(startBody).toMatchObject({
      file_id: 4217,
      origin: "tv",
      progress_persistence: "client",
      start_position: 2057.5,
    });
    expect(startBody).not.toHaveProperty("allow_alternate_versions");

    unmount();
  });

  // What the channel's page needs to choose between "try again shortly" and
  // "wait for the next program".
  it.each([
    [
      "a file that is gone",
      () => jsonResponse({ type: "not_found", detail: "Media file not found." }, { status: 404 }),
      { reason: null, transient: false },
    ],
    [
      "a server error",
      () => jsonResponse({ error: "temporary failure" }, { status: 503 }),
      { reason: null, transient: true },
    ],
    [
      "a source no route can play",
      () =>
        jsonResponse({
          protocol_version: 3,
          server_features: ["playback_plan_v3"],
          outcome: "adaptation_unavailable",
          playback_plan: null,
          terminal: {
            reason: "adaptation_unavailable",
            message: "No playable route.",
            retryable: false,
          },
        }),
      { reason: "adaptation_unavailable", transient: false },
    ],
  ])(
    "says whether a start that failed on %s may pass by itself",
    async (_name, answer, expected) => {
      const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.endsWith("/playback/start")) return answer();
        if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
        if (init?.method === "DELETE") return jsonResponse({ outcome: "stopped" });
        throw new Error(`Unexpected request: ${url}`);
      });
      vi.stubGlobal("fetch", fetchMock);

      const { result, unmount } = renderHook(
        () =>
          usePlaybackSession(
            "tv:channel:program:1",
            [],
            [],
            4217,
            0,
            true,
            "auto",
            null,
            undefined,
            null,
            undefined,
            undefined,
            true,
            "always",
            false,
            undefined,
            { livePosition: () => 120 },
          ),
        { wrapper },
      );
      await waitFor(() => expect(result.current.error).not.toBeNull());

      expect(result.current.plan).toBeNull();
      expect(result.current.errorReason ?? null).toBe(expected.reason);
      expect(result.current.errorTransient).toBe(expected.transient);
      // One start: the page decides when the next one is.
      expect(
        fetchMock.mock.calls.filter(([url]) => String(url).endsWith("/playback/start")),
      ).toHaveLength(1);

      unmount();
    },
  );

  it("starts a lost session again as the same tv play, never as a library one", async () => {
    const startBodies: Record<string, unknown>[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.endsWith("/playback/start")) {
          startBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
          return jsonResponse(playable(`session-${startBodies.length}`), { status: 201 });
        }
        // The server restarted: it no longer has the session.
        if (url.endsWith("/replan")) {
          return jsonResponse({ type: "not_found", detail: "No such session." }, { status: 404 });
        }
        if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
        if (init?.method === "DELETE") return jsonResponse({ outcome: "stopped" });
        throw new Error(`Unexpected request: ${url}`);
      }),
    );
    const { result, unmount } = renderHook(
      () =>
        usePlaybackSession(
          "tv:channel:program:1",
          [],
          [],
          4217,
          0,
          true,
          "auto",
          null,
          undefined,
          null,
          undefined,
          undefined,
          true,
          "always",
          false,
          undefined,
          { livePosition: () => 2057.5 },
        ),
      { wrapper },
    );
    await waitFor(() => expect(result.current.plan).not.toBeNull());
    act(() => result.current.updatePlaybackState(2100, true));

    act(() => result.current.recoverConnection(2100, true));

    await waitFor(() => expect(startBodies).toHaveLength(2), { timeout: 5000 });
    // A renewal that dropped any of these would write a resume point for the
    // library title, or lose the server's preference for a version as long.
    expect(startBodies[1]).toMatchObject({ origin: "tv", progress_persistence: "client" });
    await waitFor(() => expect(result.current.connectionStatus).toBe("connected"));

    unmount();
  });

  it("sends no origin for a library play", async () => {
    const fetchMock = sessionFetch(() => jsonResponse(playable("session-1")));
    vi.stubGlobal("fetch", fetchMock);

    const { result, unmount } = renderSession();
    await waitFor(() => expect(result.current.plan).not.toBeNull());

    const startBody = JSON.parse(
      String(
        fetchMock.mock.calls.find(([url]) => String(url).endsWith("/playback/start"))?.[1]?.body,
      ),
    ) as Record<string, unknown>;
    expect(startBody).not.toHaveProperty("origin");
    expect(startBody).not.toHaveProperty("progress_persistence");

    unmount();
  });
});

it("keeps the prepared room session when the command releases the countdown", async () => {
  const fetch = sessionFetch(() => {
    throw new Error("unexpected replan");
  });
  vi.stubGlobal("fetch", fetch);
  const preparation = { room_id: "room", transition_id: "episode-5" };
  const view = renderHook(
    ({ pending }) =>
      usePlaybackSession(
        "room-5",
        [],
        [],
        7,
        0,
        true,
        "auto",
        undefined,
        undefined,
        undefined,
        undefined,
        undefined,
        false,
        "always",
        false,
        undefined,
        undefined,
        pending ? preparation : undefined,
      ),
    { wrapper, initialProps: { pending: true } },
  );
  await waitFor(() => expect(view.result.current.sessionId).toBe("session-1"));
  view.rerender({ pending: false });
  await act(async () => Promise.resolve());
  const starts = fetch.mock.calls.filter(([url]) => String(url).endsWith("/playback/start"));
  expect(starts).toHaveLength(1);
  expect(JSON.parse(String(starts[0]![1]?.body))).toMatchObject({
    watch_party_preparation: preparation,
    allow_alternate_versions: false,
    start_position: 0,
  });
  view.unmount();
});
