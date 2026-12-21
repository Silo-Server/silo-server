import { afterEach, expect, it, vi } from "vitest";
import { supportedVideoConfig } from "./decoderProbe";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

it.each(["reports no support", "throws", "times out"])(
  "keeps a playable HEVC configuration when the hardware query %s",
  async (outcome) => {
    vi.useFakeTimers();
    const config: VideoDecoderConfig = {
      codec: "hvc1.2.4.L150.B0",
      codedWidth: 3840,
      codedHeight: 2160,
      description: new Uint8Array([1, 2]),
    };
    vi.stubGlobal("VideoDecoder", {
      isConfigSupported: async (query: VideoDecoderConfig) => {
        if (query.hardwareAcceleration === "prefer-hardware" && query.codedWidth === 3840) {
          if (outcome === "throws") throw new TypeError("invalid preference");
          if (outcome === "times out") return new Promise(() => {});
          return { supported: false };
        }
        return { supported: true };
      },
    });
    const selected = supportedVideoConfig("hevc", config);
    await vi.advanceTimersByTimeAsync(500);
    expect(await Promise.race([selected, "still waiting"])).toEqual(config);
  },
);
