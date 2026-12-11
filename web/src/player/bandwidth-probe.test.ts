import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryClient } from "@/lib/query-client";

const v2Mock = vi.fn();
const measureBandwidthMock = vi.fn();

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: (...args: unknown[]) => v2Mock(...args),
}));

vi.mock("./bandwidth-measure", () => ({
  DEFAULT_PROBE_URL: "/api/v2/playback/bandwidth-probe",
  measureBandwidth: (...args: unknown[]) => measureBandwidthMock(...args),
  ProbeRateLimited: class ProbeRateLimited extends Error {
    constructor(public retryAfter: number) {
      super("rate limited");
    }
  },
}));

vi.mock("./stream-url", () => ({
  preconnectToStreamOrigin: vi.fn(),
}));

import { storage } from "@/utils/storage";
import {
  currentConnectionSource,
  mediaElementReleased,
  noteConstrainedPlayback,
  notePlaybackRecovery,
  readMeasuredBandwidthKbps,
  readPlaybackConnection,
  resetBandwidthProbesForTests,
  scheduleBandwidthProbe,
} from "./bandwidth-probe";
import { keepOwnResult, replaceOutgrownSettledProbe } from "./bandwidth-readings";
import { PLAN_SUMMARY_WAIT_MS, reportRouteEventV2 } from "./route-events-v2";

function setVisibilityState(state: DocumentVisibilityState): void {
  Object.defineProperty(document, "visibilityState", {
    configurable: true,
    value: state,
  });
  document.dispatchEvent(new Event("visibilitychange"));
}

function setConnectionType(type: string | undefined): void {
  Object.defineProperty(navigator, "connection", {
    configurable: true,
    value: type === undefined ? undefined : { type },
  });
}

describe("bandwidth-probe recovery scheduling", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-10T12:00:00Z"));
    v2Mock.mockReset();
    measureBandwidthMock.mockReset();
    queryClient.clear();
    setVisibilityState("visible");
    setConnectionType(undefined);
  });

  afterEach(() => {
    resetBandwidthProbesForTests();
    setVisibilityState("visible");
    setConnectionType(undefined);
    vi.useRealTimers();
  });

  function stubCapabilities() {
    return {
      features: ["connection_speed_v1", "connection_recovery_v1"],
      bandwidth_probe_url: "/api/v2/playback/bandwidth-probe",
      bandwidth_probe_target_kbps: 50_000,
      bandwidth_probe_automatic: true,
      bandwidth_probe_max_age_seconds: 604_800,
    };
  }

  // A first-strike learned limit: the only state the server sends retest_after with.
  function firstStrikeLimit(observedAt: string, expiresAt: string) {
    return { kbps: 8_000, observed_at: observedAt, expires_at: expiresAt };
  }

  it("defers automatic re-probing until retest_after and wakes up once the deadline arrives", async () => {
    let connectionCalls = 0;
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        connectionCalls += 1;
        return {
          connection: "remote",
          probe: {
            kbps: 10_000,
            lower_bound: false,
            measured_at: "2026-12-10T11:45:00Z",
            transport: "wifi",
          },
          learned_limit: firstStrikeLimit("2026-12-10T12:05:00Z", "2026-12-10T12:25:00Z"),
          // 15 minutes in the future from 12:00:00Z.
          retest_after: "2026-12-10T12:15:00Z",
        };
      }
      if (endpoint === "POST /api/v2/playback/bandwidth-probe/results") return undefined;
      throw new Error(`unexpected ${endpoint}`);
    });
    measureBandwidthMock.mockResolvedValue({
      kbps: 80_000,
      lower_bound: true,
      bytes: 10_000_000,
      duration_ms: 1_000,
    });

    scheduleBandwidthProbe(1_000);
    // Initial look runs immediately, sees retest_after 15m ahead, and must NOT probe early.
    await vi.advanceTimersByTimeAsync(10_000);
    expect(connectionCalls).toBe(1);
    expect(measureBandwidthMock).not.toHaveBeenCalled();

    // Advance past the 15-minute deadline; wakeup fires, re-reads connection, sees retest_after <= now, and probes.
    await vi.advanceTimersByTimeAsync(15 * 60 * 1000 + 2_000);
    expect(measureBandwidthMock).toHaveBeenCalledTimes(1);
    expect(connectionCalls).toBeGreaterThanOrEqual(2);
  });

  it("schedules the next retest_after wakeup after an automatic probe remains constrained", async () => {
    let probeCount = 0;
    let retestAfter: string | undefined = "2026-12-10T12:15:00Z";
    let limit: ReturnType<typeof firstStrikeLimit> | null = firstStrikeLimit(
      "2026-12-10T12:05:00Z",
      "2026-12-10T12:25:00Z",
    );
    let probeKbps = 10_000;
    let probeLowerBound = false;

    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        return {
          connection: "remote",
          probe: {
            kbps: probeKbps,
            lower_bound: probeLowerBound,
            measured_at: new Date(Date.now() - 5_000).toISOString(),
            transport: "wifi",
          },
          learned_limit: limit,
          ...(retestAfter ? { retest_after: retestAfter } : {}),
        };
      }
      if (endpoint === "POST /api/v2/playback/bandwidth-probe/results") {
        probeCount += 1;
        if (probeCount === 1) {
          // First automatic recovery probe still measured low, and the link stalled
          // again: the server re-observed the limit and set a new retest_after 30m out.
          probeKbps = 12_000;
          probeLowerBound = false;
          limit = firstStrikeLimit(
            new Date(Date.now() + 20 * 60 * 1000).toISOString(),
            new Date(Date.now() + 40 * 60 * 1000).toISOString(),
          );
          retestAfter = new Date(Date.now() + 30 * 60 * 1000).toISOString();
        } else {
          // Second automatic recovery probe succeeded: the server cleared the limit.
          probeKbps = 80_000;
          probeLowerBound = true;
          limit = null;
          retestAfter = undefined;
        }
        return undefined;
      }
      throw new Error(`unexpected ${endpoint}`);
    });
    measureBandwidthMock
      .mockResolvedValueOnce({
        kbps: 12_000,
        lower_bound: false,
        bytes: 1_500_000,
        duration_ms: 1_000,
      })
      .mockResolvedValueOnce({
        kbps: 80_000,
        lower_bound: true,
        bytes: 10_000_000,
        duration_ms: 1_000,
      });

    scheduleBandwidthProbe(1_000);
    // Wait for first retest_after (15m) + testDelayMs (1s).
    await vi.advanceTimersByTimeAsync(15 * 60 * 1000 + 2_000);
    expect(measureBandwidthMock).toHaveBeenCalledTimes(1);

    // Still idle 10 minutes later: must not probe early.
    await vi.advanceTimersByTimeAsync(10 * 60 * 1000);
    expect(measureBandwidthMock).toHaveBeenCalledTimes(1);

    // Advance past the second 30-minute cooldown: second automatic probe runs and recovers.
    await vi.advanceTimersByTimeAsync(20 * 60 * 1000 + 5_000);
    expect(measureBandwidthMock).toHaveBeenCalledTimes(2);

    // Now unconstrained: advancing another hour must not probe again.
    await vi.advanceTimersByTimeAsync(60 * 60 * 1000);
    expect(measureBandwidthMock).toHaveBeenCalledTimes(2);
  });

  it("preserves a pending retest_after wakeup across a brief tab switch", async () => {
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        return {
          connection: "remote",
          probe: {
            kbps: 10_000,
            lower_bound: false,
            measured_at: "2026-12-10T11:45:00Z",
            transport: "wifi",
          },
          learned_limit: firstStrikeLimit("2026-12-10T12:05:00Z", "2026-12-10T12:25:00Z"),
          retest_after: "2026-12-10T12:15:00Z",
        };
      }
      if (endpoint === "POST /api/v2/playback/bandwidth-probe/results") return undefined;
      throw new Error(`unexpected ${endpoint}`);
    });
    measureBandwidthMock.mockResolvedValue({
      kbps: 80_000,
      lower_bound: true,
      bytes: 10_000_000,
      duration_ms: 1_000,
    });

    scheduleBandwidthProbe(1_000);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(measureBandwidthMock).not.toHaveBeenCalled();

    // Hide the tab for 20s (< SHORT_ABSENCE_MS = 60s), then return.
    setVisibilityState("hidden");
    await vi.advanceTimersByTimeAsync(20_000);
    setVisibilityState("visible");

    // Still well before 12:15:00Z: no early probe.
    await vi.advanceTimersByTimeAsync(5 * 60 * 1000);
    expect(measureBandwidthMock).not.toHaveBeenCalled();

    // Advance past 12:15:00Z: rearmed timer fires and probes.
    await vi.advanceTimersByTimeAsync(10 * 60 * 1000 + 2_000);
    expect(measureBandwidthMock).toHaveBeenCalledTimes(1);
  });

  it("runs a recovery look immediately when returning from a brief tab switch after retest_after passed", async () => {
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        return {
          connection: "remote",
          probe: {
            kbps: 10_000,
            lower_bound: false,
            measured_at: "2026-12-10T11:30:20Z",
            transport: "wifi",
          },
          learned_limit: firstStrikeLimit("2026-12-10T11:50:20Z", "2026-12-10T12:10:20Z"),
          // 20 seconds ahead of 12:00:00Z.
          retest_after: "2026-12-10T12:00:20Z",
        };
      }
      if (endpoint === "POST /api/v2/playback/bandwidth-probe/results") return undefined;
      throw new Error(`unexpected ${endpoint}`);
    });
    measureBandwidthMock.mockResolvedValue({
      kbps: 80_000,
      lower_bound: true,
      bytes: 10_000_000,
      duration_ms: 1_000,
    });

    scheduleBandwidthProbe(1_000);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(measureBandwidthMock).not.toHaveBeenCalled();

    // Hide for 30s (< SHORT_ABSENCE_MS), crossing the 12:00:20Z deadline while hidden.
    setVisibilityState("hidden");
    await vi.advanceTimersByTimeAsync(30_000);
    expect(measureBandwidthMock).not.toHaveBeenCalled();

    // Return to foreground: deadline has passed, so look runs immediately and schedules the probe.
    setVisibilityState("visible");
    await vi.advanceTimersByTimeAsync(2_000);
    expect(measureBandwidthMock).toHaveBeenCalledTimes(1);
  });

  it("triggers an idle connection check on playback exit when the connection was constrained", async () => {
    let connectionCalls = 0;
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        connectionCalls += 1;
        return {
          connection: "remote",
          probe: {
            kbps: 80_000,
            lower_bound: true,
            measured_at: "2026-12-10T11:00:00Z",
            transport: "wifi",
          },
          learned_limit: null,
        };
      }
      throw new Error(`unexpected ${endpoint}`);
    });

    scheduleBandwidthProbe(1_000);
    await vi.advanceTimersByTimeAsync(500);
    expect(connectionCalls).toBe(1);

    noteConstrainedPlayback();
    const detachedVideo = document.createElement("video");
    mediaElementReleased(detachedVideo);
    await vi.advanceTimersByTimeAsync(500);
    expect(connectionCalls).toBe(2);
  });

  it("replaces a stale sub-target settled probe with a lower bound at the headroom and adopts later reads as-is", async () => {
    let serverProbe = {
      kbps: 10_000,
      lower_bound: false,
      measured_at: "2026-12-10T11:50:00Z",
      transport: "wifi",
    };
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        return { connection: "remote", probe: serverProbe, learned_limit: null };
      }
      throw new Error(`unexpected ${endpoint}`);
    });
    const keptReadings = () =>
      JSON.parse(storage.get(storage.KEYS.BANDWIDTH_ESTIMATE) ?? "{}").readings;

    scheduleBandwidthProbe(1_000);
    await vi.advanceTimersByTimeAsync(500);
    expect(readMeasuredBandwidthKbps()).toBe(10_000);

    // 3 minutes of clean playback at 40 Mbps outgrow the 10-minute-old 10 Mbps
    // probe: it becomes a 40 Mbps lower bound measured now, never nothing.
    notePlaybackRecovery(40_000, 180_000, currentConnectionSource());
    expect(readMeasuredBandwidthKbps()).toBe(40_000);
    expect(keptReadings()).toEqual([
      expect.objectContaining({ kbps: 40_000, lowerBound: true, measuredAt: Date.now() }),
    ]);

    // A later connection read is the server's word, adopted as it is.
    serverProbe = { ...serverProbe, kbps: 11_000, measured_at: "2026-12-10T11:59:00Z" };
    noteConstrainedPlayback();
    mediaElementReleased(document.createElement("video"));
    await vi.advanceTimersByTimeAsync(200);
    expect(readMeasuredBandwidthKbps()).toBe(11_000);

    // A settled probe at the target already proves the link: it stays.
    serverProbe = { ...serverProbe, kbps: 50_000, measured_at: "2026-12-10T11:50:00Z" };
    noteConstrainedPlayback();
    mediaElementReleased(document.createElement("video"));
    await vi.advanceTimersByTimeAsync(200);
    notePlaybackRecovery(80_000, 180_000, currentConnectionSource());
    expect(keptReadings()).toEqual([expect.objectContaining({ kbps: 50_000, lowerBound: false })]);
  });

  it("reads the connection after the plan summaries in flight, waiting at most a second", async () => {
    const answers: (() => void)[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(
        () =>
          new Promise<Response>((resolve) => {
            answers.push(() => resolve(new Response(null, { status: 202 })));
          }),
      ),
    );
    v2Mock.mockResolvedValue({ connection: "remote", probe: null, learned_limit: null });
    const config = {
      apiBaseUrl: "/api/v2",
      getAccessToken: () => "token",
      getProfileId: () => "profile",
      getDeviceHeaders: () => ({}),
    };
    const summary = {
      protocol_version: 3,
      playback_attempt_id: "attempt-0123456789",
      event: "plan_summary" as const,
      diagnostics: {},
    };
    try {
      void reportRouteEventV2(config, "installation", summary);
      const read = readPlaybackConnection();
      await vi.advanceTimersByTimeAsync(10);
      expect(v2Mock).not.toHaveBeenCalled();
      answers.shift()!();
      await read;
      expect(v2Mock).toHaveBeenCalledWith("GET /api/v2/playback/connection", { signal: undefined });

      // A summary that never answers holds a read back for one second only.
      void reportRouteEventV2(config, "installation", summary);
      const late = readPlaybackConnection();
      await vi.advanceTimersByTimeAsync(PLAN_SUMMARY_WAIT_MS - 10);
      expect(v2Mock).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(10);
      await late;
      expect(v2Mock).toHaveBeenCalledTimes(2);
    } finally {
      for (const answer of answers) answer();
      vi.unstubAllGlobals();
    }
  });

  it("keeps treating the connection as constrained when the server still holds the learned limit after recovery", async () => {
    let connectionCalls = 0;
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        connectionCalls += 1;
        return {
          connection: "remote",
          probe: null,
          // Observed before the clean interval, but past its first strike: the
          // server keeps it, and sends no retest_after.
          learned_limit: {
            kbps: 8_000,
            observed_at: "2026-12-10T11:50:00Z",
            expires_at: "2026-12-10T15:50:00Z",
          },
        };
      }
      throw new Error(`unexpected ${endpoint}`);
    });

    scheduleBandwidthProbe(1_000);
    await vi.advanceTimersByTimeAsync(500);
    expect(connectionCalls).toBe(1);

    notePlaybackRecovery(40_000, 180_000, currentConnectionSource());
    const detachedVideo = document.createElement("video");
    // The first exit read still sees the limit, so the next exit checks again.
    noteConstrainedPlayback();
    mediaElementReleased(detachedVideo);
    await vi.advanceTimersByTimeAsync(200);
    expect(connectionCalls).toBe(2);
    mediaElementReleased(detachedVideo);
    await vi.advanceTimersByTimeAsync(200);
    expect(connectionCalls).toBe(3);
  });

  it("scopes playback recovery invalidation to the source network and connection epoch", async () => {
    // Store own-measured settled probes on two different networks (server without connection_speed_v1).
    const maxAgeMs = 7 * 24 * 60 * 60 * 1000;
    setConnectionType("ethernet");
    keepOwnResult(10_000, maxAgeMs);
    setConnectionType("wifi");
    keepOwnResult(10_000, maxAgeMs);

    // Advance 10 minutes so both probes predate a 3-minute clean window.
    await vi.advanceTimersByTimeAsync(10 * 60 * 1000);

    // Recovery measured on wifi replaces wifi's settled probe, preserving ethernet's probe.
    replaceOutgrownSettledProbe(40_000, 180_000, "wifi", undefined);
    expect(readMeasuredBandwidthKbps()).toBe(40_000);

    setConnectionType("ethernet");
    expect(readMeasuredBandwidthKbps()).toBe(10_000);

    // A stale recovery measured on wifi must not touch ethernet's probe after switching networks.
    replaceOutgrownSettledProbe(80_000, 180_000, "wifi", undefined);
    expect(readMeasuredBandwidthKbps()).toBe(10_000);

    // A ConnectionSource captured before a network change (online event) cannot invalidate the new connection.
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        return {
          connection: "remote",
          probe: {
            kbps: 10_000,
            lower_bound: false,
            measured_at: new Date(Date.now() - 10 * 60 * 1000).toISOString(),
            transport: "ethernet",
          },
          learned_limit: null,
          retest_after: new Date(Date.now() + 20 * 60 * 1000).toISOString(),
        };
      }
      throw new Error(`unexpected ${endpoint}`);
    });
    scheduleBandwidthProbe(1_000);
    await vi.advanceTimersByTimeAsync(500);
    const staleSource = currentConnectionSource();
    window.dispatchEvent(new Event("online"));
    await vi.advanceTimersByTimeAsync(500);
    expect(readMeasuredBandwidthKbps()).toBe(10_000);

    notePlaybackRecovery(40_000, 180_000, staleSource);
    expect(readMeasuredBandwidthKbps()).toBe(10_000);
  });
});
