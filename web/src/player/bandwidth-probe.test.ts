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

import {
  currentConnectionSource,
  notePlaybackRecovery,
  readMeasuredBandwidthKbps,
  resetBandwidthProbesForTests,
  scheduleBandwidthProbe,
} from "./bandwidth-probe";
import { keepOwnResult, replaceOutgrownSettledProbe } from "./bandwidth-readings";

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

  it("lets a playback sample raise a quick probe only until that probe expires", async () => {
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        return {
          connection: "local",
          probe: {
            kbps: 50_000,
            lower_bound: true,
            measured_at: "2026-12-03T12:00:01Z",
            transport: "ethernet",
          },
          playback_sample: { kbps: 60_000, measured_at: "2026-12-10T11:59:00Z" },
          learned_limit: null,
        };
      }
      throw new Error(`unexpected ${endpoint}`);
    });

    scheduleBandwidthProbe();
    await vi.advanceTimersByTimeAsync(0);
    expect(readMeasuredBandwidthKbps()).toBe(60_000);
    await vi.advanceTimersByTimeAsync(2_000);
    expect(readMeasuredBandwidthKbps()).toBeUndefined();
  });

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

    // A clean window that ends after the probe expires cannot revive it.
    const later = Date.now() + maxAgeMs;
    replaceOutgrownSettledProbe(40_000, 180_000, "ethernet", undefined, later);
    expect(readMeasuredBandwidthKbps(later)).toBeUndefined();
  });
});
