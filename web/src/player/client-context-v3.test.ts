// TODO: this file redefines document, which is not configurable in VM contexts,
// so it runs on the threads pool (THREADS_TESTS in vite.config.ts). Make it VM-
// safe and drop it from that list.

import { afterEach, describe, expect, it, vi } from "vitest";

import {
  buildClientCapabilitiesV3,
  buildDeliveriesV3,
  buildClientPlaybackContextV3,
  detectBandwidthEstimateKbpsV3,
  mayChangeSDRPlan,
  type WebCapabilityProbe,
} from "./client-context-v3";
import { readMeasuredBandwidthKbps } from "./bandwidth-probe";
import { FEATURE_HLS_CLIENT_CACHE_V3, FEATURE_PROGRESSIVE_RANGE_REFUSAL_V3 } from "./protocol-v3";

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("structured HDR capabilities", () => {
  const safariUA =
    "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 Version/26.0 Safari/605.1.15";
  const chromeUA =
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/151.0.0.0 Safari/537.36";
  const probe: WebCapabilityProbe = {
    containers: ["mp4"],
    codecsVideo: ["hevc"],
    progressiveCodecsVideo: ["hevc"],
    codecsAudio: ["eac3"],
    progressiveCodecsAudio: ["eac3"],
    maxResolution: "2160p",
    hdr: true,
    hdrDetails: {
      hdr10: true,
      hdr10_plus: false,
      hlg: false,
      hdr10_max_width: 3840,
      hdr10_max_height: 2160,
      hdr10_max_frame_rate: 24,
      hdr10_max_bitrate_kbps: 80_000,
      dolby_vision_profiles: [8],
      dolby_vision_profile_levels: [{ profile: 8, max_level: 6, bl_compatibility_ids: [1] }],
    },
    hls: true,
    nativeHLS: false,
  };

  it("scopes normalized HDR sample entries to native HLS", () => {
    const deliveries = buildDeliveriesV3({ ...probe, nativeHLS: true }, safariUA);

    expect(deliveries.progressive?.hdr_details?.dolby_vision_profiles).toEqual([]);
    for (const delivery of Object.values(deliveries))
      expect(delivery.features).toContain("explicit_codec_lists_v1");
    expect(deliveries.hls?.hdr_details).toEqual(probe.hdrDetails);
    expect(deliveries.hls?.video_codecs).toContain("hevc");
    expect(deliveries.hls?.features).toContain("native_hls_playback_v1");
    expect(deliveries.original_http?.hdr_details?.hdr10).toBe(false);
    expect(deliveries.original_http?.hdr_details?.dolby_vision_profiles).toEqual([]);
  });

  it("opts only Chromium's media loader in a reopening player into progressive range refusal", () => {
    const uas = {
      chrome: chromeUA,
      edge: `${chromeUA} Edg/151.0.0.0`,
      safari: safariUA,
      chromeOnIOS:
        "Mozilla/5.0 (iPhone; CPU iPhone OS 26_0 like Mac OS X) AppleWebKit/605.1.15 CriOS/151.0.0.0 Mobile/15E148 Safari/604.1",
      firefox: "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:150.0) Gecko/20100101 Firefox/150.0",
    };
    const optedIn = Object.fromEntries(
      Object.entries(uas).map(([name, ua]) => [
        name,
        buildDeliveriesV3(probe, ua, null, {
          reopensProgressiveAtPosition: true,
        }).progressive?.features.includes(FEATURE_PROGRESSIVE_RANGE_REFUSAL_V3),
      ]),
    );

    expect(optedIn).toEqual({
      chrome: true,
      edge: true,
      safari: false,
      chromeOnIOS: false,
      firefox: false,
    });
    // A player without the reopen (audiobooks) would take the refusal as a
    // failed route.
    expect(buildDeliveriesV3(probe, chromeUA).progressive?.features).not.toContain(
      FEATURE_PROGRESSIVE_RANGE_REFUSAL_V3,
    );
  });

  it("offers the HLS cache only when the disk buffer is on and hls.js plays the stream", () => {
    const offered = (ua: string, buffersOnDisk: boolean, nativeHLS = false) =>
      buildDeliveriesV3({ ...probe, nativeHLS }, ua, null, {
        buffersOnDisk,
      }).hls?.features.includes(FEATURE_HLS_CLIENT_CACHE_V3);

    expect(offered(chromeUA, true)).toBe(true);
    expect(offered(chromeUA, false)).toBe(false);
    expect(offered(safariUA, true, true)).toBe(false);
  });

  it("keeps Chromium native-HLS evidence scoped to its hls.js engine", () => {
    const chromiumProbe = {
      ...probe,
      nativeHLS: true,
      codecsVideo: ["h264"],
      progressiveCodecsVideo: ["h264", "hevc"],
    };

    const deliveries = buildDeliveriesV3(chromiumProbe, chromeUA);

    expect(deliveries.progressive?.hdr_details).toEqual(probe.hdrDetails);
    expect(deliveries.hls?.hdr_details?.hdr10).toBe(false);
    expect(deliveries.hls?.hdr_details?.dolby_vision_profiles).toEqual([]);
    expect(deliveries.hls?.video_codecs).toEqual(["h264"]);
  });

  it("keeps media-element-only HEVC evidence out of original and HLS delivery", () => {
    const progressiveOnlyProbe = {
      ...probe,
      codecsVideo: ["h264"],
      progressiveCodecsVideo: ["h264", "hevc"],
    };

    expect(buildClientCapabilitiesV3(progressiveOnlyProbe).codecs_video).toEqual(["h264", "hevc"]);
    const deliveries = buildDeliveriesV3(progressiveOnlyProbe);
    expect(deliveries.original_http?.video_codecs).toEqual(["h264"]);
    expect(deliveries.progressive?.video_codecs).toEqual(["h264", "hevc"]);
    expect(deliveries.hls?.video_codecs).toEqual(["h264"]);
  });
});

describe("browser decode engine capabilities", () => {
  const probe: WebCapabilityProbe = {
    containers: ["mp4", "webm"],
    codecsVideo: ["h264", "av1"],
    progressiveCodecsVideo: ["h264", "av1"],
    codecsAudio: ["aac", "opus"],
    progressiveCodecsAudio: ["aac", "opus"],
    maxResolution: "2160p",
    hdr: false,
    hdrDetails: {
      hdr10: false,
      hdr10_plus: false,
      hlg: false,
      dolby_vision_profiles: [],
      dolby_vision_profile_levels: [],
    },
    hls: true,
    nativeHLS: false,
  };
  const engine = {
    containers: ["mkv", "mp4"],
    videoCodecs: ["h264", "hevc", "av1"],
    audioCodecs: ["aac", "opus", "ac3", "eac3", "dts", "truehd"],
    hdr: true,
    hdrVideoCodecs: ["av1", "hevc"],
  };

  it("widens only original_http and claims track selection and managed range", () => {
    const deliveries = buildDeliveriesV3(probe, "test", engine);
    expect(deliveries.original_http).toMatchObject({
      containers: ["mp4", "webm", "mkv"],
      video_codecs: ["h264", "av1", "hevc"],
      audio_decode_codecs: ["aac", "opus", "ac3", "eac3", "dts", "truehd"],
      validated_claims: [
        "client_selected_audio_track_v1",
        "client_managed_dynamic_range_av1_v1",
        "client_managed_dynamic_range_hevc_v1",
      ],
    });
    expect(deliveries.progressive?.audio_decode_codecs).toEqual(["aac", "opus"]);
    expect(deliveries.progressive?.validated_claims).toEqual([]);
    expect(deliveries.hls?.video_codecs).toEqual(["h264", "av1"]);
  });

  it.each([
    ["Chrome/114.0.0.0 Safari/537.36", false],
    ["Chrome/115.0.0.0 Safari/537.36 Edg/115.0.0.0", true],
    ["Web0S; Linux/SmartTV Chrome/120.0.0.0 Safari/537.36", false],
  ])("claims MP4 default audio only where the browser honors it: %s", (userAgent, claims) => {
    for (const engineCapabilities of [engine, null]) {
      const original = buildDeliveriesV3(probe, userAgent, engineCapabilities).original_http;
      expect(original?.validated_claims.includes("native_mp4_default_audio_v1")).toBe(claims);
    }
  });

  it("restricts managed HDR on a high-range display to a verified graphics output and tested codecs", () => {
    const high = { ...probe, hdr: true, graphicsHDR: true };
    const gpu = { ...engine, hdrOutput: true, hdrVideoCodecs: ["av1"] };
    expect(buildDeliveriesV3(high, "test", gpu).original_http?.validated_claims).toEqual([
      "client_selected_audio_track_v1",
      "client_managed_dynamic_range_av1_v1",
    ]);
    expect(
      buildDeliveriesV3({ ...high, graphicsHDR: false }, "test", gpu).original_http
        ?.validated_claims,
    ).toEqual(["client_selected_audio_track_v1"]);
  });

  it("tells a move between displays from a decoder change for an SDR plan", () => {
    const report = (reported: WebCapabilityProbe, decoder = engine) =>
      JSON.stringify([
        buildClientCapabilitiesV3(reported, decoder),
        buildClientPlaybackContextV3(reported, decoder),
      ]);
    const hdrDisplay = {
      ...probe,
      hdr: true,
      hdrDetails: { ...probe.hdrDetails, hdr10: true },
    };
    expect(mayChangeSDRPlan(report(probe), report(hdrDisplay))).toBe(false);
    expect(
      mayChangeSDRPlan(report(probe), report(probe, { ...engine, videoCodecs: ["h264"] })),
    ).toBe(true);
  });
});

describe("detectBandwidthEstimateKbpsV3", () => {
  const week = 7 * 24 * 60 * 60 * 1000;
  /** A reading this device measured on the named connection type. */
  const keptReading = (kbps: number, network = "unknown") => ({
    readings: [{ kbps, measuredAt: Date.now(), maxAgeMs: week, network }],
    writtenAt: Date.now(),
  });

  // `kept` is what the page has read back, so a row that sends nothing shows
  // the reading was there to send.
  it.each<[string, Record<string, unknown>, unknown, number | undefined, number | undefined]>([
    [
      "prefers the kept speed reading over the downlink hint",
      { downlink: 10 },
      keptReading(180_000),
      180_000,
      180_000,
    ],
    [
      "ignores a cached measurement while Data Saver is on",
      { downlink: 10, saveData: true },
      keptReading(180_000),
      180_000,
      undefined,
    ],
    [
      "ignores a cached measurement on cellular without falling back to the downlink",
      { downlink: 4.5, type: "cellular" },
      keptReading(180_000, "cellular"),
      180_000,
      undefined,
    ],
    [
      "does not send a server's reading kept from before this page read the server",
      { downlink: 10 },
      {
        readings: [{ kbps: 180_000, measuredAt: Date.now(), maxAgeMs: week }],
        writtenAt: Date.now(),
      },
      undefined,
      undefined,
    ],
  ])("%s", (_name, connection, stored, kept, sent) => {
    vi.stubGlobal("navigator", { connection });
    localStorage.setItem("silo-bandwidth-estimate", JSON.stringify(stored));
    try {
      expect(readMeasuredBandwidthKbps()).toBe(kept);
      expect(detectBandwidthEstimateKbpsV3()).toBe(sent);
    } finally {
      localStorage.removeItem("silo-bandwidth-estimate");
    }
  });
});
