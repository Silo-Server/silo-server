// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken } from "@/api/client";
import { measureBandwidth } from "./bandwidth-measure";
import { resetBandwidthProbesForTests, scheduleBandwidthProbe } from "./bandwidth-probe";
import { resetPlaybackCapabilitiesV2 } from "./start-v2";

function jsonResponse(body: unknown) {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
}

const capabilitiesBody = {
  installation_id: "7f7d1c6e-3b2f-4b7e-9a3d-2a4c7e1f0b11",
  revision: "r",
  state: "available",
  allowed: true,
  protocol_versions: [3],
  features: ["connection_speed_v1", "buffering_quality_v1"],
  deliveries: ["original_http"],
  bandwidth_probe_url: "/api/v2/playback/bandwidth-probe?media_path=true",
  bandwidth_probe_target_kbps: 50_000,
  bandwidth_probe_automatic: true,
  bandwidth_probe_max_age_seconds: 604_800,
};

function setTabVisibility(state: DocumentVisibilityState) {
  Object.defineProperty(document, "visibilityState", { configurable: true, value: state });
  document.dispatchEvent(new Event("visibilitychange"));
}

describe("bandwidth probe caching and bounded sizing", () => {
  beforeEach(() => {
    setAccessToken("test-token");
    resetBandwidthProbesForTests();
    resetPlaybackCapabilitiesV2();
  });

  afterEach(() => {
    resetBandwidthProbesForTests();
    resetPlaybackCapabilitiesV2();
    Reflect.deleteProperty(document, "visibilityState");
    setAccessToken(null);
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("reuses cached playback capabilities across >60s tab returns and clears cache on stop", async () => {
    vi.useFakeTimers();
    const fetchMock = vi.fn<typeof fetch>(async (input) => {
      const url = String(input);
      if (url.includes("/api/v2/playback/capabilities")) return jsonResponse(capabilitiesBody);
      if (url.includes("/api/v2/playback/connection")) {
        return jsonResponse({
          connection: "regular",
          probe: {
            kbps: 100_000,
            lower_bound: true,
            transport: "ethernet",
            measured_at: new Date(Date.now()).toISOString(),
          },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const stop = scheduleBandwidthProbe(5_000);
    await vi.advanceTimersByTimeAsync(0);
    const capCalls = () =>
      fetchMock.mock.calls.filter(([url]) => String(url).includes("/api/v2/playback/capabilities"))
        .length;
    const connCalls = () =>
      fetchMock.mock.calls.filter(([url]) => String(url).includes("/api/v2/playback/connection"))
        .length;

    expect(capCalls()).toBe(1);
    expect(connCalls()).toBe(1);

    // Hide for 2 minutes (>60s absence) and return: connection refreshes, capabilities hit cache.
    setTabVisibility("hidden");
    await vi.advanceTimersByTimeAsync(120_000);
    setTabVisibility("visible");
    await vi.advanceTimersByTimeAsync(0);

    expect(capCalls()).toBe(1);
    expect(connCalls()).toBe(2);

    // Stopping (sign-out / profile switch) clears the cached capabilities.
    stop();
    const stopAgain = scheduleBandwidthProbe(5_000);
    await vi.advanceTimersByTimeAsync(0);
    expect(capCalls()).toBe(2);
    stopAgain();
  });

  it("bounds quick probe request size to targetKbps and measures a fast complete transfer", async () => {
    let now = 0;
    const requestedUrls: string[] = [];
    const fetchMock = vi.fn<typeof fetch>(async (input) => {
      requestedUrls.push(String(input));
      const sizes = [8_000_000, 7_625_000];
      let index = 0;
      const body = {
        getReader: () => ({
          read: async () => {
            if (index < sizes.length) {
              now = index === 0 ? 10 : 110;
              return { done: false as const, value: { byteLength: sizes[index++]! } };
            }
            now = 135;
            return { done: true as const, value: undefined };
          },
          cancel: async () => {},
        }),
        cancel: async () => {},
      };
      const res = new Response(null, { status: 200 });
      Object.defineProperty(res, "body", { value: body });
      return res;
    });
    vi.stubGlobal("fetch", fetchMock);

    const result = await measureBandwidth(
      new AbortController().signal,
      "quick",
      50_000,
      "/api/v2/playback/bandwidth-probe?media_path=true",
      () => now,
    );

    expect(requestedUrls).toEqual([
      "/api/v2/playback/bandwidth-probe?media_path=true&size=15625000",
    ]);
    expect(result).toEqual({
      kbps: 50_000,
      lower_bound: true,
      bytes: 15_625_000,
      duration_ms: 125,
    });
  });
});
