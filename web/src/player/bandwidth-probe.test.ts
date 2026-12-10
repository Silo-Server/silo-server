import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { queryClient } from "@/lib/query-client";

const v2Mock = vi.fn();
const measureBandwidthMock = vi.fn();

vi.mock("@/api/v2/request", () => ({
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
  mediaElementReleased,
  noteConstrainedPlayback,
  notePlaybackRecovery,
  readMeasuredBandwidthKbps,
  resetBandwidthProbesForTests,
  scheduleBandwidthProbe,
} from "./bandwidth-probe";

describe("bandwidth-probe recovery scheduling", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-10T12:00:00Z"));
    v2Mock.mockReset();
    measureBandwidthMock.mockReset();
    queryClient.clear();
  });

  afterEach(() => {
    resetBandwidthProbesForTests();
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
          learned_limit: null,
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

  it("drops a stale local settled probe when playback recovery headroom outgrows it", async () => {
    v2Mock.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/playback/capabilities") return stubCapabilities();
      if (endpoint === "GET /api/v2/playback/connection") {
        return {
          connection: "remote",
          probe: {
            kbps: 10_000,
            lower_bound: false,
            measured_at: "2026-12-10T11:50:00Z",
            transport: "wifi",
          },
          learned_limit: null,
          retest_after: "2026-12-10T12:20:00Z",
        };
      }
      throw new Error(`unexpected ${endpoint}`);
    });

    scheduleBandwidthProbe(1_000);
    await vi.advanceTimersByTimeAsync(500);
    expect(readMeasuredBandwidthKbps()).toBe(10_000);

    // 3 minutes of clean playback at 40 Mbps headroom outgrows the 10-minute-old 10 Mbps settled probe.
    notePlaybackRecovery(40_000, 180_000);
    expect(readMeasuredBandwidthKbps()).toBeUndefined();
  });
});
