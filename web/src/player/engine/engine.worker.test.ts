import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { PageToWorkerMessage, WorkerToPageMessage } from "./protocol";
import type { EngineSourceSpec } from "./source";

interface Packet {
  timestamp: number;
  duration: number;
  type: "key" | "delta";
  data: Uint8Array;
  /** An IDR, the only H.264 key Mediabunny verifies on Chromium. */
  idr?: boolean;
}

/** A file whose packets start at 10 s, one key packet per second. */
const FIRST_TIMESTAMP = 10;
const closedGop: Packet[] = Array.from({ length: 12 }, (_, second) => ({
  timestamp: FIRST_TIMESTAMP + second,
  duration: 1,
  type: "key" as const,
  data: new Uint8Array(1),
}));
const file = vi.hoisted(() => ({
  packets: [] as Packet[],
  description: undefined as Uint8Array | undefined,
  transfer: undefined as string | undefined,
  firstFrame: null as VideoFrame | null,
  secondVideo: false,
  hevc: null as [number, number] | null,
  audio: null as { codec: string | null; id?: string; packets?: Packet[] } | null,
  keyLookups: [] as number[],
  /** Holds the next key lookup until the range reader's seek rejects it. */
  holdNextLookup: false,
  held: null as ((error: unknown) => void) | null,
  lookupErrors: [] as unknown[],
  /** The options of the latest `CustomSource` the worker built. */
  customSourceOptions: null as Record<string, unknown> | null,
}));
/** The range reader's cancellation error, shared by the fake reader and the assertions. */
const READ_CANCELLED = vi.hoisted(() => new Error("The read was cancelled by a seek"));
const openSoftware = vi.hoisted(() => vi.fn());
vi.mock("./softwareHEVC", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./softwareHEVC")>()),
  openSoftwareHEVC: openSoftware,
}));

/** One length-prefixed (4-byte) access unit from NAL units. */
function accessUnit(...nals: number[][]): Uint8Array {
  const bytes: number[] = [];
  for (const nal of nals) bytes.push(0, 0, 0, nal.length, ...nal);
  return new Uint8Array(bytes);
}
const IDR_SLICE = [0x65, 0x88];
const NON_IDR_SLICE = [0x41, 0x9a];
/** SEI recovery point: recovery_frame_cnt 0, exact match, no broken link. */
const RECOVERY_POINT_SEI = [0x06, 0x06, 0x01, 0xc4, 0x80];
/** avcC record with 4-byte NAL lengths. */
const AVCC = new Uint8Array([1, 0x64, 0, 0x28, 0xff, 0xe0, 0]);

/**
 * A Blu-ray-style open-GOP stream: an IDR only at the start, then I-frames
 * with a recovery point that the container marks as keys. A picture after
 * each I-frame in decode order, behind one that shows after it, shows before
 * the I-frame and references the GOP before it.
 */
const openGop: Packet[] = (() => {
  const out: Packet[] = [];
  const add = (seconds: number, type: Packet["type"], data: Uint8Array, idr = false) =>
    out.push({ timestamp: FIRST_TIMESTAMP + seconds, duration: 0.5, type, data, idr });
  add(0, "key", accessUnit(IDR_SLICE), true);
  for (let t = 0.5; t < 3; t += 0.5) add(t, "delta", accessUnit(NON_IDR_SLICE));
  for (const gop of [3, 6]) {
    add(gop, "key", accessUnit(RECOVERY_POINT_SEI, NON_IDR_SLICE));
    add(gop + 0.5, "delta", accessUnit(NON_IDR_SLICE));
    add(gop - 0.5, "delta", accessUnit(NON_IDR_SLICE));
    for (let t = gop + 1; t < gop + 3; t += 0.5) add(t, "delta", accessUnit(NON_IDR_SLICE));
  }
  return out;
})();

vi.mock("mediabunny", () => {
  class Input {
    async getVideoTracks() {
      const first = {
        getDecoderConfig: async () => ({
          codec: file.hevc ? "hvc1.1.6.L90.B0" : "avc1.640028",
          description: file.hevc ? new Uint8Array(23) : file.description,
          colorSpace: { transfer: file.transfer },
        }),
        getCodec: async () => (file.hevc ? "hevc" : "avc"),
        getInternalCodecId: async () => (file.hevc ? "hvc1" : "avc1"),
        getCodedWidth: async () => file.hevc?.[0] ?? 320,
        getCodedHeight: async () => file.hevc?.[1] ?? 180,
        getDisplayWidth: async () => 320,
        getDisplayHeight: async () => 180,
        getRotation: async () => 0,
        getFlip: async () => false,
      };
      return file.secondVideo ? [first, { ...first, getCodedWidth: async () => 640 }] : [first];
    }
    async getPrimaryVideoTrack() {
      return (await this.getVideoTracks()).at(-1);
    }
    async getAudioTracks() {
      if (!file.audio) return [];
      const audio = file.audio;
      return [
        {
          getCodec: async () => audio.codec,
          getInternalCodecId: async () => audio.id,
          getSampleRate: async () => (audio.id === "mlpa" ? 48_000 / 65_536 : 48_000),
          getNumberOfChannels: async () => 6,
          audio: true,
        },
      ];
    }
    async getFirstTimestamp() {
      return FIRST_TIMESTAMP;
    }
    async computeDuration() {
      return FIRST_TIMESTAMP + 12;
    }
  }
  class EncodedPacketSink {
    constructor(private track: { audio?: boolean }) {}

    async getPacket() {
      return file.audio?.packets?.[0];
    }
    async getFirstPacket() {
      return file.audio?.packets?.[0] ?? null;
    }
    async getKeyPacket(timestamp: number, options?: { verifyKeyPackets?: boolean }) {
      file.keyLookups.push(timestamp);
      if (file.holdNextLookup) {
        file.holdNextLookup = false;
        try {
          await new Promise((_, reject) => (file.held = reject));
        } catch (error) {
          file.lookupErrors.push(error);
          throw error;
        }
      }
      // On Chromium, Mediabunny verifies only IDR slices as H.264 keys.
      const verified = options?.verifyKeyPackets === true && file.description !== undefined;
      return (
        [...file.packets]
          .reverse()
          .find(
            (packet) =>
              packet.type === "key" &&
              packet.timestamp <= timestamp &&
              (!verified || packet.idr === true),
          ) ?? null
      );
    }
    async getFirstKeyPacket(options?: { verifyKeyPackets?: boolean }) {
      let key = file.packets.find((packet) => packet.type === "key") ?? null;
      // Verified, it walks forward key by key to an IDR, as on Chromium.
      if (options?.verifyKeyPackets === true && file.description !== undefined) {
        while (key && !key.idr) key = await this.getNextKeyPacket(key);
      }
      return key;
    }
    async getNextKeyPacket(after: Packet) {
      file.keyLookups.push(after.timestamp);
      const keys = file.packets.filter((packet) => packet.type === "key");
      return keys[keys.indexOf(after) + 1] ?? null;
    }
    async *packets(start: Packet) {
      const packets = this.track.audio ? file.audio!.packets! : file.packets;
      yield* packets.slice(packets.indexOf(start));
    }
  }
  return {
    ALL_FORMATS: [],
    Input,
    EncodedPacketSink,
    UrlSource: class {},
    CustomSource: class {
      constructor(options: Record<string, unknown>) {
        file.customSourceOptions = options;
      }
    },
  };
});
/**
 * A reader that opens ranged and, as the real one errors its streams, rejects the held read at
 * `seek()` with its cancellation error, then resolves one macrotask later.
 */
vi.mock("./rangeReader", () => ({
  READ_CANCELLED,
  RangeReader: class {
    async open() {
      return { mode: "ranged", size: 1 };
    }
    seek() {
      file.held?.(READ_CANCELLED);
      file.held = null;
      return new Promise<void>((resolve) => setTimeout(resolve, 0));
    }
    dispose() {}
  },
}));
vi.mock("./wasm/silo-audio-decoders.wasm?url", () => ({ default: "" }));

describe("engine worker", () => {
  beforeEach(() => {
    file.packets = closedGop;
    file.description = undefined;
    file.transfer = undefined;
    file.firstFrame = null;
    file.secondVideo = false;
    file.hevc = null;
    openSoftware.mockReset();
    file.audio = null;
    file.keyLookups = [];
    file.holdNextLookup = false;
    file.held = null;
    file.lookupErrors = [];
    file.customSourceOptions = null;
  });

  afterEach(() => {
    if (file.audio || file.hevc) vi.resetModules();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  /**
   * Records the player time of each chunk decoded, one list per decoder.
   * A decoder whose first chunk is at `rejectFrom` fails on its second, as
   * Chrome's does when a picture references the GOP before the start; with
   * `outputFirst` it decodes the first picture before failing. With
   * `throwFirst` it throws a DataError from `decode()` on the first chunk
   * instead, as Chrome does where a recovery point is not a key.
   */
  function stubDecoder(rejectFrom?: number, outputFirst = false, throwFirst = false): number[][] {
    const decoded: number[][] = [];
    vi.stubGlobal(
      "VideoDecoder",
      class {
        static isConfigSupported = async () => ({ supported: true });
        state = "configured";
        decodeQueueSize = 0;
        private chunks: number[] = [];
        constructor(
          private init: {
            output: (frame: { timestamp: number; duration: number | null; close(): void }) => void;
            error: (error: Error) => void;
          },
        ) {
          decoded.push(this.chunks);
        }
        configure() {}
        addEventListener() {}
        decode(chunk: { timestamp: number }) {
          this.chunks.push(chunk.timestamp / 1e6);
          if (this.chunks.length === 1 && file.firstFrame) this.init.output(file.firstFrame);
          if (throwFirst && this.chunks.length === 1 && this.chunks[0] === rejectFrom) {
            throw new DOMException("Not a key frame.", "DataError");
          }
          if (this.chunks.length === 2 && this.chunks[0] === rejectFrom) {
            if (outputFirst) {
              this.init.output({ timestamp: this.chunks[0]! * 1e6, duration: 0, close() {} });
            }
            this.state = "closed";
            this.init.error(new Error("Decoding error."));
          }
        }
        flush = async () => {};
        close() {}
      },
    );
    vi.stubGlobal(
      "EncodedVideoChunk",
      class {
        timestamp: number;
        constructor(init: { timestamp: number }) {
          this.timestamp = init.timestamp;
        }
      },
    );
    return decoded;
  }

  const defaultVideo = {
    codec: "h264",
    width: 320,
    height: 180,
    transfer: "sdr",
    stripDolbyVision: false,
  } as const;

  async function openWorker(spec: Partial<EngineSourceSpec> = {}) {
    const posted: WorkerToPageMessage[] = [];
    vi.spyOn(self, "postMessage").mockImplementation((message) =>
      posted.push(message as WorkerToPageMessage),
    );
    await import("./engine.worker");
    const send = (data: PageToWorkerMessage) =>
      (self.onmessage as (event: MessageEvent) => void)({ data } as MessageEvent);

    send({
      type: "open",
      source: {
        url: "/stream",
        headers: {},
        container: "mkv",
        durationSeconds: null,
        startSeconds: 0,
        video: defaultVideo,
        audio: null,
        ...spec,
      },
    });
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "ready" || m.type === "error")).toBe(true),
    );
    return { posted, send };
  }

  function waitForVideoEnd(posted: WorkerToPageMessage[], generation: number) {
    return vi.waitFor(() => expect(posted).toContainEqual({ type: "video-ended", generation }));
  }

  it("drops the HEVC hardware preference when restarting a failed decoder", async () => {
    file.hevc = [320, 180];
    stubDecoder(0);
    const configured = vi.spyOn(VideoDecoder.prototype, "configure");
    const { posted, send } = await openWorker({ video: { ...defaultVideo, codec: "hevc" } });
    send({ type: "start", generation: 1, position: 0 });
    await vi.waitFor(() => expect(posted.some((m) => m.type === "error")).toBe(true));
    expect(configured.mock.calls[0]?.[0].hardwareAcceleration).toBe("prefer-hardware");
    send({ type: "start", generation: 2, position: 2 });
    await waitForVideoEnd(posted, 2);
    expect(configured.mock.lastCall?.[0].hardwareAcceleration).not.toBe("prefer-hardware");
  });

  it("uses the planned first stream even when a larger secondary stream ranks higher", async () => {
    file.secondVideo = true;
    stubDecoder();
    const { posted } = await openWorker();
    expect(posted.find((m) => m.type === "ready")).toMatchObject({
      info: { video: { codedWidth: 320 } },
    });
  });

  describe("software HEVC", () => {
    const video = { ...defaultVideo, codec: "hevc", softwareHEVC: true };

    beforeEach(() => {
      file.hevc = [320, 180];
      stubDecoder();
    });

    function picture(timestamp: number, duration: number) {
      return { kind: "frame", frame: { timestamp, duration, close: vi.fn() } };
    }

    it("returns only the last picture when software resumes in an audio tail", async () => {
      const a = picture(10_000_000, 1_000_000);
      const b = picture(11_000_000, 1_000_000);
      openSoftware.mockResolvedValue({ decode: () => [], flush: () => [a, b], close: vi.fn() });
      const { posted, send } = await openWorker({ video });
      send({ type: "start", generation: 1, position: 12 });
      await waitForVideoEnd(posted, 1);
      expect(posted.filter((m) => m.type === "frame").map((m) => m.frame)).toEqual([b.frame]);
      expect(a.frame.close).toHaveBeenCalledOnce();
    });

    it("refuses a track whose dimensions differ from the approved plan", async () => {
      const { posted } = await openWorker({ video: { ...video, width: 300 } });
      expect(posted.find((m) => m.type === "error")).toMatchObject({
        classification: "browser_engine_video_unsupported",
      });
    });

    it("drains a padded 4K stream under frame credits and abandons the old decoder on seek", async () => {
      file.hevc = [3840, 2176];
      const close = vi.fn();
      let copies = 0;
      openSoftware
        .mockResolvedValueOnce({
          decode: () => [],
          *flush() {
            while (copies < 12) yield picture(copies++ * 1_000_000, 1_000_000);
          },
          close,
        })
        .mockResolvedValueOnce({
          decode: () => [],
          flush: () => [picture(10_000_000, 1_000_000), picture(11_000_000, 1_000_000)],
          close: vi.fn(),
        });
      const { posted, send } = await openWorker({
        video: { ...video, width: 3840, height: 2160, threadedHEVC: true },
      });
      expect(posted[0]?.type).toBe("ready");
      send({ type: "start", generation: 1, position: 0 });
      const frames = () => posted.filter((m) => m.type === "frame");
      await vi.waitFor(() => expect(frames()).toHaveLength(6));
      send({ type: "start", generation: 2, position: 11 });
      await waitForVideoEnd(posted, 2);
      expect(close).toHaveBeenCalledOnce();
      expect(copies).toBe(6);
      expect(frames()).toHaveLength(7);
      expect(frames().at(-1)).toMatchObject({
        generation: 2,
        frame: { timestamp: 11_000_000, duration: 1_000_000 },
      });
      expect(posted.some((m) => m.type === "video-ended" && m.generation === 1)).toBe(false);
    });

    it.each(["corrupt", "empty", "over 30 fps", "sustained overload", "slow warmup"])(
      "checks the software decode budget for %s",
      async (reason) => {
        let now = 0;
        vi.spyOn(performance, "now").mockImplementation(() => now);
        const fps = reason === "over 30 fps" ? 60 : 24;
        file.packets = Array.from({ length: 40 }, (_, index) => ({
          timestamp: FIRST_TIMESTAMP + index / fps,
          duration: 1 / fps,
          type: index === 0 ? "key" : "delta",
          data: new Uint8Array(1),
        }));
        openSoftware.mockResolvedValue({
          decode: (_data: Uint8Array, pts: number, duration: number) => {
            if (reason === "corrupt") throw new Error("broken packet");
            if (reason === "sustained overload" || (reason === "slow warmup" && pts < 800_000))
              now += 50;
            return reason === "empty" ? [] : [picture(pts, duration)];
          },
          flush: () => [],
          close: vi.fn(),
        });
        const { posted, send } = await openWorker({ video });
        // All pictures are preroll, so the worker can hit a limit without waiting on the page.
        send({ type: "start", generation: 1, position: 2 });
        await vi.waitFor(() =>
          expect(posted.some((m) => m.type === "error" || m.type === "video-ended")).toBe(true),
        );
        const expected =
          reason === "slow warmup" ? [] : [{ classification: "browser_engine_video_unsupported" }];
        expect(posted.filter((m) => m.type === "error")).toMatchObject(expected);
        expect(posted.some((m) => m.type === "video-ended")).toBe(!expected.length);
      },
    );
  });

  it("rejects an unexpected base codec instead of stripping Dolby Vision from the wrong track", async () => {
    stubDecoder();
    const { posted } = await openWorker({
      video: { ...defaultVideo, codec: "hevc", transfer: "pq", stripDolbyVision: true },
    });
    expect(posted.find((m) => m.type === "error")).toMatchObject({
      classification: "browser_engine_video_unsupported",
    });
  });

  it("recovers HLG from the track before retagging an unknown HDR transfer", async () => {
    file.transfer = "hlg";
    stubDecoder();
    const { posted } = await openWorker({
      video: { ...defaultVideo, transfer: "pq", transferUnknown: true },
    });
    expect(posted.find((m) => m.type === "ready")).toMatchObject({
      info: { video: { transfer: "hlg" } },
    });
  });

  it("does not guess PQ for HDR output when neither the plan nor the stream identifies it", async () => {
    stubDecoder();
    const { posted } = await openWorker({
      video: { ...defaultVideo, transfer: "pq", transferUnknown: true, output: "hdr" },
    });
    expect(posted.find((m) => m.type === "error")).toMatchObject({
      classification: "browser_engine_video_unsupported",
    });
  });

  it("keeps the full-range flag with the original high-bit-depth planes", async () => {
    file.firstFrame = {
      format: "I420P10",
      visibleRect: { width: 5, height: 3 },
      colorSpace: { fullRange: true },
      timestamp: 0,
      copyTo: async () => [],
      close() {},
    } as unknown as VideoFrame;
    stubDecoder();
    const { posted, send } = await openWorker({
      video: { ...defaultVideo, transfer: "pq" },
    });
    send({ type: "start", generation: 0, position: 0 });
    await vi.waitFor(() => expect(posted.some((m) => m.type === "video-ended")).toBe(true));
    expect(posted.find((m) => m.type === "planes")).toMatchObject({
      planes: { fullRange: true, bitDepth: 10, chromaWidth: 3, chromaHeight: 2 },
    });
  });

  it("recognizes TrueHD in MP4 when the demuxer exposes only the mlpa sample entry", async () => {
    file.audio = { codec: null, id: "mlpa" };
    stubDecoder();
    const { posted } = await openWorker({
      container: "mp4",
      audio: { ordinal: 0, codec: "truehd", channels: 6 },
    });
    expect(posted.find((m) => m.type === "ready")).toMatchObject({
      info: { audio: { channels: 6, sampleRate: 48_000 } },
    });
  });

  it("fails over when selected audio packets yield no playable PCM", async () => {
    file.audio = { codec: "pcm-s16", packets: [closedGop[0]!] };
    stubDecoder();
    const { posted, send } = await openWorker({
      audio: { ordinal: 0, codec: "pcm_s16le", channels: 6 },
    });
    const port = { postMessage: vi.fn() } as unknown as MessagePort;
    send({ type: "audio-output", port, channels: 6, sampleRate: 48_000 });
    send({ type: "start", generation: 0, position: 0 });
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "audio-ended" || m.type === "error")).toBe(true),
    );
    expect(posted.find((m) => m.type === "error")).toMatchObject({
      classification: "browser_engine_audio_decode_failed",
    });
  });

  it("plays a file that starts after zero from its first packet at position 0", async () => {
    const decoded = stubDecoder();
    const { posted, send } = await openWorker();
    // The container's end time is 22 s; the file itself lasts 12.
    expect(posted.find((m) => m.type === "ready")).toMatchObject({
      info: { durationSeconds: 12 },
    });

    send({ type: "start", generation: 0, position: 5 });
    await vi.waitFor(() => expect(posted.some((m) => m.type === "video-ended")).toBe(true));
    // Position 5 is 5 s into the file, and decoded pictures carry player time.
    expect(file.keyLookups).toEqual([15]);
    expect(decoded).toEqual([[5, 6, 7, 8, 9, 10, 11]]);
  });

  it("starts an open-GOP H.264 stream at the recovery point before the position", async () => {
    file.packets = openGop;
    file.description = AVCC;
    const decoded = stubDecoder();
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 1, position: 4 });
    await waitForVideoEnd(posted, 1);
    // Not walked back to the IDR at 0: the I-frame at 3 s is where decoding
    // starts. The picture at 2.5 s that follows it, even behind the one at
    // 3.5 s, references the GOP before and is never shown, so it is not
    // decoded; the one at 5.5 s belongs to a GOP that is being decoded and is.
    expect(decoded).toEqual([[3, 3.5, 4, 4.5, 5, 5.5, 6, 6.5, 5.5, 7, 7.5, 8, 8.5]]);
  });

  it("starts at the recovery point before when the decoder rejects the stream from one", async () => {
    file.packets = openGop;
    file.description = AVCC;
    const decoded = stubDecoder(6);
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 2, position: 7 });
    await waitForVideoEnd(posted, 2);
    expect(posted.some((m) => m.type === "error")).toBe(false);
    expect(decoded).toEqual([
      [6, 6.5],
      [3, 3.5, 4, 4.5, 5, 5.5, 6, 6.5, 5.5, 7, 7.5, 8, 8.5],
    ]);
  });

  it("starts at the first IDR when the decoder rejects the recovery point the file opens on", async () => {
    // A recording that opens on a recovery point, with its first IDR at 3 s.
    file.packets = Array.from({ length: 12 }, (_, frame) => ({
      timestamp: FIRST_TIMESTAMP + frame * 0.5,
      duration: 0.5,
      type: frame % 6 === 0 ? ("key" as const) : ("delta" as const),
      data: accessUnit(
        ...(frame === 0
          ? [RECOVERY_POINT_SEI, NON_IDR_SLICE]
          : [frame === 6 ? IDR_SLICE : NON_IDR_SLICE]),
      ),
      idr: frame === 6,
    }));
    file.description = AVCC;
    const decoded = stubDecoder(0);
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 11, position: 1 });
    await waitForVideoEnd(posted, 11);
    expect(posted.some((m) => m.type === "error")).toBe(false);
    expect(decoded).toEqual([
      [0, 0.5],
      [3, 3.5, 4, 4.5, 5, 5.5],
    ]);
  });

  it("starts at the recovery point before when decode() rejects the key from one", async () => {
    file.packets = openGop;
    file.description = AVCC;
    const decoded = stubDecoder(6, false, true);
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 8, position: 7 });
    await waitForVideoEnd(posted, 8);
    expect(posted.some((m) => m.type === "error")).toBe(false);
    expect(decoded).toEqual([[6], [3, 3.5, 4, 4.5, 5, 5.5, 6, 6.5, 5.5, 7, 7.5, 8, 8.5]]);
  });

  it("stops searching for a start when a newer run begins", async () => {
    file.packets = Array.from({ length: 120 }, (_, second) => ({
      timestamp: FIRST_TIMESTAMP + second * 0.5,
      duration: 0.5,
      type: "key" as const,
      data: accessUnit(NON_IDR_SLICE),
    }));
    file.description = AVCC;
    stubDecoder();
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 9, position: 59 });
    send({ type: "start", generation: 10, position: 59 });
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "error" && m.generation === 10)).toBe(true),
    );
    // The first run makes one lookup and stops; the second makes all 42.
    expect(file.keyLookups.length).toBe(43);
  });

  it("fails over when no key near the start of the file starts an H.264 stream", async () => {
    file.packets = Array.from({ length: 120 }, (_, second) => ({
      timestamp: FIRST_TIMESTAMP + second * 0.5,
      duration: 0.5,
      type: "key" as const,
      data: accessUnit(NON_IDR_SLICE),
    }));
    file.description = AVCC;
    stubDecoder();
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 12, position: 1 });
    await vi.waitFor(() =>
      expect(posted.find((m) => m.type === "error" && m.generation === 12)).toMatchObject({
        classification: "browser_engine_video_unsupported",
      }),
    );
    // Not to the end of the file: the forward search stops 20 s past the position.
    expect(Math.max(...file.keyLookups)).toBeLessThanOrEqual(FIRST_TIMESTAMP + 21);
  });

  it("fails over when no key packet before the position starts an H.264 stream", async () => {
    // I-frames marked as keys, with no IDR and no recovery point anywhere.
    file.packets = Array.from({ length: 120 }, (_, second) => ({
      timestamp: FIRST_TIMESTAMP + second * 0.5,
      duration: 0.5,
      type: "key" as const,
      data: accessUnit(NON_IDR_SLICE),
    }));
    file.description = AVCC;
    const decoded = stubDecoder();
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 3, position: 59 });
    await vi.waitFor(() =>
      expect(posted.find((m) => m.type === "error" && m.generation === 3)).toMatchObject({
        classification: "browser_engine_video_unsupported",
      }),
    );
    expect(decoded).toEqual([]);
    // Not back to the start of the file: 20 s behind the position, the keys
    // from 59 s back to 39 s and the one before that ends the search.
    expect(file.keyLookups.length).toBe(42);
  });

  it("fails a recovery-point start whose decoder decoded a picture before failing", async () => {
    file.packets = openGop;
    file.description = AVCC;
    const decoded = stubDecoder(6, true);
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 4, position: 7 });
    // A decoder that worked and then failed is a decode failure, not a start
    // to step back from.
    await vi.waitFor(() =>
      expect(posted.find((m) => m.type === "error" && m.generation === 4)).toMatchObject({
        classification: "browser_engine_video_decode_failed",
      }),
    );
    expect(decoded).toEqual([[6, 6.5]]);
  });

  it("steps past packets a container marks as keys to the IDR before the position", async () => {
    // Every frame marked as a key, as in an MP4 without a sync sample table;
    // an IDR every 10 s.
    file.packets = Array.from({ length: 40 }, (_, frame) => ({
      timestamp: FIRST_TIMESTAMP + frame * 0.5,
      duration: 0.5,
      type: "key" as const,
      data: accessUnit(frame % 20 === 0 ? IDR_SLICE : NON_IDR_SLICE),
    }));
    file.description = AVCC;
    const decoded = stubDecoder();
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 5, position: 19.5 });
    await waitForVideoEnd(posted, 5);
    expect(decoded[0]?.[0]).toBe(10);
  });

  it("decodes from an IDR far behind the position", async () => {
    // A long-keyint closed-GOP stream: one IDR, then 30 s of P-frames.
    file.packets = Array.from({ length: 61 }, (_, frame) => ({
      timestamp: FIRST_TIMESTAMP + frame * 0.5,
      duration: 0.5,
      type: frame === 0 ? ("key" as const) : ("delta" as const),
      data: accessUnit(frame === 0 ? IDR_SLICE : NON_IDR_SLICE),
    }));
    file.description = AVCC;
    const decoded = stubDecoder();
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 6, position: 25 });
    await waitForVideoEnd(posted, 6);
    expect(decoded[0]?.[0]).toBe(0);
  });

  it("starts at the first IDR when no key packet before the position starts an H.264 stream", async () => {
    // A recording cut mid-GOP: it opens on an I-frame marked as a key that
    // has neither an IDR nor a recovery point, and its first IDR comes later.
    file.packets = Array.from({ length: 12 }, (_, frame) => ({
      timestamp: FIRST_TIMESTAMP + frame * 0.5,
      duration: 0.5,
      type: frame % 4 === 0 ? ("key" as const) : ("delta" as const),
      data: accessUnit(frame === 4 ? IDR_SLICE : NON_IDR_SLICE),
      idr: frame === 4,
    }));
    file.description = AVCC;
    const decoded = stubDecoder();
    const { posted, send } = await openWorker();

    send({ type: "start", generation: 7, position: 1 });
    await waitForVideoEnd(posted, 7);
    expect(posted.some((m) => m.type === "error")).toBe(false);
    expect(decoded[0]?.[0]).toBe(2);
  });

  it("drops the read a seek on the range reader cancels and starts the new run", async () => {
    // A fresh worker, so that this open's first start is its first.
    vi.resetModules();
    stubDecoder();
    const { posted, send } = await openWorker({ parallelRangeUrl: "/stripe" });
    // Mediabunny's cache off and no prefetch, so every read reaches the reader.
    expect(file.customSourceOptions).toMatchObject({ prefetchProfile: "none", maxCacheSize: 0 });

    file.holdNextLookup = true;
    send({ type: "start", generation: 20, position: 1 });
    await vi.waitFor(() => expect(file.held).not.toBeNull());
    send({ type: "start", generation: 21, position: 1 });
    await waitForVideoEnd(posted, 21);
    expect(file.lookupErrors).toEqual([READ_CANCELLED]);
    expect(posted.filter((m) => m.type === "error")).toEqual([]);
  });

  it("starts only the newer of two seeks on the range reader in one task", async () => {
    vi.resetModules();
    stubDecoder();
    const { posted, send } = await openWorker({ parallelRangeUrl: "/stripe" });

    send({ type: "start", generation: 20, position: 1 });
    await waitForVideoEnd(posted, 20);
    const lookups = file.keyLookups.length;
    send({ type: "start", generation: 21, position: 1 });
    send({ type: "start", generation: 22, position: 1 });
    await waitForVideoEnd(posted, 22);
    expect(posted.some((m) => m.type === "video-ended" && m.generation === 21)).toBe(false);
    expect(file.keyLookups.length - lookups).toBe(1);
  });

  // In a real worker, a throw out of the message handler reaches the page's `worker.onerror`.
  it.each([
    ["the stock source", {}],
    ["the range reader", { parallelRangeUrl: "/stripe" }],
  ])("throws a failed start out of the message handler on %s", async (_, spec) => {
    vi.resetModules();
    stubDecoder();
    const { posted, send } = await openWorker(spec);

    send({ type: "start", generation: 30, position: 1 });
    await waitForVideoEnd(posted, 30);
    vi.spyOn(VideoDecoder.prototype, "close").mockImplementation(() => {
      throw new Error("close boom");
    });
    expect(() => send({ type: "start", generation: 31, position: 1 })).toThrow("close boom");
  });
});
