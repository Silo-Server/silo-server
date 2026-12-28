// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { bitrateLimit, liveCapabilities, markHevcFailed } from "./liveHevc";
import { type Browser, browser } from "./liveHevc.test-support";

const CHROME_WINDOWS =
  "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36";
const SAFARI_MAC =
  "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/27.2 Safari/605.1.15";
const SAFARI_IPHONE =
  "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1";
const FIREFOX_MAC =
  "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:162.0) Gecko/20100101 Firefox/162.0";

const ask = (maxBitrateKbps: number | null = null, serverTakes = async () => true) =>
  liveCapabilities("ch-a", serverTakes, async () => maxBitrateKbps);

beforeEach(() => browser());
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("what a browser says it plays when it starts a live channel", () => {
  it("is HEVC up to 4K with both HDR formats, where MediaSource takes it and the decoder keeps up", async () => {
    expect(await ask()).toEqual({
      video_codecs: ["hevc"],
      dynamic_ranges: ["hdr10", "hlg"],
      max_width: 3840,
      max_height: 2160,
    });
  });

  it("is the same in Safari on a Mac", async () => {
    browser({ userAgent: SAFARI_MAC });
    expect(await ask()).toMatchObject({ video_codecs: ["hevc"], max_height: 2160 });
  });

  it("is 1080p for a decoder that keeps up with no more", async () => {
    browser({ decodes: (_type, video) => ({ smooth: video.width <= 1920 }) });
    expect(await ask()).toMatchObject({ max_width: 1920, max_height: 1080 });
  });

  it("names only the HDR formats the browser decodes", async () => {
    browser({
      decodes: (_type, { transferFunction }) => ({ supported: transferFunction !== "hlg" }),
    });
    expect(await ask()).toMatchObject({ video_codecs: ["hevc"], dynamic_ranges: ["hdr10"] });
  });

  it.each<[string, Browser]>([
    ["takes 8 bits only", { takes: (mime) => !mime.includes("hvc1.2") }],
    [
      "decodes 8 bits only",
      { decodes: (_type, v) => ({ supported: !/hvc1\.2/.test(v.contentType) }) },
    ],
    ["decodes in software", { decodes: () => ({ powerEfficient: false }) }],
    [
      "drops pictures of HEVC but not of a small one",
      { decodes: (_type, v) => ({ smooth: v.width < 1000 }) },
    ],
    ["calls no HEVC smooth, not even a small one", { decodes: () => ({ smooth: false }) }],
    [
      "takes HEVC in a file and not in MediaSource",
      { decodes: (type) => ({ supported: type === "file" }) },
    ],
    ["was never tried with live HEVC: Windows", { userAgent: CHROME_WINDOWS, platform: "Win32" }],
    ["is slow to start with live HEVC: Firefox", { userAgent: FIREFOX_MAC }],
    ["was never tried with live HEVC: an iPad", { userAgent: SAFARI_MAC, maxTouchPoints: 5 }],
  ])("is nothing for a browser that %s", async (_name, what) => {
    browser(what);
    expect(await ask()).toEqual({});
  });

  it("goes by the browser's own answers where it plays HLS itself, and names no HDR there", async () => {
    const iPhone = { userAgent: SAFARI_IPHONE, platform: "iPhone", maxTouchPoints: 5, mse: false };
    // It calls no HEVC smooth, not even a small stream.
    browser({ ...iPhone, decodes: (type) => ({ supported: type === "file", smooth: false }) });
    expect(await ask()).toEqual({
      video_codecs: ["hevc"],
      dynamic_ranges: [],
      max_width: 3840,
      max_height: 2160,
    });
  });

  it("passes on the limit the viewer or the connection sets, in bits a second", async () => {
    expect(await ask(4_000)).toMatchObject({ max_bitrate: 4_000_000 });
    expect(await ask(null)).not.toHaveProperty("max_bitrate");
  });

  it("is nothing for a server that does not take it, or that can't be asked", async () => {
    expect(await ask(null, async () => false)).toEqual({});
    // An older server leaves the flag out.
    expect(await ask(null, async () => undefined as unknown as boolean)).toEqual({});
    expect(await ask(null, () => Promise.reject(new Error("offline")))).toEqual({});
  });

  it("does not hold the start up for a browser that never answers", async () => {
    vi.useFakeTimers();
    browser({ decodes: () => new Promise(() => {}) });
    const answer = ask();
    await vi.advanceTimersByTimeAsync(2_000);
    expect(await answer).toEqual({});
  });

  it("waits for the viewer's limit, and leaves HEVC out when it doesn't come", async () => {
    vi.useFakeTimers();
    const limit = bitrateLimit();
    const late = liveCapabilities("ch-a", async () => true, limit.get);
    await vi.advanceTimersByTimeAsync(1_500);
    limit.set(undefined);
    limit.set(2_000);
    expect(await late).toMatchObject({ video_codecs: ["hevc"], max_bitrate: 2_000_000 });
    // The next channel starts with the limit as it is then.
    limit.set(4_000);
    const next = liveCapabilities("ch-a", async () => true, limit.get);
    expect(await next).toMatchObject({ max_bitrate: 4_000_000 });

    limit.set(undefined);
    const never = liveCapabilities("ch-a", async () => true, limit.get);
    await vi.advanceTimersByTimeAsync(2_000);
    expect(await never).toEqual({});
  });

  it("leaves HEVC out for the channel it failed on, and for no other", async () => {
    markHevcFailed("ch-failed");
    const of = (channelId: string) =>
      liveCapabilities(
        channelId,
        async () => true,
        async () => null,
      );
    expect(await of("ch-failed")).toEqual({});
    expect(await of("ch-other")).toHaveProperty("video_codecs");
  });
});
