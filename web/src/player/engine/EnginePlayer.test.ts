import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EngineAudioOutput } from "./audioOutput";
import { DECODER_RESTART_DELAY_MS, EnginePlayer, MAX_DECODER_RESTARTS } from "./EnginePlayer";
import { DEFAULT_PICTURE_COLOR } from "./pictureColor";
import { HDRPresenter, type PresenterEvents } from "./renderers";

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
  onmessage: ((event: MessageEvent<WorkerToPageMessage>) => void) | null = null;
  onerror: ((event: ErrorEvent) => void) | null = null;
  constructor() {
    FakeWorker.last = this;
  }
  postMessage(message: PageToWorkerMessage) {
    this.posted.push(message);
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

  function start(onFailure = vi.fn(), muted = false) {
    const player = new EnginePlayer({
      source: { ...source },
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

  it("reports a wait for as long as the picture stands still", async () => {
    audioOutput.resumes = true;
    audioOutput.state = "suspended";
    audioOutput.contextTime = 0.8;
    const { player, worker } = start();
    await open(worker, true);
    const { generation } = worker;
    worker.emit({ type: "frame", generation, frame: fakeFrame(0) });
    worker.emit({ type: "frame", generation, frame: fakeFrame(0.04) });
    worker.emit({ type: "audio-buffered", generation });
    await settle();
    await player.play();
    const seen: [string, number][] = [];
    for (const type of ["waiting", "playing"]) {
      element.addEventListener(type, () => seen.push([type, player.currentTime]));
    }
    const worklet = player as unknown as { onWorklet(message: unknown): void };
    const clock = { type: "clock", generation, advancing: true };
    worklet.onWorklet({ ...clock, contextTime: 0, mediaTime: 0 });
    // 200 ms of the audio before the underrun is still on its way out.
    worklet.onWorklet({ type: "underrun", generation, contextTime: 1, mediaTime: 1 });
    await settle();
    expect(seen).toEqual([]);
    audioOutput.contextTime = 1;
    await settle();
    expect(seen).toEqual([["waiting", 1]]);
    // New audio is rendered, but not heard yet.
    worklet.onWorklet({ ...clock, contextTime: 3, mediaTime: 1 });
    audioOutput.contextTime = 2.9;
    await settle();
    expect(seen).toHaveLength(1);
    // It is too little to last until the next check.
    worklet.onWorklet({ type: "underrun", generation, contextTime: 3.02, mediaTime: 1.02 });
    audioOutput.contextTime = 3.1;
    await settle();
    expect(seen).toEqual([
      ["waiting", 1],
      ["playing", 1.02],
      ["waiting", 1.02],
    ]);
    worklet.onWorklet({ ...clock, contextTime: 4, mediaTime: 1.02 });
    audioOutput.contextTime = 4;
    await settle();
    expect(seen.slice(3)).toEqual([["playing", 1.02]]);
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

  it("reports when no picture arrives in time", async () => {
    const onFailure = vi.fn();
    const { player } = start(onFailure);
    await vi.advanceTimersByTimeAsync(20_001);
    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_startup_timeout" }),
    );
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

  /** Frames for the first `seconds` of the current run, with audio buffered. */
  function feed(worker: FakeWorker, seconds: number, from = 0) {
    for (let time = from; time < from + seconds; time += 0.04) {
      worker.emit({ type: "frame", generation: worker.generation, frame: fakeFrame(time) });
    }
    worker.emit({ type: "audio-buffered", generation: worker.generation });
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

  it("closes queued frames and the worker on destroy", async () => {
    const { player, worker } = start();
    await open(worker);
    const queued = fakeFrame(0);
    worker.emit({ type: "frame", generation: worker.generation, frame: queued });
    player.destroy();
    expect(queued.close).toHaveBeenCalled();
    expect(worker.posted[worker.posted.length - 1]).toMatchObject({ type: "close" });
  });

  it("prewarms audio during open and reuses it on matching ready, or replaces it on mismatch", async () => {
    const audioCreate = vi.mocked(EngineAudioOutput.create);
    audioCreate.mockClear();

    const player = new EnginePlayer({
      source: { ...source, audio: { ordinal: 0, codec: "ac3", channels: 6 } },
      surface: document.createElement("div"),
      element,
      volume: 1,
      muted: false,
      onFailure: vi.fn(),
    });
    player.load();
    const worker = FakeWorker.last!;
    // AudioWorklet setup starts concurrently with worker open before ready arrives.
    expect(audioCreate).toHaveBeenCalledTimes(1);
    expect(audioCreate).toHaveBeenCalledWith(48_000, 6, expect.any(Function), expect.any(Function));

    await open(worker, true);
    // Matching sample rate and channels reuses the prewarmed output without a second create.
    expect(audioCreate).toHaveBeenCalledTimes(1);
    expect(worker.posted.some((m) => m.type === "audio-output")).toBe(true);
    player.destroy();

    // When the track's real sample rate differs from 48 kHz, discard the prewarm and recreate.
    audioCreate.mockClear();
    const prewarmedClose = vi.fn();
    audioCreate.mockResolvedValueOnce({
      context: { state: "suspended", sampleRate: 48_000 },
      channels: 2,
      connect: () => new MessageChannel().port2,
      setGeneration: vi.fn(),
      setPlaying: vi.fn(),
      setRate: vi.fn(),
      setVolume: vi.fn(),
      resume: vi.fn(async () => true),
      audibleContextTime: () => 0,
      close: prewarmedClose,
    } as unknown as EngineAudioOutput);

    const player44 = new EnginePlayer({
      source: { ...source, audio: { ordinal: 0, codec: "aac", channels: 2 } },
      surface: document.createElement("div"),
      element,
      volume: 1,
      muted: false,
      onFailure: vi.fn(),
    });
    player44.load();
    const worker44 = FakeWorker.last!;
    await settle();
    worker44.emit({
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
        },
        audio: { sampleRate: 44_100, channels: 2 },
      },
    });
    await settle();
    expect(prewarmedClose).toHaveBeenCalledTimes(1);
    expect(audioCreate).toHaveBeenCalledTimes(2);
    expect(audioCreate).toHaveBeenLastCalledWith(
      44_100,
      2,
      expect.any(Function),
      expect.any(Function),
    );
    player44.destroy();
  });

  it("starts decoding while HDRPresenter and AudioWorklet initialize and presents buffered frames once ready", async () => {
    let resolvePresenter!: (renderer: HDRPresenter) => void;
    const presenter = { draw: vi.fn(() => true), stop: vi.fn(), destroy: vi.fn() };
    vi.spyOn(HDRPresenter, "create").mockImplementation(
      () => new Promise<HDRPresenter>((resolve) => (resolvePresenter = resolve)),
    );

    const audioCreate = vi.mocked(EngineAudioOutput.create);
    let resolveAudio!: (output: EngineAudioOutput) => void;
    audioCreate.mockImplementationOnce(
      () => new Promise<EngineAudioOutput>((resolve) => (resolveAudio = resolve)),
    );

    const { player, worker, onFailure } = hdrPlayer("hdr");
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
          transfer: "pq",
        },
        audio: { sampleRate: 48_000, channels: 6 },
      },
    });

    // Worker receives `start` immediately before either HDRPresenter or AudioWorklet resolves.
    expect(worker.posted.some((m) => m.type === "start")).toBe(true);
    const frame0 = fakeFrame(0);
    const frame1 = fakeFrame(0.04);
    worker.emit({ type: "frame", generation: worker.generation, frame: frame0 });
    worker.emit({ type: "frame", generation: worker.generation, frame: frame1 });
    expect(presenter.draw).not.toHaveBeenCalled();

    // Finish both subsystems in parallel; audio-output is sent and buffered frames draw cleanly.
    resolveAudio({
      context: { state: "suspended", sampleRate: 48_000 },
      channels: 6,
      connect: () => new MessageChannel().port2,
      setGeneration: vi.fn(),
      setPlaying: vi.fn(),
      setRate: vi.fn(),
      setVolume: vi.fn(),
      resume: vi.fn(async () => true),
      audibleContextTime: () => 0,
      close: vi.fn(),
    } as unknown as EngineAudioOutput);
    resolvePresenter(presenter as unknown as HDRPresenter);
    worker.emit({ type: "audio-buffered", generation: worker.generation });
    await settle();

    expect(onFailure).not.toHaveBeenCalled();
    expect(worker.posted.some((m) => m.type === "audio-output")).toBe(true);
    expect(presenter.draw).toHaveBeenCalled();
    expect(player.readyState).toBe(4);
    player.destroy();
  });

  it("closes early buffered frames and late-resolving resources cleanly when HDRPresenter fails", async () => {
    let rejectPresenter!: (error: Error) => void;
    vi.spyOn(HDRPresenter, "create").mockImplementation(
      () => new Promise<HDRPresenter>((_resolve, reject) => (rejectPresenter = reject)),
    );
    const audioCreate = vi.mocked(EngineAudioOutput.create);
    let resolveAudio!: (output: EngineAudioOutput) => void;
    const lateAudioClose = vi.fn();
    audioCreate.mockImplementationOnce(
      () => new Promise<EngineAudioOutput>((resolve) => (resolveAudio = resolve)),
    );

    const { player, worker, onFailure } = hdrPlayer("hdr");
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
          transfer: "pq",
        },
        audio: { sampleRate: 48_000, channels: 6 },
      },
    });
    const earlyFrame = fakeFrame(0);
    worker.emit({ type: "frame", generation: worker.generation, frame: earlyFrame });

    rejectPresenter(new Error("WebGPU shader compile failed"));
    await settle();

    expect(onFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "browser_engine_presentation_failed" }),
    );
    expect(earlyFrame.close).toHaveBeenCalledTimes(1);
    expect(worker.posted.some((m) => m.type === "close")).toBe(true);

    // Late-resolving audio closes immediately without leaking an AudioContext.
    resolveAudio({
      context: { state: "suspended", sampleRate: 48_000 },
      channels: 6,
      connect: () => new MessageChannel().port2,
      setGeneration: vi.fn(),
      setPlaying: vi.fn(),
      setRate: vi.fn(),
      setVolume: vi.fn(),
      resume: vi.fn(async () => true),
      audibleContextTime: () => 0,
      close: lateAudioClose,
    } as unknown as EngineAudioOutput);
    await settle();
    expect(lateAudioClose).toHaveBeenCalledTimes(1);
    player.destroy();
  });
});
