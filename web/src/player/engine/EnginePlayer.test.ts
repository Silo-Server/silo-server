import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EngineAudioOutput } from "./audioOutput";
import { DECODER_RESTART_DELAY_MS, EnginePlayer, MAX_DECODER_RESTARTS } from "./EnginePlayer";
import { DEFAULT_PICTURE_COLOR } from "./pictureColor";
import { HDRPresenter, type PresenterEvents, WebGPURenderer } from "./renderers";

const audioOutput = vi.hoisted(() => ({
  resumes: true,
  state: "suspended" as AudioContextState,
  contextTime: 0,
}));

vi.mock("./audioOutput", () => ({
  EngineAudioOutput: {
    create: vi.fn(async () => ({
      context: {
        get state() {
          return audioOutput.state;
        },
        sampleRate: 48_000,
      },
      channels: 2,
      connect: () => new MessageChannel().port2,
      setGeneration: vi.fn(),
      setPlaying: vi.fn(),
      setRate: vi.fn(),
      setVolume: vi.fn(),
      resume: vi.fn(async () => {
        if (audioOutput.resumes) audioOutput.state = "running";
        return audioOutput.resumes;
      }),
      audibleContextTime: () => audioOutput.contextTime,
      close: vi.fn(),
    })),
  },
}));
import type { EngineMediaInfo, PageToWorkerMessage, WorkerToPageMessage } from "./protocol";
import type { EngineSourceSpec } from "./source";

class FakeWorker {
  static last: FakeWorker | null = null;
  readonly posted: PageToWorkerMessage[] = [];
  /** False while a synchronous decoder call holds the worker. */
  answers = true;
  onmessage: ((event: MessageEvent<WorkerToPageMessage>) => void) | null = null;
  onerror: ((event: ErrorEvent) => void) | null = null;
  constructor() {
    FakeWorker.last = this;
  }
  postMessage(message: PageToWorkerMessage) {
    this.posted.push(message);
    if (message.type === "ping" && this.answers) this.emit({ type: "pong" });
  }
  terminate() {}
  emit(message: WorkerToPageMessage) {
    this.onmessage?.({ data: message } as MessageEvent<WorkerToPageMessage>);
  }
  /** Generation of the last decode run the page started. */
  get generation(): number {
    const starts = this.posted.filter((m) => m.type === "start");
    return (starts[starts.length - 1] as { generation: number }).generation;
  }
}

function fakeFrame(seconds: number, durationSeconds = 0.04) {
  return {
    timestamp: seconds * 1e6,
    duration: durationSeconds * 1e6,
    displayWidth: 1920,
    displayHeight: 1080,
    close: vi.fn(),
  } as unknown as VideoFrame;
}

const source: EngineSourceSpec = {
  url: "/stream",
  headers: {},
  container: "mkv",
  durationSeconds: 10,
  startSeconds: 0,
  video: { codec: "h264", width: 1920, height: 1080, transfer: "sdr", stripDolbyVision: false },
  audio: null,
};

async function settle() {
  await vi.advanceTimersByTimeAsync(50);
}

describe("EnginePlayer", () => {
  let element: HTMLVideoElement;
  let events: string[];

  beforeEach(() => {
    vi.useFakeTimers();
    vi.stubGlobal("Worker", FakeWorker);
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        disconnect() {}
      },
    );
    vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) =>
      setTimeout(() => callback(performance.now()), 16),
    );
    vi.stubGlobal("cancelAnimationFrame", (id: number) => clearTimeout(id));
    vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockImplementation(
      () =>
        ({
          fillRect: vi.fn(),
          drawImage: vi.fn(),
          clearRect: vi.fn(),
          translate: vi.fn(),
          scale: vi.fn(),
          rotate: vi.fn(),
          resetTransform: vi.fn(),
        }) as never,
    );
    element = document.createElement("video");
    events = [];
    for (const type of [
      "loadstart",
      "durationchange",
      "loadedmetadata",
      "loadeddata",
      "canplay",
      "play",
      "playing",
      "pause",
      "seeking",
      "seeked",
      "ended",
      "stalled",
    ]) {
      element.addEventListener(type, () => events.push(type));
    }
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  function start(
    onFailure = vi.fn(),
    muted = false,
    video: Partial<EngineSourceSpec["video"]> = {},
  ) {
    const player = new EnginePlayer({
      source: { ...source, video: { ...source.video, ...video } },
      surface: document.createElement("div"),
      element,
      volume: 1,
      muted,
      onFailure,
    });
    player.load();
    const worker = FakeWorker.last!;
    return { player, worker, onFailure };
  }

  async function open(
    worker: FakeWorker,
    withAudio = false,
    layout: Partial<EngineMediaInfo["video"]> = {},
  ) {
    worker.emit({
      type: "ready",
      info: {
        durationSeconds: 10,
        video: {
          codedWidth: 1920,
          codedHeight: 1080,
          displayWidth: 1920,
          displayHeight: 1080,
          rotation: 0,
          flip: false,
          color: DEFAULT_PICTURE_COLOR,
          ...layout,
        },
        audio: withAudio ? { sampleRate: 48_000, channels: 6 } : null,
      },
    });
    await settle();
  }

  it("reports metadata, the first picture and playability in media element order", async () => {
    const { player, worker } = start();
    expect(worker.posted[0]).toMatchObject({ type: "open" });
    await open(worker);
    expect(player.readyState).toBe(1);
    expect(player.duration).toBe(10);
    expect(player.videoWidth).toBe(1920);

    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    expect(events).toEqual([
      "loadstart",
      "durationchange",
      "loadedmetadata",
      "loadeddata",
      "canplay",
    ]);
    expect(player.readyState).toBe(4);
    player.destroy();
  });

  it.each([
    [0, 1920, 1088, 1920, 1080],
    [90, 1088, 1920, 1080, 1920],
    [0, 1920, 1440, 1920, 1440],
  ] as const)(
    "sizes a cropped picture at %i° with a %i×%i container display",
    async (rotation, displayWidth, displayHeight, width, height) => {
      const { player, worker } = start();
      await open(worker, false, { codedHeight: 1088, displayWidth, displayHeight, rotation });
      const frame = Object.assign(fakeFrame(0), { visibleRect: { width: 1920, height: 1080 } });
      const presented = vi.fn();
      player.requestVideoFrameCallback(presented);
      worker.emit({ type: "frame", generation: worker.generation, frame });
      await settle();
      expect([player.videoWidth, player.videoHeight]).toEqual([width, height]);
      expect(presented.mock.calls[0]?.[1]).toMatchObject({ width, height });
      player.destroy();
    },
  );

  it("reports a failed read from its source as a stalled media element does", async () => {
    const { player, worker } = start();
    await open(worker);
    events.length = 0;
    worker.emit({ type: "read-failed" });
    await settle();
    expect(events).toEqual(["stalled"]);
    player.destroy();
  });

  it("plays on a wall clock without audio and presents frames as they come due", async () => {
    const { player, worker } = start();
    await open(worker);
    const first = fakeFrame(0);
    const second = fakeFrame(0.04);
    worker.emit({ type: "frame", generation: worker.generation, frame: first });
    worker.emit({ type: "frame", generation: worker.generation, frame: second });
    await settle();
    await player.play();
    expect(events.slice(-2)).toEqual(["play", "playing"]);
    await vi.advanceTimersByTimeAsync(200);
    expect(player.currentTime).toBeGreaterThan(0.1);
    // The first frame was replaced on screen and handed back to the worker.
    expect(first.close).toHaveBeenCalled();
    expect(worker.posted.some((m) => m.type === "frame-released")).toBe(true);
    player.destroy();
  });

  it("starts at the speed it is given, as a media element at its default rate", async () => {
    const player = new EnginePlayer({
      source: { ...source },
      surface: document.createElement("div"),
      element,
      volume: 1,
      muted: false,
      playbackRate: 2,
      onFailure: vi.fn(),
    });
    player.load();
    const worker = FakeWorker.last!;
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    expect(player.playbackRate).toBe(2);
    await player.play();
    // Before the two pictures run out: 1x would read about 0.1 s.
    await vi.advanceTimersByTimeAsync(100);
    expect(player.currentTime).toBeGreaterThan(0.17);
    player.destroy();
  });

  // A hidden tab presents on a 100 ms timer; holding pictures for it would
  // keep the decoder short of credits at fast speeds.
  it("releases due pictures as they arrive while the tab is hidden", async () => {
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await settle();
    player.playbackRate = 3;
    await player.play();
    Object.defineProperty(document, "hidden", { configurable: true, get: () => true });
    try {
      document.dispatchEvent(new Event("visibilitychange"));
      await vi.advanceTimersByTimeAsync(100);
      const released = () => worker.posted.filter((m) => m.type === "frame-released").length;
      const before = released();
      for (const timestamp of [0.04, 0.08, 0.12, 0.16]) {
        worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(timestamp) });
      }
      // Without waiting for the next tick.
      expect(released()).toBeGreaterThanOrEqual(before + 3);
    } finally {
      delete (document as { hidden?: boolean }).hidden;
    }
    player.destroy();
  });

  it("counts the frames it skips as dropped in the playback quality", async () => {
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await settle();
    await player.play();
    await vi.advanceTimersByTimeAsync(200);
    // Three frames arrive late together: only the newest is drawn.
    for (const timestamp of [0.04, 0.08, 0.12]) {
      worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(timestamp) });
    }
    await vi.advanceTimersByTimeAsync(50);
    const quality = player.getVideoPlaybackQuality();
    expect(quality.droppedVideoFrames).toBe(2);
    expect(quality.totalVideoFrames).toBe(4);
    player.destroy();
  });

  it("drops frames from a superseded run and completes the seek on the new one", async () => {
    const { player, worker } = start();
    await open(worker);
    const before = worker.generation;
    worker.emit({ type: "frame", generation: before, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: before, frame: fakeFrame(0.04) });
    await settle();

    player.seek(5);
    expect(player.seeking).toBe(true);
    expect(player.currentTime).toBe(5);
    expect(worker.generation).toBe(before + 1);
    const stale = fakeFrame(0.04);
    worker.emit({ type: "frame", generation: before, frame: stale });
    expect(stale.close).toHaveBeenCalled();

    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(5) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(5.04) });
    await settle();
    expect(player.seeking).toBe(false);
    expect(events).toContain("seeked");
    player.destroy();
  });

  it("fails a seek that never becomes playable as a read failure", async () => {
    const onFailure = vi.fn();
    const { player, worker } = start(onFailure);
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();

    // A seek that completes clears the deadline.
    player.seek(5);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(5) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(5.04) });
    await settle();
    await vi.advanceTimersByTimeAsync(20_001);
    expect(onFailure).not.toHaveBeenCalled();

    // A seek whose reads never answer fails over instead of seeking forever.
    player.seek(30);
    await vi.advanceTimersByTimeAsync(20_001);
    expect(player.seeking).toBe(true);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_read_failed" }),
    );
    player.destroy();
  });

  it("finishes a seek past the last frame and then ends", async () => {
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await settle();
    await player.play();

    player.seek(10);
    worker.emit({ type: "video-ended", generation: worker.generation });
    await settle();
    expect(player.seeking).toBe(false);
    expect(events).toContain("seeked");
    expect(player.ended).toBe(true);
    expect(player.paused).toBe(true);
    expect(events.slice(-2)).toEqual(["pause", "ended"]);
    player.destroy();
  });

  it("ends only after the last picture's own duration", async () => {
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0, 2) });
    worker.emit({ type: "video-ended", generation: worker.generation });
    await settle();
    await player.play();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(player.ended).toBe(false);
    await vi.advanceTimersByTimeAsync(1_500);
    expect(player.ended).toBe(true);
    player.destroy();
  });

  it("treats a long wait for data while playing as a lost connection", async () => {
    const onFailure = vi.fn();
    const { player, worker } = start(onFailure);
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    await player.play();
    // No more frames arrive, so playback waits; a short wait is not a failure.
    await vi.advanceTimersByTimeAsync(5_000);
    expect(onFailure).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(20_000);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_read_failed" }),
    );
    // A failed engine stops its worker even when no other route takes over.
    expect(worker.posted.some((m) => m.type === "close")).toBe(true);
    player.destroy();
  });

  it.each(["playback", "a seek"])(
    "fails the route when a decoder call never returns during %s",
    async (during) => {
      const onFailure = vi.fn();
      const { player, worker } = start(onFailure);
      await open(worker);
      worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
      worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
      await settle();
      await player.play();
      worker.answers = false;
      if (during === "a seek") player.seek(5);
      await vi.advanceTimersByTimeAsync(25_000);
      // A read failure would reconnect to the decoder that hung.
      expect(onFailure).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({ classification: "browser_engine_worker_failed" }),
      );
      player.destroy();
    },
  );

  it("still notices a video stall after the audio track has ended", async () => {
    audioOutput.resumes = true;
    audioOutput.state = "suspended";
    const onFailure = vi.fn();
    const { player, worker } = start(onFailure);
    await open(worker, true);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    worker.emit({ type: "audio-buffered", generation: worker.generation });
    await settle();
    await player.play();
    // The audio runs out first; the clock carries on from wall time.
    (player as unknown as { onWorklet(message: unknown): void }).onWorklet({
      type: "drained",
      generation: worker.generation,
    });
    await vi.advanceTimersByTimeAsync(25_000);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_read_failed" }),
    );
    player.destroy();
  });

  it("fails over when video falls far behind audio that is still playing", async () => {
    audioOutput.resumes = true;
    audioOutput.state = "suspended";
    audioOutput.contextTime = 0;
    const onFailure = vi.fn();
    const { player, worker } = start(onFailure);
    await open(worker, true);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "audio-buffered", generation: worker.generation });
    await settle();
    await player.play();
    const worklet = player as unknown as { onWorklet(message: unknown): void };
    worklet.onWorklet({
      type: "clock",
      generation: worker.generation,
      contextTime: 0,
      mediaTime: 0,
      advancing: true,
    });
    // Audio plays on for 10 s with no new video: still within the limit.
    audioOutput.contextTime = 10;
    await vi.advanceTimersByTimeAsync(100);
    expect(onFailure).not.toHaveBeenCalled();
    // 25 s behind the audio clock, the video reads have stopped.
    audioOutput.contextTime = 25;
    await vi.advanceTimersByTimeAsync(100);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_read_failed" }),
    );
    audioOutput.contextTime = 0;
    player.destroy();
  });

  it("fails the route when software decoding cannot keep up with fast playback", async () => {
    audioOutput.resumes = true;
    audioOutput.state = "suspended";
    audioOutput.contextTime = 0;
    const { player, worker, onFailure } = start(vi.fn(), false, { softwareHEVC: true });
    await open(worker, true);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "audio-buffered", generation: worker.generation });
    await settle();
    await player.play();
    (player as unknown as { onWorklet(message: unknown): void }).onWorklet({
      type: "clock",
      generation: worker.generation,
      contextTime: 0,
      mediaTime: 0,
      advancing: true,
    });
    audioOutput.contextTime = 2;
    await vi.advanceTimersByTimeAsync(100);
    expect(onFailure).not.toHaveBeenCalled();
    audioOutput.contextTime = 4;
    await vi.advanceTimersByTimeAsync(100);
    // A read failure would reconnect to the decoder that is too slow.
    expect(onFailure).toHaveBeenCalledExactlyOnceWith(
      expect.objectContaining({ classification: "browser_engine_video_decode_failed" }),
    );
    audioOutput.contextTime = 0;
    player.destroy();
  });

  it("stops the clock on pause once the audio has drained, even after decoding ended", async () => {
    audioOutput.resumes = true;
    audioOutput.state = "suspended";
    audioOutput.contextTime = 0;
    const { player, worker } = start();
    await open(worker, true);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "audio-buffered", generation: worker.generation });
    await settle();
    await player.play();
    const worklet = player as unknown as { onWorklet(message: unknown): void };
    worklet.onWorklet({
      type: "clock",
      generation: worker.generation,
      contextTime: 0,
      mediaTime: 0,
      advancing: true,
    });
    // Decoding is done but pictures are still queued when the audio runs out.
    for (const timestamp of [5, 5.04, 5.08]) {
      worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(timestamp) });
    }
    worker.emit({ type: "video-ended", generation: worker.generation });
    audioOutput.contextTime = 1;
    worklet.onWorklet({ type: "drained", generation: worker.generation });
    player.pause();
    const paused = player.currentTime;
    // The audio context keeps running; a paused player must not.
    audioOutput.contextTime = 3;
    await vi.advanceTimersByTimeAsync(100);
    expect(player.currentTime).toBe(paused);
    audioOutput.contextTime = 0;
    player.destroy();
  });

  it("hands a worker failure to the player once, with its classification", async () => {
    const onFailure = vi.fn();
    const { player, worker } = start(onFailure);
    worker.emit({
      type: "error",
      generation: null,
      classification: "browser_engine_open_failed",
      message: "nope",
    });
    worker.emit({ type: "error", generation: null, classification: "other", message: "again" });
    expect(onFailure).toHaveBeenCalledTimes(1);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_open_failed" }),
    );
    await expect(player.play()).rejects.toMatchObject({ name: "NotSupportedError" });
    player.destroy();
  });

  it("stops its animation frames and hidden-tab ticks once it fails", async () => {
    const frames = vi.fn((callback: FrameRequestCallback) =>
      setTimeout(() => callback(performance.now()), 16),
    );
    vi.stubGlobal("requestAnimationFrame", frames);
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    Object.defineProperty(document, "hidden", { configurable: true, get: () => true });
    try {
      document.dispatchEvent(new Event("visibilitychange"));
      worker.emit({ type: "error", generation: null, classification: "x_failed", message: "boom" });
      // Past the worker's terminate grace, nothing is left scheduled.
      await vi.advanceTimersByTimeAsync(1_100);
      const scheduled = frames.mock.calls.length;
      await vi.advanceTimersByTimeAsync(1_000);
      expect(frames.mock.calls.length).toBe(scheduled);
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      delete (document as { hidden?: boolean }).hidden;
    }
    player.destroy();
  });

  it("reports itself paused when it fails while playing", async () => {
    // The player reads `paused` in onFailure to decide whether a reconnect resumes.
    let pausedWhenReported: boolean | null = null;
    const onFailure = vi.fn(() => {
      pausedWhenReported = player.paused;
    });
    const { player, worker } = start(onFailure);
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    await player.play();
    expect(player.paused).toBe(false);
    worker.emit({ type: "error", generation: null, classification: "x_failed", message: "boom" });
    expect(pausedWhenReported).toBe(false);
    expect(player.paused).toBe(true);
    expect(events.filter((event) => event === "pause")).toHaveLength(1);
    player.destroy();
  });

  it("slows its presentation loop while paused and wakes on play", async () => {
    const frames = vi.fn((callback: FrameRequestCallback) =>
      setTimeout(() => callback(performance.now()), 16),
    );
    vi.stubGlobal("requestAnimationFrame", frames);
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    await vi.advanceTimersByTimeAsync(100);
    // Paused with the first picture up: a second of idling asks for few frames.
    const before = frames.mock.calls.length;
    await vi.advanceTimersByTimeAsync(1_000);
    expect(frames.mock.calls.length - before).toBeLessThanOrEqual(5);
    await player.play();
    const playing = frames.mock.calls.length;
    await vi.advanceTimersByTimeAsync(200);
    expect(frames.mock.calls.length - playing).toBeGreaterThan(5);
    player.destroy();
  });

  it("reports when no picture arrives in time", async () => {
    const onFailure = vi.fn();
    const { player } = start(onFailure);
    await vi.advanceTimersByTimeAsync(20_001);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_startup_timeout" }),
    );
    player.destroy();
  });

  it("reports when a picture arrives but its audio never does", async () => {
    const onFailure = vi.fn();
    const { player, worker } = start(onFailure);
    await open(worker, true);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await settle();
    expect(player.readyState).toBe(2);
    await vi.advanceTimersByTimeAsync(20_001);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_startup_timeout" }),
    );
    player.destroy();
  });

  it("waits for the worker's audio before reporting the position playable", async () => {
    audioOutput.resumes = true;
    audioOutput.state = "suspended";
    const { player, worker } = start();
    await open(worker, true);
    expect(worker.posted.some((m) => m.type === "audio-output")).toBe(true);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    expect(player.readyState).toBe(2);
    expect(events).not.toContain("canplay");
    worker.emit({ type: "audio-buffered", generation: worker.generation });
    await settle();
    expect(player.readyState).toBe(4);
    expect(events).toContain("canplay");
    player.destroy();
  });

  it("fails over when queued audio never produces a clock while playing", async () => {
    audioOutput.resumes = true;
    audioOutput.state = "running";
    const { player, worker, onFailure } = start();
    await open(worker, true);
    feed(worker, 0.2);
    await vi.advanceTimersByTimeAsync(21_000);
    expect(onFailure).not.toHaveBeenCalled();
    await player.play();
    await vi.advanceTimersByTimeAsync(21_000);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_audio_output_failed" }),
    );
    player.destroy();
  });

  it.each<[string, AudioContextState[], boolean]>([
    ["an interruption with presentation ticks", ["interrupted", "running"], true],
    ["an interruption without ticks", ["interrupted", "running"], false],
    ["an interruption that leaves audio suspended", ["interrupted", "suspended"], true],
    ["sleep that changes no audio state", [], false],
  ])("gives audio a fresh deadline after %s", async (_name, [held, resumed], ticks) => {
    audioOutput.state = "running";
    const { player, worker, onFailure } = start();
    await open(worker, true);
    feed(worker, 0.2);
    await settle();
    const create = vi.mocked(EngineAudioOutput.create);
    const audio: EngineAudioOutput = await create.mock.results.at(-1)!.value;
    const { EngineAudioOutput: Output } =
      await vi.importActual<typeof import("./audioOutput")>("./audioOutput");
    // The last output timestamp remains unchanged while the OS holds audio.
    Object.assign(audio.context, {
      currentTime: 1.01,
      outputLatency: 0.01,
      getOutputTimestamp: () => ({ contextTime: 1, performanceTime: 1000 }),
    });
    audio.audibleContextTime = Output.prototype.audibleContextTime.bind(audio);
    const changeState = (state: AudioContextState) => {
      audioOutput.state = state;
      audio.context.onstatechange?.(new Event("statechange"));
    };
    const time = vi.spyOn(performance, "now").mockReturnValue(1_000);
    await player.play();
    create.mock.lastCall![2]({
      type: "clock",
      generation: worker.generation,
      contextTime: 1,
      mediaTime: 0.08,
      advancing: true,
      rate: 1,
    });
    const generation = worker.generation;
    if (held) changeState(held);
    time.mockReturnValue(22_000);
    if (ticks) await settle();
    if (resumed) changeState(resumed);
    document.dispatchEvent(new Event("visibilitychange"));
    await settle();
    expect(onFailure).not.toHaveBeenCalled();
    expect(player.paused).toBe(false);
    expect(player.currentTime).toBeCloseTo(0.08);
    expect(worker.generation).toBe(generation);
    // A later worklet stall still fails over.
    for (const now of [29_000, 36_000, 43_000]) {
      time.mockReturnValue(now);
      await settle();
    }
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_audio_output_failed" }),
    );
    player.destroy();
  });

  it("fails over immediately if the worklet crashes before playback starts", async () => {
    const { player, worker, onFailure } = start();
    await open(worker, true);
    const onProcessorError = vi.mocked(EngineAudioOutput.create).mock.lastCall![3];
    onProcessorError();
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_audio_output_failed" }),
    );
    await expect(player.play()).rejects.toMatchObject({ name: "NotSupportedError" });
    player.destroy();
  });

  it("waits for a picture after the first before it starts the clock", async () => {
    audioOutput.resumes = true;
    audioOutput.state = "suspended";
    const { player, worker } = start();
    await open(worker, true);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    worker.emit({ type: "audio-buffered", generation: worker.generation });
    await settle();
    await player.play();
    // The first picture is up and audio is queued, but nothing follows it yet.
    expect(player.readyState).toBe(2);
    expect(events).not.toContain("canplay");
    expect(events).not.toContain("playing");

    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    expect(player.readyState).toBe(4);
    expect(events.slice(-2)).toEqual(["canplay", "playing"]);
    player.destroy();
  });

  it("plays a video of a single picture once decoding has ended", async () => {
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0, 2) });
    worker.emit({ type: "video-ended", generation: worker.generation });
    await settle();
    expect(player.readyState).toBe(4);
    player.destroy();
  });

  it("reports a start that never decodes past its first picture", async () => {
    const onFailure = vi.fn();
    const { player, worker } = start(onFailure);
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await vi.advanceTimersByTimeAsync(20_001);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({
        classification: "browser_engine_startup_timeout",
        message: "The browser engine decoded no picture after the first in time.",
      }),
    );
    player.destroy();
  });

  it.each([true, false])(
    "reports playing only after canplay autoplay succeeds (audio allowed: %s)",
    async (allowed) => {
      audioOutput.resumes = allowed;
      audioOutput.state = "suspended";
      const { player, worker } = start();
      await open(worker, true);
      const rejected = vi.fn();
      // Like VideoPlayer, call play() from the synchronous canplay handler.
      element.addEventListener("canplay", () => void player.play().catch(rejected));
      feed(worker, 0.2);
      await settle();
      expect(player.paused).toBe(!allowed);
      expect(events.slice(events.indexOf("play"))).toEqual(["play", allowed ? "playing" : "pause"]);
      if (!allowed)
        expect(rejected).toHaveBeenCalledWith(expect.objectContaining({ name: "NotAllowedError" }));
      player.destroy();
    },
  );

  it("refuses play() without events on a page that never had a user gesture", async () => {
    audioOutput.resumes = false;
    audioOutput.state = "suspended";
    vi.stubGlobal("navigator", { ...navigator, userActivation: { hasBeenActive: false } });
    const { player, worker } = start();
    await open(worker, true);
    const before = events.length;
    await expect(player.play()).rejects.toMatchObject({ name: "NotAllowedError" });
    expect(events.length).toBe(before);
    expect(player.paused).toBe(true);
    player.destroy();
  });

  /** Frames for the first `seconds` of the current run, with audio buffered. */
  function feed(worker: FakeWorker, seconds: number, from = 0) {
    for (let time = from; time < from + seconds; time += 0.04) {
      worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(time) });
    }
    worker.emit({ type: "audio-buffered", generation: worker.generation });
  }

  for (const when of ["before", "after"] as const) {
    it(`plays muted without a user gesture on wall time, play() ${when} the file opens`, async () => {
      audioOutput.resumes = false;
      audioOutput.state = "suspended";
      vi.stubGlobal("navigator", { ...navigator, userActivation: { hasBeenActive: false } });
      const { player, worker } = start(vi.fn(), true);
      if (when === "before") await player.play();
      await open(worker, true);
      feed(worker, 2);
      await settle();
      if (when === "after") await player.play();
      expect(events).toContain("play");
      expect(events[events.length - 1]).toBe("playing");
      await vi.advanceTimersByTimeAsync(1_000);
      expect(player.paused).toBe(false);
      expect(player.currentTime).toBeGreaterThan(0.9);
      player.destroy();
    });
  }

  it("brings audio back in step from the current position when unmuted", async () => {
    audioOutput.resumes = false;
    audioOutput.state = "suspended";
    vi.stubGlobal("navigator", { ...navigator, userActivation: { hasBeenActive: false } });
    const { player, worker } = start(vi.fn(), true);
    await open(worker, true);
    feed(worker, 3);
    await settle();
    await player.play();
    await vi.advanceTimersByTimeAsync(1_000);

    // The unmute click is the gesture the browser was waiting for.
    audioOutput.resumes = true;
    const before = worker.generation;
    const position = player.currentTime;
    player.muted = false;
    await settle();
    expect(worker.generation).toBe(before + 1);
    expect(worker.posted[worker.posted.length - 1]).toMatchObject({ type: "start" });
    expect((worker.posted[worker.posted.length - 1] as { position: number }).position).toBeCloseTo(
      position,
      1,
    );
    expect(player.paused).toBe(false);
    player.destroy();
  });

  it("pauses on refused unmute and retries audio on the next play gesture", async () => {
    audioOutput.resumes = false;
    audioOutput.state = "suspended";
    const userActivation = { hasBeenActive: false };
    vi.stubGlobal("navigator", { ...navigator, userActivation });
    const { player, worker } = start(vi.fn(), true);
    await open(worker, true);
    feed(worker, 2);
    await settle();
    await player.play();
    player.muted = false;
    await settle();
    expect(player.paused).toBe(true);
    expect(events[events.length - 1]).toBe("pause");
    const before = worker.generation;
    userActivation.hasBeenActive = true;
    audioOutput.resumes = true;
    await player.play();
    expect(audioOutput.state).toBe("running");
    expect(worker.generation).toBe(before + 1);
    feed(worker, 0.2, player.currentTime);
    await settle();
    expect(events.at(-1)).toBe("playing");
    player.destroy();
  });

  async function openGPUHEVC() {
    const onFailure = vi.fn();
    let lost!: () => void;
    const destroy = vi.fn();
    vi.stubGlobal("navigator", { ...navigator, gpu: {} });
    vi.spyOn(WebGPURenderer, "create").mockImplementation(async (...args) => {
      lost = () => args[3].onFailure("Device lost");
      return {
        element: args[0],
        hevcGPU: "planes",
        canComposite: () => true,
        draw: vi.fn(),
        stop: vi.fn(),
        destroy,
      } as unknown as WebGPURenderer;
    });
    const player = new EnginePlayer({
      source: {
        ...source,
        video: {
          ...source.video,
          codec: "hevc",
          width: 3840,
          height: 2160,
          softwareHEVC: true,
          threadedHEVC: true,
          hevcGPU: "planes",
        },
      },
      surface: document.createElement("div"),
      element,
      volume: 1,
      muted: false,
      onFailure,
    });
    player.load();
    const worker = FakeWorker.last!;
    worker.emit({
      type: "ready",
      info: {
        durationSeconds: 10,
        audio: null,
        video: {
          codedWidth: 3840,
          codedHeight: 2160,
          displayWidth: 3840,
          displayHeight: 2160,
          rotation: 0,
          flip: false,
          color: { matrix: "bt709", primaries: "bt709", chromaSiting: "left" },
          bt709SDR: true,
        },
      },
    });
    await settle();
    const starts = () => worker.posted.filter((m) => m.type === "start");
    expect(starts()[0]?.hevcGPU).toBe("planes");
    return { player, worker, onFailure, lost, destroy, starts };
  }

  it.each([0, 10])(
    "recovers a paused HEVC original in software at %s seconds",
    async (position) => {
      const { player, worker, onFailure, lost, destroy, starts } = await openGPUHEVC();
      if (position === 10) {
        worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
        await settle();
        player.seek(position);
        worker.emit({ type: "video-ended", generation: worker.generation });
        await settle();
      }
      const old = worker.generation;
      lost();
      await settle();
      expect(destroy).toHaveBeenCalledOnce();
      expect(worker.generation).toBe(old + 1);
      expect(starts().at(-1)?.hevcGPU).toBeUndefined();
      const restart = starts().at(-1)!;
      if (position === 10) {
        expect(restart.position).toBe(10);
        worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(9.96) });
        worker.emit({ type: "video-ended", generation: worker.generation });
      } else {
        expect(player.decoderRecovering).toBe(true);
        feed(worker, 1);
      }
      await settle();
      expect(player.currentTime).toBe(position);
      expect(player.decoderRecovering).toBe(false);
      expect(player.readyState).toBe(4);
      expect(player.paused).toBe(true);
      expect(onFailure).not.toHaveBeenCalled();
      player.destroy();
    },
  );

  async function loseGPUAfterEnd() {
    const { player, worker, onFailure, lost, starts } = await openGPUHEVC();
    player.seek(9.96);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(9.96) });
    worker.emit({ type: "video-ended", generation: worker.generation });
    await settle();
    await player.play();
    await settle();
    expect(player.ended).toBe(true);
    events.length = 0;
    lost();
    expect(starts().at(-1)).toMatchObject({ position: 10, hevcGPU: undefined });
    return { player, worker, onFailure };
  }

  it("restores the final HEVC picture after GPU loss and stays idle at the end", async () => {
    const { player, worker, onFailure } = await loseGPUAfterEnd();
    const presented = vi.fn();
    player.requestVideoFrameCallback(presented);
    const last = fakeFrame(9.96);
    worker.emit({ type: "frame", generation: worker.generation, frame: last });
    worker.emit({ type: "video-ended", generation: worker.generation });
    await settle();
    expect(presented).toHaveBeenCalledExactlyOnceWith(
      expect.any(Number),
      expect.objectContaining({ mediaTime: 9.96 }),
    );
    const frames = vi.spyOn(globalThis, "requestAnimationFrame");
    await vi.advanceTimersByTimeAsync(1_000);
    expect(frames).not.toHaveBeenCalled();
    expect(last.close).not.toHaveBeenCalled();
    expect(player.currentTime).toBe(10);
    expect(player.ended).toBe(true);
    expect(player.paused).toBe(true);
    expect(player.readyState).toBe(4);
    expect(player.decoderRecovering).toBe(false);
    expect(events).not.toContain("ended");
    expect(events).not.toContain("play");
    expect(events).not.toContain("playing");
    expect(onFailure).not.toHaveBeenCalled();
    player.destroy();
    expect(last.close).toHaveBeenCalledOnce();
  });

  it("discards a late HEVC recovery picture when the viewer replays", async () => {
    const { player, worker, onFailure } = await loseGPUAfterEnd();
    const recovery = worker.generation;
    await player.play();
    const last = fakeFrame(9.96);
    worker.emit({ type: "frame", generation: recovery, frame: last });
    worker.emit({ type: "video-ended", generation: recovery });
    feed(worker, 1);
    await settle();
    expect(last.close).toHaveBeenCalledOnce();
    expect(player.ended).toBe(false);
    expect(player.paused).toBe(false);
    expect(player.currentTime).toBeLessThan(1);
    expect(events).toContain("playing");
    expect(onFailure).not.toHaveBeenCalled();
    player.destroy();
  });

  it("does not reopen a blank HDR canvas after the compositor check failed", async () => {
    const ordinary = fakePresenter();
    const onFailure = vi.fn();
    vi.stubGlobal("navigator", { ...navigator, gpu: {} });
    vi.spyOn(WebGPURenderer, "create").mockResolvedValue({
      canComposite: () => false,
      destroy: vi.fn(),
    } as unknown as WebGPURenderer);
    const player = new EnginePlayer({
      source: {
        ...source,
        video: {
          ...source.video,
          codec: "hevc",
          transfer: "pq",
          softwareHEVC: true,
          threadedHEVC: true,
          hevcGPU: "sao",
        },
      },
      surface: document.createElement("div"),
      element,
      volume: 1,
      muted: true,
      onFailure,
    });
    player.load();
    await open(FakeWorker.last!);
    expect(ordinary.create).not.toHaveBeenCalled();
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_presentation_failed" }),
    );
    player.destroy();
  });

  function hdrPlayer(output: "sdr" | "hdr" = "sdr") {
    const surface = document.createElement("div");
    const onFailure = vi.fn();
    const onOutput = vi.fn();
    const player = new EnginePlayer({
      source: { ...source, video: { ...source.video, transfer: "pq", output } },
      surface,
      element,
      volume: 1,
      muted: false,
      onFailure,
      onOutput,
    });
    player.load();
    return { player, worker: FakeWorker.last!, surface, onFailure, onOutput };
  }

  function fakePresenter() {
    let events!: PresenterEvents;
    const presenter = { draw: vi.fn(), stop: vi.fn(), destroy: vi.fn() };
    const create = vi.spyOn(HDRPresenter, "create").mockImplementation(async (...args) => {
      events = args[3];
      return presenter as unknown as HDRPresenter;
    });
    return { presenter, create, events: () => events };
  }

  it("starts nothing new when it fails while the renderer is still being created", async () => {
    const gpu = { draw: vi.fn(), stop: vi.fn(), destroy: vi.fn() };
    let resolveRenderer!: (renderer: HDRPresenter) => void;
    vi.spyOn(HDRPresenter, "create").mockReturnValue(
      new Promise((resolve) => (resolveRenderer = resolve)),
    );
    const { player, worker, onFailure } = hdrPlayer();
    await open(worker);
    worker.emit({ type: "error", generation: null, classification: "x_failed", message: "boom" });
    expect(onFailure).toHaveBeenCalledTimes(1);

    resolveRenderer(gpu as unknown as HDRPresenter);
    await settle();
    expect(gpu.destroy).toHaveBeenCalled();
    expect(worker.posted.some((m) => m.type === "start")).toBe(false);
    player.destroy();
  });

  it("builds the HDR presenter with the colour description the worker read", async () => {
    const { create } = fakePresenter();
    const { player, worker, surface } = hdrPlayer("hdr");
    const color = { primaries: "bt709", matrix: "bt709", chromaSiting: "left" } as const;
    worker.emit({
      type: "ready",
      info: {
        durationSeconds: 10,
        video: {
          codedWidth: 1920,
          codedHeight: 1080,
          displayWidth: 1920,
          displayHeight: 1080,
          rotation: 0,
          flip: false,
          color,
          transfer: "hlg",
        },
        audio: null,
      },
    });
    await settle();
    const [layers, transfer, passed, , output] = create.mock.calls[0]!;
    expect(surface.contains(layers)).toBe(true);
    expect([transfer, passed, output]).toEqual(["hlg", color, "hdr"]);
    player.destroy();
  });

  it("fails over with a presentation failure when a picture cannot be presented", async () => {
    const { presenter } = fakePresenter();
    presenter.draw.mockImplementation(() => {
      throw new Error("A decoded HDR frame has a color tag the engine cannot interpret");
    });
    const { player, worker, onFailure } = hdrPlayer();
    await open(worker);
    const callback = vi.fn();
    player.requestVideoFrameCallback(callback);
    const frame = fakeFrame(0);
    worker.emit({ type: "frame", generation: worker.generation, frame });
    await settle();
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_presentation_failed" }),
    );
    expect(presenter.stop).toHaveBeenCalled();
    expect(events).not.toContain("loadeddata");
    expect(callback).not.toHaveBeenCalled();
    expect(player.getVideoPlaybackQuality().totalVideoFrames).toBe(0);
    player.destroy();
    expect(frame.close).toHaveBeenCalledTimes(1);
    expect(presenter.destroy).toHaveBeenCalled();
  });

  function pendingDraws({ presenter } = fakePresenter()) {
    const pending: Array<(error: string | null) => void> = [];
    presenter.draw.mockImplementation((_picture, _size, _viewport, validate) => {
      if (!validate) return true;
      pending.push(validate);
      return "validating";
    });
    return pending;
  }

  it("redraws a paused first picture resized during GPU validation", async () => {
    let resize!: (entries: unknown[]) => void;
    vi.stubGlobal(
      "ResizeObserver",
      class {
        constructor(callback: typeof resize) {
          resize = callback;
        }
        observe() {}
        disconnect() {}
      },
    );
    const gpu = fakePresenter();
    const pending = pendingDraws(gpu);
    const { player, worker } = hdrPlayer("hdr");
    await open(worker);
    feed(worker, 0.2);
    await settle();
    resize([{ devicePixelContentBoxSize: [{ inlineSize: 1280, blockSize: 720 }] }]);
    pending[0]!(null);
    expect(gpu.presenter.draw.mock.lastCall![2].devicePixels).toEqual({ width: 1280, height: 720 });
    expect(player.getVideoPlaybackQuality().totalVideoFrames).toBe(1);
    player.destroy();
  });

  it("holds the last validated picture if a newer seek returns no video", async () => {
    const gpu = fakePresenter();
    const pending = pendingDraws(gpu);
    const { player, worker } = hdrPlayer("hdr");
    await open(worker);
    feed(worker, 0.2);
    await settle();
    pending[0]!(null);
    player.seek(1);
    feed(worker, 0.2, 1);
    await settle();
    player.seek(10);
    worker.emit({ type: "video-ended", generation: worker.generation });
    pending[1]!("superseded");
    await settle();
    expect(player.seeking).toBe(false);
    expect(gpu.presenter.draw.mock.lastCall![0].timestamp).toBe(0);
    const raf = vi.spyOn(globalThis, "requestAnimationFrame");
    await vi.advanceTimersByTimeAsync(500);
    expect(raf).not.toHaveBeenCalled();
    player.destroy();
  });

  it("does not announce a first picture that fails GPU validation", async () => {
    const pending = pendingDraws();
    const { player, worker, onOutput, onFailure } = hdrPlayer("hdr");
    await open(worker);
    const callback = vi.fn();
    player.requestVideoFrameCallback(callback);
    const first = fakeFrame(0);
    worker.emit({ type: "frame", generation: worker.generation, frame: first });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    await settle();
    expect(player.readyState).toBe(1);
    expect(pending).toHaveLength(1);
    pending[0]!("Invalid BindGroup");
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_presentation_failed" }),
    );
    expect(events).not.toContain("canplay");
    expect(onOutput).not.toHaveBeenCalled();
    expect(callback).not.toHaveBeenCalled();
    expect(player.getVideoPlaybackQuality().totalVideoFrames).toBe(0);
    player.destroy();
    expect(first.close).toHaveBeenCalledOnce();
  });

  it("only accepts the validation of the current seek and pipelines later pictures", async () => {
    const pending = pendingDraws();
    const { player, worker, onOutput, onFailure } = hdrPlayer("hdr");
    await open(worker);
    const callback = vi.fn();
    player.requestVideoFrameCallback(callback);
    feed(worker, 0.2);
    await settle();
    player.seek(3);
    feed(worker, 0.2, 3);
    await settle();
    expect(player.seeking).toBe(true);
    pending[0]!("superseded");
    expect(onFailure).not.toHaveBeenCalled();
    expect(callback).not.toHaveBeenCalled();
    pending[1]!(null);
    await settle();
    expect(player.seeking).toBe(false);
    expect(onOutput).toHaveBeenCalledOnce();
    expect(callback).toHaveBeenCalledExactlyOnceWith(
      expect.any(Number),
      expect.objectContaining({ mediaTime: 3 }),
    );
    await player.play();
    await vi.advanceTimersByTimeAsync(100);
    expect(player.getVideoPlaybackQuality().totalVideoFrames).toBeGreaterThan(1);
    player.destroy();
  });

  it("waits for a successful first draw after GPU loss before declaring playback ready", async () => {
    const gpu = fakePresenter();
    gpu.presenter.draw.mockReturnValue(false);
    const { player, worker, onOutput } = hdrPlayer("hdr");
    await open(worker, true);
    const callback = vi.fn();
    player.requestVideoFrameCallback(callback);
    const first = fakeFrame(0);
    worker.emit({ type: "frame", generation: worker.generation, frame: first });
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0.04) });
    worker.emit({ type: "audio-buffered", generation: worker.generation });
    await settle();
    expect(player.readyState).toBe(1);
    expect(onOutput).not.toHaveBeenCalled();
    expect(callback).not.toHaveBeenCalled();
    expect(first.close).not.toHaveBeenCalled();
    gpu.presenter.draw.mockReturnValue(true);
    gpu.events().onRestored();
    await settle();
    expect(player.readyState).toBe(4);
    expect(callback).toHaveBeenCalledExactlyOnceWith(
      expect.any(Number),
      expect.objectContaining({ mediaTime: 0 }),
    );
    expect(player.getVideoPlaybackQuality().totalVideoFrames).toBe(1);
    player.seek(2);
    feed(worker, 0.2, 2);
    await settle();
    // The six-channel source is mixed to this browser's stereo output.
    expect(onOutput).toHaveBeenCalledExactlyOnceWith({ dynamicRange: "hdr", audioChannels: 2 });
    player.destroy();
    expect(first.close).toHaveBeenCalledTimes(1);
  });

  it("fails over when the presenter reports a failure it found later", async () => {
    const { presenter, events } = fakePresenter();
    const { player, worker, onFailure } = hdrPlayer();
    await open(worker);
    events().onFailure("Drawing a frame failed: Invalid BindGroup");
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({
        classification: "browser_engine_presentation_failed",
        message: "Drawing a frame failed: Invalid BindGroup",
      }),
    );
    // A rebuild still in flight must not start anything for a failed engine.
    expect(presenter.stop).toHaveBeenCalled();
    player.destroy();
  });

  it("draws the picture on screen again once a lost device is replaced", async () => {
    const { presenter, events } = fakePresenter();
    const { player, worker, onOutput } = hdrPlayer();
    await open(worker);
    const picture = fakeFrame(0);
    worker.emit({ type: "frame", generation: worker.generation, frame: picture });
    await settle();
    const draws = presenter.draw.mock.calls.length;
    expect(draws).toBeGreaterThan(0);
    events().onRestored();
    expect(presenter.draw).toHaveBeenCalledTimes(draws + 1);
    expect(presenter.draw.mock.calls[draws]![0]).toMatchObject({ kind: "frame", frame: picture });
    expect(onOutput).toHaveBeenCalledExactlyOnceWith({ dynamicRange: "sdr", audioChannels: null });
    player.destroy();
  });

  it("fails over when redrawing a paused picture fails", async () => {
    const { presenter, events } = fakePresenter();
    const { player, worker, onFailure } = hdrPlayer();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await settle();
    presenter.draw.mockImplementation(() => {
      throw new Error("lost");
    });
    events().onRestored();
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_presentation_failed" }),
    );
    player.destroy();
  });

  it("restarts decoding after a video decoder error, as a media element would recover", async () => {
    // A hardware decoder dies with the GPU process; a new run opens a new one.
    const { player, worker, onFailure } = start();
    await open(worker);
    const decoderError = () =>
      worker.emit({
        type: "error",
        generation: worker.generation,
        classification: "browser_engine_video_decode_failed",
        message: "Decoder failure",
      });
    for (let restart = 1; restart <= MAX_DECODER_RESTARTS; restart++) {
      const before = worker.generation;
      events.length = 0;
      decoderError();
      // The dead run reporting again is the same failure, not another one.
      decoderError();
      expect(onFailure).not.toHaveBeenCalled();
      // The GPU process gets a moment to come back, longer each time.
      await vi.advanceTimersByTimeAsync(DECODER_RESTART_DELAY_MS * restart - 1);
      expect(worker.generation).toBe(before);
      await vi.advanceTimersByTimeAsync(1);
      expect(worker.generation).toBe(before + 1);
      expect(worker.posted[worker.posted.length - 1]).toMatchObject({ type: "start", position: 0 });
      // Not a seek: hooks that act on one (progress, Watch Together, subtitles) stay out of it.
      expect(events).not.toContain("seeking");
    }
    // A stream that keeps failing is broken itself: it fails over.
    decoderError();
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_video_decode_failed" }),
    );
    player.destroy();
  });

  it("reports a decoder restart as under way until the new run shows a picture", async () => {
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await settle();
    expect(player.decoderRecovering).toBe(false);
    worker.emit({
      type: "error",
      generation: worker.generation,
      classification: "browser_engine_video_decode_failed",
      message: "Decoder failure",
    });
    expect(player.decoderRecovering).toBe(true);
    await vi.advanceTimersByTimeAsync(DECODER_RESTART_DELAY_MS);
    expect(player.decoderRecovering).toBe(true);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await settle();
    await vi.advanceTimersByTimeAsync(50);
    expect(player.decoderRecovering).toBe(false);
    player.destroy();
  });

  it("fails over as a decode failure when the restarted decoder shows nothing", async () => {
    const { player, worker, onFailure } = start();
    await open(worker);
    worker.emit({
      type: "error",
      generation: worker.generation,
      classification: "browser_engine_video_decode_failed",
      message: "Decoder failure",
    });
    await vi.advanceTimersByTimeAsync(DECODER_RESTART_DELAY_MS);
    // A read failure here would reconnect to this same route instead.
    await vi.advanceTimersByTimeAsync(20_000);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_video_decode_failed" }),
    );
    player.destroy();
  });

  it("draws in a box of its own that replaces what an earlier session left", () => {
    const surface = document.createElement("div");
    surface.appendChild(document.createElement("canvas"));
    const player = new EnginePlayer({
      source: { ...source },
      surface,
      element,
      volume: 1,
      muted: false,
      onFailure: vi.fn(),
    });
    expect(surface.children).toHaveLength(1);
    expect(surface.querySelector("canvas")).toBeNull();
    player.destroy();
    expect(surface.children).toHaveLength(0);
  });

  it("redraws on a pixel ratio change where the browser cannot report device pixels", async () => {
    let onResize!: ResizeObserverCallback;
    vi.stubGlobal(
      "ResizeObserver",
      class {
        constructor(callback: ResizeObserverCallback) {
          onResize = callback;
        }
        observe() {}
        disconnect() {}
      },
    );
    const queries: Array<{ media: string; listener?: () => void }> = [];
    vi.stubGlobal("matchMedia", (media: string) => {
      const query: { media: string; listener?: () => void } = { media };
      queries.push(query);
      return {
        addEventListener: (_type: string, listener: () => void) => (query.listener = listener),
        removeEventListener: vi.fn(),
      };
    });
    const { player, worker } = start();
    await open(worker);
    worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(0) });
    await settle();
    // An entry without device pixels: the box size alone will not show a ratio change.
    onResize([{ contentRect: {} } as ResizeObserverEntry], {} as ResizeObserver);
    expect(queries).toHaveLength(1);
    const drawImage = vi.mocked(HTMLCanvasElement.prototype.getContext).mock.results[0]!.value
      .drawImage as ReturnType<typeof vi.fn>;
    const draws = drawImage.mock.calls.length;
    queries[0]!.listener!();
    expect(drawImage.mock.calls.length).toBe(draws + 1);
    // Re-armed for the next change.
    expect(queries).toHaveLength(2);
    player.destroy();
  });

  it("fails over at once on worker errors other than a decoder error", async () => {
    const { player, worker, onFailure } = start();
    await open(worker);
    worker.emit({
      type: "error",
      generation: worker.generation,
      classification: "browser_engine_audio_decode_failed",
      message: "bad audio",
    });
    expect(onFailure).toHaveBeenCalledTimes(1);
    player.destroy();
  });

  it("closes queued frames and the worker on destroy", async () => {
    const { player, worker } = start();
    await open(worker);
    const queued = fakeFrame(0);
    worker.emit({ type: "frame", generation: worker.generation, frame: queued });
    player.destroy();
    expect(queued.close).toHaveBeenCalled();
    expect(worker.posted[worker.posted.length - 1]).toMatchObject({ type: "close" });
  });
});
