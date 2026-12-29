// @vitest-environment jsdom
import { cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { LeftPlace } from "@/lib/tv/liveTimeline";

import {
  SRC,
  hls,
  playerWith,
  resetPlayerFakes,
  show,
  stream,
  tick,
} from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

const player = () => hls.instances.at(-1)!;
const playButton = () => screen.queryByRole("button", { name: "Play" });

/**
 * A video element that does what Chrome's does here, as measured: a decoder
 * that stops reports an error and then a pause of the browser's own, and
 * setting it up anew takes the element back to 0, paused. Its events come
 * one after the other, in the order in which they were caused.
 */
function likeChrome(video: HTMLVideoElement) {
  let paused = false;
  let error: { code: number; message: string } | null = null;
  const events: (() => void)[] = [];
  let reporting = false;
  const report = (...caused: (() => void)[]) => {
    events.push(...caused);
    if (reporting) return;
    reporting = true;
    while (events.length > 0) events.shift()!();
    reporting = false;
  };
  Object.defineProperties(video, {
    paused: { configurable: true, get: () => paused },
    error: { configurable: true, get: () => error },
  });
  video.play = vi.fn(async () => {
    if (!paused) return;
    paused = false;
    report(() => fireEvent.play(video));
  });
  video.pause = vi.fn(() => {
    if (paused) return;
    paused = true;
    report(() => fireEvent.pause(video));
  });
  player().onReset = () => {
    error = null;
    paused = true;
    video.currentTime = 0;
  };
  return {
    /** The decoder stops with the picture at `at`. */
    stopAt(at: number, message = "PIPELINE_ERROR_DECODE: Failed to send video packet") {
      video.currentTime = at;
      error = { code: 3, message };
      const played = !paused;
      paused = true;
      report(
        () => fireEvent.error(video),
        () => played && fireEvent.pause(video),
      );
    },
    /** From here on, asking the element to play does nothing. */
    neverPlays() {
      video.play = vi.fn(async () => {});
    },
  };
}

/** A picture that plays at live: the playlist holds 300 to 600, live is at 594. */
async function playing(over: Parameters<typeof show>[0] = {}, segment = 2) {
  vi.useFakeTimers();
  const shown = show(over);
  await tick(10);
  const chrome = likeChrome(shown.video);
  stream(shown.video, 300, 600, 594, segment);
  fireEvent.playing(shown.video);
  await tick();
  shown.onPausedChange.mockClear();
  return { ...shown, ...chrome };
}

/** Nothing is loaded from the picture on, and the browser says so. */
function runDry(video: HTMLVideoElement) {
  Object.defineProperty(video, "readyState", { configurable: true, value: 2 });
  fireEvent.waiting(video);
}

/** Plays on for some seconds, with a new picture each time the clock moves unless `pictures` stands. */
async function playOn(
  video: HTMLVideoElement,
  seconds: number,
  pictures?: number,
  { droppedToo = false } = {},
) {
  const from = video.currentTime;
  for (let played = 0.5; played <= seconds; played += 0.5) {
    const at = from + played;
    stream(video, at - 294, at + 6, at);
    const decoded = Math.round(at * 25);
    const shown = pictures ?? decoded;
    video.getVideoPlaybackQuality = () =>
      (droppedToo
        ? { totalVideoFrames: decoded, droppedVideoFrames: decoded - shown }
        : { totalVideoFrames: shown, droppedVideoFrames: 0 }) as never;
    await tick(500);
  }
}

beforeEach(resetPlayerFakes);
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("the live player when the browser's decoder stops at a damaged picture", () => {
  it("sets the decoder up anew and plays on from there, and never says paused", async () => {
    const { video, stopAt, onPausedChange, onFailed } = await playing();
    stopAt(594);
    expect(player().recovered).toBe(1);
    expect(video.paused).toBe(false);
    expect(video.currentTime).toBe(594);
    await tick();
    expect(playButton()).toBeNull();
    expect(onPausedChange).not.toHaveBeenCalled();
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("goes on after the segment that stops it again, however much later, and from a new place as it is", async () => {
    const { video, stopAt } = await playing();
    stopAt(559.8);
    await tick(28_000);
    stopAt(559.9);
    // Damaged from 560 to 562.
    expect(video.currentTime).toBeCloseTo(562.1);
    stopAt(580);
    expect(video.currentTime).toBe(580);
    expect(video.paused).toBe(false);
  });

  it("forgets the place when the server sets the stream up anew, which counts from elsewhere", async () => {
    const { video, stopAt } = await playing({}, 6);
    stopAt(557.75);
    player().emit("error", {
      fatal: false,
      type: "networkError",
      details: "levelLoadError",
      response: { code: 410 },
    });
    player().onReset();
    stream(video, 300, 600, 594);
    stopAt(560.5);
    expect(video.currentTime).toBe(560.5);
  });

  it("hands the channel to the session after five tries within a minute", async () => {
    const { stopAt, onFailed, onPausedChange } = await playing();
    for (let i = 0; i < 5; i++) stopAt(400 + 20 * i);
    expect(onFailed).not.toHaveBeenCalled();
    stopAt(500);
    expect(player().recovered).toBe(5);
    expect(onFailed).toHaveBeenCalledTimes(1);
    // A session told that the viewer paused would let the picture rest.
    expect(onPausedChange).not.toHaveBeenCalled();
  });

  it("tries again for a channel that had its last stops more than a minute ago", async () => {
    const { video, stopAt, onFailed } = await playing();
    for (let i = 0; i < 5; i++) stopAt(594);
    for (let played = 0.5; played <= 61; played += 0.5) {
      stream(video, 300 + played, 600 + played, 594 + played);
      await tick(500);
    }
    stopAt(655);
    expect(onFailed).not.toHaveBeenCalled();
    expect(video.paused).toBe(false);
  });

  it("leaves a picture paused that the viewer had paused before", async () => {
    const { video, stopAt } = await playing();
    fireEvent.click(playButton() ?? screen.getByRole("button", { name: "Pause" }));
    stopAt(594);
    await tick();
    expect(player().recovered).toBe(1);
    expect(video.paused).toBe(true);
    expect(video.currentTime).toBe(594);
    expect(playButton()).not.toBeNull();
  });

  it("stays paused when the viewer pauses while the picture is brought back", async () => {
    const { video, stopAt, onPausedChange } = await playing();
    stopAt(594);
    fireEvent.keyDown(document.body, { key: "k" });
    expect(onPausedChange).toHaveBeenLastCalledWith(true);
    // The same place stops the decoder again, as it does on the first try.
    stopAt(594);
    await tick();
    expect(video.paused).toBe(true);
    expect(playButton()).not.toBeNull();
  });

  it("keeps a viewer who had gone back where they were, with no word about it", async () => {
    const { toast } = await import("sonner");
    const { video, stopAt } = await playing();
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    const behind = video.currentTime;
    expect(behind).toBeLessThan(590);
    stopAt(behind);
    await tick();
    expect(video.paused).toBe(false);
    expect(video.currentTime).toBe(behind);
    expect(screen.queryByRole("button", { name: /go to live/i })).not.toBeNull();
    expect(toast).not.toHaveBeenCalled();
  });

  it("starts the channel again after 45 seconds without a picture, when the browser never plays on", async () => {
    const { stopAt, neverPlays, onFailed } = await playing();
    neverPlays();
    stopAt(594);
    await tick(44_000);
    expect(onFailed).not.toHaveBeenCalled();
    await tick(2_000);
    expect(onFailed).toHaveBeenCalledTimes(1);
  });

  it("plays on too when hls.js has set the decoder up anew by itself", async () => {
    const { video, onPausedChange } = await playing();
    video.currentTime = 580;
    player().startPosition = 580;
    player().onReset();
    player().emit("error", {
      fatal: false,
      type: "mediaError",
      details: "mediaSourceRequiresReset",
    });
    expect(player().recovered).toBe(0);
    expect(video.paused).toBe(false);
    expect(video.currentTime).toBe(580);
    expect(onPausedChange).not.toHaveBeenCalled();
  });
});

describe("the live player with the source's own HEVC", () => {
  it("goes on past the place at once, and says after the next stop that the browser can't show it", async () => {
    const { video, stopAt, onFailed } = await playing({ hevc: true });
    stopAt(560);
    expect(player().recovered).toBe(1);
    expect(video.currentTime).toBeCloseTo(562.1);
    expect(video.paused).toBe(false);
    expect(onFailed).not.toHaveBeenCalled();
    await playOn(video, 20);
    stopAt(590);
    expect(player().recovered).toBe(1);
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });

  it.each([
    // The decoder works ahead: it stops a little before the damaged segment.
    [2, 555.85, 558.1],
    [4, 555.85, 560.1],
    [6, 557.75, 564.1],
    // Or in the middle of it, when only its end is damaged.
    [6, 560.5, 564.1],
  ])("goes on after a damaged segment of %i s that stops it at %d", async (segment, at, after) => {
    const { video, stopAt, onFailed } = await playing({ hevc: true }, segment);
    stopAt(at);
    expect(video.currentTime).toBeCloseTo(after);
    // Not loaded from the damaged segment on, which the browser would decode first.
    expect(player().loadedFrom).toEqual([video.currentTime]);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("waits for the next segment when the damaged one is the newest, whatever length it has", async () => {
    const { video, stopAt, onFailed } = await playing({ hevc: true }, 6);
    stopAt(593.8);
    expect(player().recovered).toBe(0);
    // What is loaded now would go to a decoder that is gone.
    expect(player().loading).toBe(false);
    stream(video, 300, 600, undefined, 6);
    await tick(4_000);
    expect(player().recovered).toBe(0);
    expect(screen.getByText("Reconnecting to the channel")).toBeVisible();
    stream(video, 306, 606, undefined, 6);
    expect(player().recovered).toBe(1);
    expect(player().loading).toBe(true);
    expect(video.currentTime).toBeCloseTo(600.1);
    fireEvent.playing(video);
    await tick();
    expect(video.paused).toBe(false);
    expect(screen.queryByText("Reconnecting to the channel")).toBeNull();
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("counts no stall of the channel's while it waits for the next segment", async () => {
    const onStalled = vi.fn();
    const { video, stopAt } = await playing({ hevc: true, onStalled }, 6);
    stopAt(593.8);
    runDry(video);
    await tick(4_000);
    expect(onStalled).not.toHaveBeenCalled();
    expect(video.playbackRate).not.toBe(0);
  });

  it("does not take a channel that ran dry for a decoder that shows nothing", async () => {
    const { video, onFailed } = await playing({ hevc: true });
    video.getVideoPlaybackQuality = () =>
      ({ totalVideoFrames: 100, droppedVideoFrames: 0 }) as never;
    runDry(video);
    // The clock can creep on a little while nothing plays.
    for (let i = 1; i <= 24; i++) {
      video.currentTime = 594 + i / 1_000;
      await tick(500);
    }
    expect(player().recovered).toBe(0);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("does not set the decoder up twice when hls.js has done it during the wait", async () => {
    const { video, stopAt } = await playing({ hevc: true }, 6);
    stopAt(593.8);
    player().onReset();
    player().emit("error", {
      fatal: false,
      type: "mediaError",
      details: "mediaSourceRequiresReset",
    });
    stream(video, 306, 606, undefined, 6);
    expect(player().recovered).toBe(0);
    expect(video.currentTime).toBeCloseTo(600.1);
    expect(player().loading).toBe(true);
  });

  it("leaves it to a new player when hls.js stops reading the playlist meanwhile", async () => {
    const { stopAt, onFailed } = await playing({ hevc: true }, 6);
    stopAt(593.8);
    player().emit("error", { fatal: true, type: "mediaError", details: "bufferAppendError" });
    // Not the picture's failure: the channel stays with HEVC.
    expect(onFailed).toHaveBeenCalledExactlyOnceWith(undefined);
  });

  it("does not wait on when the server sets the stream up anew meanwhile", async () => {
    const { video, stopAt, onFailed } = await playing({ hevc: true }, 6);
    stopAt(593.8);
    player().emit("error", {
      fatal: false,
      type: "networkError",
      details: "levelLoadError",
      response: { code: 410 },
    });
    expect(player().loads).toBe(2);
    // hls.js sets the decoder up with it, and the new stream counts from elsewhere.
    player().onReset();
    stream(video, 0, 700, undefined, 6);
    expect(player().recovered).toBe(0);
    expect(player().loadedFrom).toEqual([]);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("does what the viewer asks for while it waits for the next segment", async () => {
    const { video, stopAt, onPausedChange } = await playing({ hevc: true }, 6);
    stopAt(593.8);
    fireEvent.keyDown(document.body, { key: "k" });
    expect(onPausedChange).toHaveBeenLastCalledWith(true);
    expect(playButton()).not.toBeNull();
    fireEvent.keyDown(document.body, { key: "k" });
    expect(onPausedChange).toHaveBeenLastCalledWith(false);
    fireEvent.keyDown(document.body, { key: "k" });
    // Back before the damaged place: the picture is set up there.
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    const chosen = video.currentTime;
    expect(chosen).toBeLessThan(590);
    stream(video, 306, 606, undefined, 6);
    await tick();
    expect(video.currentTime).toBe(chosen);
    expect(video.paused).toBe(true);
    expect(playButton()).not.toBeNull();
  });

  it.each([
    // The segment, where it stops first, where the viewer comes back to, and where the next one begins.
    [2, 555.85, [555.9, 556.2, 557.9], 558.1],
    [4, 555.85, [555.7, 557.5, 559.9], 560.1],
    [6, 557.75, [557.9, 560.5, 563.8], 564.1],
  ])(
    "keeps HEVC for a viewer who goes back into a damaged segment of %i s again and again",
    async (segment, at, returns, after) => {
      const { video, stopAt, onFailed } = await playing({ hevc: true }, segment);
      for (const place of [at, ...returns, ...returns]) {
        stopAt(place);
        expect(video.currentTime).toBeCloseTo(after);
        await tick(5_000);
      }
      expect(onFailed).not.toHaveBeenCalled();
      // Another place within the minute is a decoder that can't play it.
      stopAt(580);
      expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
    },
  );

  it("goes past the very first segment of a channel that has only just begun", async () => {
    vi.useFakeTimers();
    const { video, onFailed } = show({ hevc: true });
    await tick(10);
    const { stopAt } = likeChrome(video);
    stream(video, 0, 12, 0, 6);
    player().startPosition = 0;
    stopAt(0);
    expect(video.currentTime).toBeCloseTo(6.1);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("still knows the damaged place more than a minute later", async () => {
    const { video, stopAt, onFailed } = await playing({ hevc: true }, 6);
    stopAt(557.75);
    await playOn(video, 50);
    stopAt(560.5);
    // The first stop is forgotten by now, and the last one was further on.
    await playOn(video, 20);
    stopAt(557.8);
    expect(video.currentTime).toBeGreaterThan(564);
    expect(video.currentTime).toBeLessThan(566);
    // Going back was no failure, so another place has its own try.
    stopAt(580);
    expect(video.currentTime).toBeGreaterThan(581);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("takes two damaged segments in a row for one place, and a third for a decoder that can't play it", async () => {
    const { video, stopAt, onFailed } = await playing({ hevc: true });
    stopAt(559.8);
    expect(video.currentTime).toBeCloseTo(562.1);
    stopAt(562.1);
    expect(video.currentTime).toBeCloseTo(564.1);
    // The viewer goes back into the first of them.
    stopAt(561);
    expect(video.currentTime).toBeCloseTo(564.1);
    expect(onFailed).not.toHaveBeenCalled();
    stopAt(564.1);
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });

  it("sets the decoder up anew again after a minute of playing", async () => {
    const { video, stopAt, onFailed } = await playing({ hevc: true });
    stopAt(594);
    await playOn(video, 61);
    stopAt(video.currentTime);
    expect(player().recovered).toBe(2);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("notices sound without a picture: it tries once in place, and then says so", async () => {
    const { video, onFailed } = await playing({ hevc: true });
    await playOn(video, 20);
    expect(player().recovered).toBe(0);
    await playOn(video, 7, 1);
    expect(player().recovered).toBe(0);
    await playOn(video, 2, 1);
    expect(player().recovered).toBe(1);
    expect(onFailed).not.toHaveBeenCalled();
    await playOn(video, 9, 1);
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });

  it("notices a stream that is loaded and never shown", async () => {
    vi.useFakeTimers();
    const { video, onFailed } = show({ hevc: true });
    await tick(10);
    stream(video, 300, 600, 594);
    Object.defineProperty(video, "buffered", {
      configurable: true,
      value: { length: 1, start: () => 590, end: () => 600 },
    });
    video.getVideoPlaybackQuality = () => ({ totalVideoFrames: 0, droppedVideoFrames: 0 }) as never;
    await tick(10_000);
    expect(player().recovered).toBe(1);
    await tick(10_000);
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });

  it("counts a picture that was dropped as missing", async () => {
    const { video } = await playing({ hevc: true });
    await playOn(video, 9, 1, { droppedToo: true });
    expect(player().recovered).toBe(1);
  });

  it.each<[string, boolean, (video: HTMLVideoElement) => void]>([
    [
      "in a tab nobody looks at",
      true,
      () => void vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden"),
    ],
    ["on an H.264 channel", false, () => {}],
    // A viewer who goes along the timeline while paused moves the clock too.
    ["under a paused picture", true, (video) => video.pause()],
  ])("does not take missing pictures for a failure %s", async (_name, hevc, first) => {
    const { video, onFailed } = await playing({ hevc });
    first(video);
    await playOn(video, 30, 1);
    expect(player().recovered).toBe(0);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("does not take a start for a failure that the browser holds back for the viewer's press", async () => {
    vi.useFakeTimers();
    const { video, onFailed } = show({ hevc: true });
    await tick(10);
    video.play = vi.fn(() => Promise.reject(new DOMException("Press first", "NotAllowedError")));
    player().emit("manifestParsed", { levels: [] });
    stream(video, 300, 600, 594);
    Object.defineProperty(video, "buffered", {
      configurable: true,
      value: { length: 1, start: () => 590, end: () => 600 },
    });
    video.getVideoPlaybackQuality = () => ({ totalVideoFrames: 0, droppedVideoFrames: 0 }) as never;
    await tick(20_000);
    expect(player().recovered).toBe(0);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("starts to count again after the browser held the page's timers back", async () => {
    const { video, onFailed } = await playing({ hevc: true });
    await playOn(video, 5);
    // The tab was not looked at for most of a minute: the sound went on, and no picture was decoded.
    const now = performance.now.bind(performance);
    vi.spyOn(performance, "now").mockImplementation(() => now() + 50_000);
    const pictures = video.getVideoPlaybackQuality().totalVideoFrames;
    await playOn(video, 1, pictures);
    expect(player().recovered).toBe(0);
    await playOn(video, 9, pictures);
    expect(player().recovered).toBe(1);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("does not blame the picture for sound the browser can't decode", async () => {
    const { video, stopAt, onFailed } = await playing({ hevc: true });
    const ofSound = "PIPELINE_ERROR_DECODE: Failed to send audio packet for decoding";
    for (let i = 0; i < 5; i++) {
      stopAt(400 + 20 * i, ofSound);
      expect(video.currentTime).toBe(400 + 20 * i);
    }
    // The picture still has its own try.
    stopAt(559.8);
    expect(video.currentTime).toBeCloseTo(562.1);
    expect(onFailed).not.toHaveBeenCalled();
    stopAt(580, ofSound);
    // To the session, which stays with HEVC.
    expect(onFailed).toHaveBeenCalledExactlyOnceWith(undefined);
  });

  it.each([
    ["the picture's", "video", "picture"],
    ["the sound's", "audio", undefined],
  ])(
    "tells %s decoder from the other in an error of hls.js",
    async (_name, sourceBufferName, why) => {
      const { onFailed } = await playing({ hevc: true });
      const error = { fatal: true, type: "mediaError", details: "bufferAppendError" };
      player().emit("error", { ...error, sourceBufferName });
      expect(player().recovered).toBe(1);
      expect(onFailed).not.toHaveBeenCalled();
      // A second one soon after.
      player().emit("error", { ...error, sourceBufferName });
      expect(onFailed).toHaveBeenCalledExactlyOnceWith(why);
    },
  );

  it("says that the browser can't show it when hls.js has set the decoder up anew twice for the picture", async () => {
    const { video, onFailed } = await playing({ hevc: true });
    const reset = (at: number, sourceBufferName: string) => {
      video.currentTime = 0;
      player().startPosition = at;
      // What the browser refused is told first, and then what came of it.
      const error = { fatal: false, type: "mediaError", sourceBufferName };
      player().emit("error", { ...error, details: "bufferAppendingError" });
      player().emit("error", { ...error, details: "mediaSourceRequiresReset" });
    };
    for (const at of [500, 520, 540]) reset(at, "audio");
    reset(560, "video");
    expect(onFailed).not.toHaveBeenCalled();
    reset(580, "video");
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });

  it("goes by the decoder that the browser names, and not by the buffer that was refused", async () => {
    const { stopAt, onFailed } = await playing({ hevc: true });
    const refuseSound = () =>
      player().emit("error", {
        fatal: false,
        type: "mediaError",
        details: "bufferAppendingError",
        sourceBufferName: "audio",
      });
    refuseSound();
    stopAt(500);
    refuseSound();
    stopAt(520);
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });

  it("puts a refused buffer down to one stop only", async () => {
    const { stopAt, onFailed } = await playing({ hevc: true });
    player().emit("error", {
      fatal: false,
      type: "mediaError",
      details: "bufferAppendingError",
      sourceBufferName: "audio",
    });
    // No decoder is named.
    for (const at of [500, 520]) stopAt(at, "PIPELINE_ERROR_DECODE");
    expect(onFailed).not.toHaveBeenCalled();
    stopAt(540, "PIPELINE_ERROR_DECODE");
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });

  it("lets nothing but the player say where loading goes on", async () => {
    await playing({ hevc: true });
    // hls.js would load from the place its interstitials remember, each time the decoder is set up anew.
    expect(player().config.enableInterstitialPlayback).toBe(false);
  });

  it("does not try a codec again that the browser refuses", async () => {
    const { onFailed } = await playing({ hevc: true });
    player().emit("error", {
      fatal: true,
      type: "mediaError",
      details: "manifestIncompatibleCodecsError",
    });
    expect(player().recovered).toBe(0);
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });

  it("keeps less behind the picture the more bits a second it has, so that what comes next fits", async () => {
    await playing({ hevc: true });
    const kept = [8, 20, 25, 35].map((megabits) => {
      player().emit("manifestParsed", { levels: [{ bitrate: megabits * 1_000_000 }] });
      return player().config.backBufferLength;
    });
    expect(kept).toEqual([30, 20, 10, 4]);
  });

  it("is loaded once more by a browser that plays HLS itself, and then given up", async () => {
    vi.useFakeTimers();
    vi.spyOn(hls.FakeHls, "isSupported").mockReturnValue(false);
    const { video, onFailed } = show({ hevc: true });
    await tick(10);
    const loads: string[] = [];
    vi.spyOn(video, "src", "set").mockImplementation((address) => void loads.push(address));
    Object.defineProperty(video, "error", { configurable: true, value: { code: 4 } });
    fireEvent.error(video);
    expect(loads).toEqual([SRC]);
    expect(onFailed).not.toHaveBeenCalled();
    fireEvent.error(video);
    expect(onFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });
});

describe("the H.264 player that takes over from HEVC", () => {
  /** The viewer goes 20 s back in the HEVC, which then gives way; the next player is a new one. */
  async function takeOver(first: number, windowSeconds = 300) {
    const { toast } = await import("sonner");
    vi.mocked(toast).mockClear();
    const left = new LeftPlace();
    const { video, rerender } = await playing({ hevc: true, left });
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    await tick();
    const behind = 594 - video.currentTime;
    expect(behind).toBeGreaterThan(15);
    rerender(<div />);
    await tick(3_000);
    rerender(playerWith({ hevc: false, left, windowSeconds }));
    await tick(10);
    const next = screen.getByTestId<HTMLVideoElement>("live-video");
    // The new stream counts its seconds from elsewhere; live is at 94.
    stream(next, first, 100);
    await tick();
    return { next, behind, toast };
  }
  const goLive = () => screen.queryByRole("button", { name: /go to live/i });

  it("goes on from where the viewer had gone back to", async () => {
    const { next, behind, toast } = await takeOver(0);
    // The moment they were at is some seconds further back by now.
    expect(94 - next.currentTime).toBeGreaterThan(behind + 2);
    expect(94 - next.currentTime).toBeLessThan(behind + 5);
    expect(player().loadedFrom).toEqual([next.currentTime]);
    fireEvent.playing(next);
    await tick();
    expect(goLive()).not.toBeNull();
    expect(toast).not.toHaveBeenCalled();
  });

  it.each([
    ["the new stream does not go back that far", 80, 300],
    ["the session may not", 0, 10],
  ])("goes on from live, and says so, when %s", async (_name, first, windowSeconds) => {
    const { toast } = await takeOver(first, windowSeconds);
    expect(player().loadedFrom).toEqual([]);
    expect(toast).toHaveBeenCalledExactlyOnceWith(
      "The channel's stream restarted, so it picks up at live.",
    );
  });

  it("goes on from there too where the browser plays the stream itself", async () => {
    vi.useFakeTimers();
    vi.spyOn(hls.FakeHls, "isSupported").mockReturnValue(false);
    const left = new LeftPlace();
    left.note("ch-a", 20);
    const { video } = show({ hevc: false, left });
    await tick(10);
    Object.defineProperty(video, "seekable", {
      configurable: true,
      value: { length: 1, start: () => 0, end: () => 100 },
    });
    Object.defineProperty(video, "readyState", { configurable: true, value: 4 });
    video.currentTime = 94;
    await tick(500);
    expect(94 - video.currentTime).toBeGreaterThan(18);
    expect(94 - video.currentTime).toBeLessThan(22);
  });
});
