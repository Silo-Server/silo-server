import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import {
  prewarmCodecDetection,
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
