// @vitest-environment node

import Hls, {
  Fragment,
  type FragmentTracker,
  LevelDetails,
  type MediaFragment,
  PlaylistLevelType,
} from "hls.js";
import { describe, expect, it, onTestFinished, vi } from "vitest";

import { isSafariBrowserV3, resolveHLSEngineV3, transcodeStreamController } from "./hlsEngine";

it("ends a transcode at the last buffered media segment even when the playlist ends with a gap", () => {
  vi.stubGlobal("self", globalThis);
  onTestFinished(() => {
    vi.unstubAllGlobals();
  });
  let tracker!: FragmentTracker;
  let next!: (position: number) => MediaFragment | null;
  const Controller = transcodeStreamController(Hls);
  const details = new LevelDetails("");
  const hls = new Hls({
    streamController: class extends Controller {
      constructor(...args: ConstructorParameters<typeof Controller>) {
        super(...args);
        tracker = args[1];
        next = (position) => this.getNextFragment(position, details);
      }
    },
  });
  onTestFinished(() => hls.destroy());
  details.live = false;
  details.endSN = 1;
  vi.spyOn(hls, "latestLevelDetails", "get").mockReturnValue(details);
  const main = PlaylistLevelType.MAIN;
  const media = new Fragment(main, "") as MediaFragment;
  media.sn = 0;
  media.duration = 2;
  const tail = new Fragment(main, "") as MediaFragment;
  tail.sn = 1;
  tail.start = 2;
  tail.duration = 2;
  tail.endList = true;
  details.fragments = [media, tail];
  const load = (frag: MediaFragment, headers: Record<string, string> = {}) =>
    hls.trigger(Hls.Events.FRAG_LOADED, {
      frag,
      networkDetails: new Response(null, { headers }),
      part: null,
      payload: new ArrayBuffer(0),
    });

  load(media);
  tracker.fragBuffered(media);
  load(tail);
  tracker.addAsGap(tail);
  expect(tracker.isEndListAppended(main)).toBe(false);

  load(tail, { "X-Silo-Last-Segment": "0" });
  tracker.addAsGap(tail);
  expect(tracker.isEndListAppended(main)).toBe(true);

  // A seek outside the buffer removes gaps from the tracker. Loading the
  // known empty tail again can exhaust hls.js's parsing error budget.
  tracker.removeFragment(tail);
  expect(next(2.1)).toBeNull();

  // A seek straight into the tail still needs the last segment with media.
  tracker.addAsGap(tail);
  tracker.removeFragment(media);
  expect(next(2.1)).toBe(media);
  tracker.fragBuffered(media, true);

  // Seeking back can evict the last segment. Receiving it again is
  // insufficient until the browser has appended the media.
  tracker.removeFragment(media);
  expect(next(0)).toBe(media);
  load(media);
  load(tail, { "X-Silo-Last-Segment": "0" });
  expect(tracker.isEndListAppended(main)).toBe(false);
  tracker.fragBuffered(media);
  expect(tracker.isEndListAppended(main)).toBe(true);
});

describe("isSafariBrowserV3", () => {
  it.each(["CriOS/151.0 Mobile/15E148 Safari/604.1", "FxiOS/151.0 Mobile/15E148 Safari/605.1.15"])(
    "does not classify an iOS alternative browser as Safari: %s",
    (userAgent) => expect(isSafariBrowserV3(userAgent)).toBe(false),
  );
});

describe("selectHLSEngineV3", () => {
  it("selects native Safari HLS without loading hls.js", async () => {
    const loadHLSJS = vi.fn(async () => ({ isSupported: () => true }));

    await expect(resolveHLSEngineV3("sdr", true, loadHLSJS, undefined, true)).resolves.toEqual({
      engine: "native",
    });
    expect(loadHLSJS).not.toHaveBeenCalled();
  });

  it("loads hls.js for Chromium HDR even when native HLS is advertised", async () => {
    const hlsjs = { isSupported: () => true };
    const loadHLSJS = vi.fn(async () => hlsjs);

    await expect(
      resolveHLSEngineV3("dolby_vision", true, loadHLSJS, undefined, false),
    ).resolves.toEqual({ engine: "hlsjs", hlsjs });
    expect(loadHLSJS).toHaveBeenCalledOnce();
  });

  it("falls back to native HLS when loading hls.js fails", async () => {
    const loadHLSJS = vi.fn(async () => {
      throw new Error("chunk unavailable");
    });

    await expect(resolveHLSEngineV3("sdr", true, loadHLSJS)).resolves.toEqual({
      engine: "native",
    });
    expect(loadHLSJS).toHaveBeenCalledOnce();
  });
});
