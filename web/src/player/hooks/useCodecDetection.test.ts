import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { buildClientCapabilitiesV3, buildDeliveriesV3 } from "../client-context-v3";
import {
  prewarmCodecDetection,
  probeWebCapabilities,
  resetCodecDetectionForTests,
  useCodecDetection,
} from "./useCodecDetection";

afterEach(() => {
  cleanup();
  resetCodecDetectionForTests();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

it("does not send an MSE-only E-AC-3 track to the media element by itself", () => {
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
  vi.stubGlobal("MediaSource", {
    isTypeSupported: (s: string) => s.includes("ec-3") || s.includes("avc1"),
  });
  const deliveries = buildDeliveriesV3(probeWebCapabilities(), "Chrome/158");
  expect(deliveries.hls?.audio_decode_codecs).toContain("eac3");
  expect(deliveries.progressive?.audio_decode_codecs).not.toContain("eac3");
  expect(deliveries.original_http?.audio_decode_codecs).not.toContain("eac3");
});

it("sends native HLS codecs outside Safari when hls.js cannot run", () => {
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((type) =>
    /mpegurl|avc1\.64|mp4a/.test(type) || type === "audio/mpeg" ? "probably" : "",
  );
  vi.stubGlobal("MediaSource", undefined);
  const hls = buildDeliveriesV3(probeWebCapabilities(), "CriOS/158 Mobile Safari/604.1").hls;
  expect(hls?.video_codecs).toEqual(["h264"]);
  expect(hls?.audio_decode_codecs).toEqual(["aac"]);
  expect(hls?.features).toContain("native_hls_playback_v1");
  expect(hls?.features).toContain("h264_8bit_only_v1");
});

it("keeps a native-only audio codec out of HLS when hls.js can use ManagedMediaSource", () => {
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((type) =>
    /mpegurl|mp4a/.test(type) ? "probably" : "",
  );
  vi.stubGlobal("MediaSource", undefined);
  vi.stubGlobal("ManagedMediaSource", { isTypeSupported: (type: string) => type.includes("avc1") });
  const hls = buildDeliveriesV3(probeWebCapabilities(), "CriOS/158 Mobile Safari/604.1").hls;
  expect(hls?.video_codecs).toEqual(["h264"]);
  expect(hls?.audio_decode_codecs).toEqual([]);
  expect(hls?.features).not.toContain("native_hls_playback_v1");
});

it("admits High 10 from WebCodecs without granting it to the media element or MSE", () => {
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((type) =>
    type.includes("avc1.64") ? "probably" : "",
  );
  vi.stubGlobal("MediaSource", {
    isTypeSupported: (type: string) => type.includes("avc1") && !type.includes("avc1.6e"),
  });
  const probe = probeWebCapabilities();
  const engine = {
    containers: ["mp4"],
    videoCodecs: ["h264"],
    audioCodecs: ["aac"],
    hdrVideoCodecs: ["h264"],
    hdr: true,
  };
  expect(buildClientCapabilitiesV3(probe, engine).video_decode).toContainEqual(
    expect.objectContaining({ codec: "h264", bit_depths: [8, 10] }),
  );
  const routes = buildDeliveriesV3(probe, "Chrome/158", engine);
  expect(routes.original_http?.features).not.toContain("h264_8bit_only_v1");
  expect(routes.progressive?.features).toContain("h264_8bit_only_v1");
  expect(routes.hls?.features).toContain("h264_8bit_only_v1");
});

it("keeps MSE-only H.264 at the depth its own probe accepts", () => {
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
  vi.stubGlobal("MediaSource", {
    isTypeSupported: (type: string) => type.includes("avc1") && !type.includes("avc1.6e"),
  });
  const probe = probeWebCapabilities();
  expect(buildClientCapabilitiesV3(probe).video_decode ?? []).toContainEqual(
    expect.objectContaining({ codec: "h264", bit_depths: [8] }),
  );
});

it("uses the media element's High 10 answer for native HLS and the MSE answer for hls.js", () => {
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((type) =>
    type.includes("avc1.64") || type.includes("mpegurl") ? "probably" : "",
  );
  vi.stubGlobal("MediaSource", { isTypeSupported: (type: string) => type.includes("avc1") });
  const probe = probeWebCapabilities();
  expect(buildClientCapabilitiesV3(probe).video_decode).toContainEqual(
    expect.objectContaining({ codec: "h264", bit_depths: [8, 10] }),
  );
  const routes = buildDeliveriesV3(probe, "Chrome/158");
  expect(routes.original_http?.features).toContain("h264_8bit_only_v1");
  expect(routes.hls?.features).not.toContain("h264_8bit_only_v1");
  expect(buildDeliveriesV3(probe, "Version/18.0 Safari/605.1.15").hls?.features).toContain(
    "h264_8bit_only_v1",
  );
});

it("keeps HEVC with MP3 eligible for native MP4 only when the container works", () => {
  const play = vi.spyOn(HTMLMediaElement.prototype, "canPlayType");
  play.mockImplementation((type) => (type === "audio/mpeg" ? "probably" : ""));
  expect(probeWebCapabilities().progressiveCodecsAudio).not.toContain("mp3");
  play.mockImplementation((type) => (type === 'video/mp4; codecs="mp3"' ? "probably" : ""));
  expect(probeWebCapabilities().progressiveCodecsAudio).toContain("mp3");
});

const supported = { supported: true, smooth: true, powerEfficient: true, keySystemAccess: null };

it.each([
  [24, undefined],
  [60, 24],
])(
  "starts playback with the proven formats when the %i fps HDR probe hangs",
  async (stalled, ceiling) => {
    vi.useFakeTimers();
    const decodingInfo = ({ video }: MediaDecodingConfiguration) =>
      video?.hdrMetadataType && video.framerate === stalled
        ? new Promise<never>(() => {})
        : Promise.resolve(supported);
    vi.stubGlobal("navigator", { mediaCapabilities: { decodingInfo } });
    const { result } = renderHook(useCodecDetection);
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    expect(result.current.settled).toBe(true);
    expect(result.current.hdrDetails.hdr10).toBe(ceiling !== undefined);
    expect(result.current.hdrDetails.hdr10_max_frame_rate).toBe(ceiling);
  },
);

it("uses an HDR answer that arrives after the deadline for the next player", async () => {
  vi.useFakeTimers();
  // A browser's first decoder query can take seconds while its GPU process starts.
  const decodingInfo = ({ video }: MediaDecodingConfiguration) =>
    video?.hdrMetadataType
      ? new Promise((resolve) => setTimeout(() => resolve(supported), 1_500))
      : Promise.resolve(supported);
  vi.stubGlobal("navigator", { userAgent: "test", mediaCapabilities: { decodingInfo } });
  void prewarmCodecDetection();
  await vi.advanceTimersByTimeAsync(2_000);
  const early = renderHook(useCodecDetection);
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(early.result.current.settled).toBe(true);
  expect(early.result.current.hdrDetails.hdr10_max_frame_rate).toBe(24);
  early.unmount();

  await vi.advanceTimersByTimeAsync(2_000);
  const next = renderHook(useCodecDetection);
  expect(next.result.current.settled).toBe(true);
  expect(next.result.current.hdrDetails.hdr10_max_frame_rate).toBe(60);
});

it("does not let a previous display overwrite the next player's HDR limits", async () => {
  const display = Object.assign(new EventTarget(), { matches: false });
  vi.stubGlobal("matchMedia", () => display);
  let finish!: (answer: MediaCapabilitiesDecodingInfo) => void;
  const slow = new Promise<MediaCapabilitiesDecodingInfo>((resolve) => (finish = resolve));
  const decodingInfo = ({ video }: MediaDecodingConfiguration) =>
    video?.hdrMetadataType && !display.matches ? slow : Promise.resolve(supported);
  vi.stubGlobal("navigator", { mediaCapabilities: { decodingInfo } });
  const first = renderHook(useCodecDetection);
  await act(async () => {
    display.matches = true;
    display.dispatchEvent(new Event("change"));
  });
  expect(first.result.current.hdrDetails.hdr10_max_frame_rate).toBe(60);
  await act(async () => finish({ ...supported, supported: false }));
  first.unmount();
  const next = renderHook(useCodecDetection);
  expect(next.result.current.hdrDetails.hdr10_max_frame_rate).toBe(60);
});

it("checks the output again if the window moved after prewarming and before playback", async () => {
  const display = Object.assign(new EventTarget(), { matches: true });
  vi.stubGlobal("matchMedia", () => display);
  const decodingInfo = ({ video }: MediaDecodingConfiguration) =>
    Promise.resolve({ ...supported, supported: !video?.hdrMetadataType || display.matches });
  vi.stubGlobal("navigator", { userAgent: "test", mediaCapabilities: { decodingInfo } });
  await prewarmCodecDetection();
  display.matches = false;
  const { result } = renderHook(useCodecDetection);
  await act(async () => Promise.resolve());
  expect(result.current.settled).toBe(true);
  expect(result.current.hdrDetails.hdr10).toBe(false);
});

it("does not claim native Firefox HDR on SDR from a positive decode-only answer", async () => {
  vi.stubGlobal("navigator", {
    userAgent: "Mozilla/5.0 (X11; Linux x86_64; rv:160.0) Firefox/160.0",
    mediaCapabilities: { decodingInfo: async () => supported },
  });
  vi.stubGlobal("matchMedia", () => Object.assign(new EventTarget(), { matches: false }));
  await prewarmCodecDetection();
  const { result } = renderHook(useCodecDetection);
  expect(result.current.hdrDetails.hdr10).toBe(false);
});
