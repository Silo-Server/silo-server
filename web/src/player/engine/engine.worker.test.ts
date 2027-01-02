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
  flushFrame: null as VideoFrame | null,
  secondVideo: false,
  avc: null as [number, number] | null,
  hevc: null as [number, number] | null,
  audio: null as { codec: string | null; id?: string; packets?: Packet[] } | null,
  keyLookups: [] as number[],
  /** Holds the next key lookup until the range reader's seek rejects it. */
  holdNextLookup: false,
  held: null as ((error: unknown) => void) | null,
  lookupErrors: [] as unknown[],
  /** The options of the latest `CustomSource` the worker built. */
  customSourceOptions: null as Record<string, unknown> | null,
  urlSourceOptions: null as { fetchFn: typeof fetch } | null,
}));
/** The range reader's cancellation error, shared by the fake reader and the assertions. */
const READ_CANCELLED = vi.hoisted(() => new Error("The read was cancelled by a seek"));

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
        getCodedWidth: async () => file.hevc?.[0] ?? file.avc?.[0] ?? 320,
        getCodedHeight: async () => file.hevc?.[1] ?? file.avc?.[1] ?? 180,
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
    UrlSource: class {
      constructor(_url: string, options: { fetchFn: typeof fetch }) {
        file.urlSourceOptions = options;
      }
    },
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
    file.flushFrame = null;
    file.secondVideo = false;
    file.avc = null;
    file.hevc = null;
    file.audio = null;
    file.keyLookups = [];
    file.holdNextLookup = false;
    file.held = null;
    file.lookupErrors = [];
    file.customSourceOptions = null;
    file.urlSourceOptions = null;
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
        flush = async () => {
          if (file.flushFrame) this.init.output(file.flushFrame);
        };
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
        video: { codec: "h264", width: 320, height: 180, transfer: "sdr", stripDolbyVision: false },
        audio: null,
        ...spec,
      },
    });
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "ready" || m.type === "error")).toBe(true),
    );
    return { posted, send };
  }

  it("recovers HLG from the track before retagging an unknown HDR transfer", async () => {
    file.transfer = "hlg";
    stubDecoder();
    const { posted } = await openWorker({
      video: {
        codec: "h264",
        width: 320,
        height: 180,
        transfer: "pq",
        transferUnknown: true,
        stripDolbyVision: false,
      },
    });
    expect(posted.find((m) => m.type === "ready")).toMatchObject({
      info: { video: { transfer: "hlg" } },
    });
  });

  it("releases WebCodecs preroll on a seek during a suspended packet read", async () => {
    const { EncodedPacketSink } = await import("mediabunny");
    let resume!: () => void;
    const reading = new Promise<void>((resolve) => (resume = resolve));
    const waiting = vi.fn();
    vi.spyOn(EncodedPacketSink.prototype, "packets").mockImplementationOnce(
      async function* (start) {
        yield start!;
        waiting();
        await reading;
      },
    );
    stubDecoder();
    const old = { timestamp: 0, duration: 500_000, close: vi.fn() } as unknown as VideoFrame;
    file.firstFrame = old;
    const { posted, send } = await openWorker();
    send({ type: "start", generation: 1, position: 2 });
    await vi.waitFor(() => expect(waiting).toHaveBeenCalled());
    expect.soft(old.close).not.toHaveBeenCalled();
    const current = { timestamp: 0, duration: 500_000, close: vi.fn() } as unknown as VideoFrame;
    file.firstFrame = current;
    send({ type: "start", generation: 2, position: 0 });
    expect.soft(old.close).toHaveBeenCalledOnce();
    resume();
    await vi.waitFor(() => expect(posted).toContainEqual({ type: "video-ended", generation: 2 }));
    expect(old.close).toHaveBeenCalledOnce();
    expect(posted.filter((m) => m.type === "frame").map((m) => m.frame)).toEqual([current]);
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
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "video-ended" && m.generation === 1)).toBe(true),
    );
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
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "video-ended" && m.generation === 2)).toBe(true),
    );
    expect(posted.some((m) => m.type === "error")).toBe(false);
    expect(decoded).toEqual([
      [6, 6.5],
      [3, 3.5, 4, 4.5, 5, 5.5, 6, 6.5, 5.5, 7, 7.5, 8, 8.5],
    ]);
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
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "video-ended" && m.generation === 7)).toBe(true),
    );
    expect(posted.some((m) => m.type === "error")).toBe(false);
    expect(decoded[0]?.[0]).toBe(2);
  });

  // Aborting an open-ended response over HTTP/2 wastes what the server already sent and can stall
  // every connection in Firefox.
  it("closes the stock source's ranges until the server ignores one", async () => {
    vi.resetModules();
    stubDecoder();
    await openWorker();
    let status = 206;
    const ranges: (string | null)[] = [];
    vi.stubGlobal("fetch", async (_url: string, init: RequestInit) => {
      ranges.push(new Headers(init.headers).get("Range"));
      return { status, body: null };
    });
    const read = (start: number) =>
      file.urlSourceOptions!.fetchFn("/stream", { headers: { Range: `bytes=${start}-` } });

    await read(100);
    status = 200;
    await read(8_388_708);
    await read(500);

    expect(ranges).toEqual(["bytes=100-8388707", "bytes=8388708-16777315", "bytes=500-"]);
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
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "video-ended" && m.generation === 21)).toBe(true),
    );
    expect(file.lookupErrors).toEqual([READ_CANCELLED]);
    expect(posted.filter((m) => m.type === "error")).toEqual([]);
  });

  it("starts only the newer of two seeks on the range reader in one task", async () => {
    vi.resetModules();
    stubDecoder();
    const { posted, send } = await openWorker({ parallelRangeUrl: "/stripe" });

    send({ type: "start", generation: 20, position: 1 });
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "video-ended" && m.generation === 20)).toBe(true),
    );
    const lookups = file.keyLookups.length;
    send({ type: "start", generation: 21, position: 1 });
    send({ type: "start", generation: 22, position: 1 });
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "video-ended" && m.generation === 22)).toBe(true),
    );
    expect(posted.some((m) => m.type === "video-ended" && m.generation === 21)).toBe(false);
    expect(file.keyLookups.length - lookups).toBe(1);
  });

  it("starts audio decoding when audio-output arrives after start", async () => {
    vi.resetModules();
    // 100 ms of 6-channel 16-bit PCM at 48 kHz so audio-buffered fires cleanly.
    const pcmBytes = new Uint8Array(4_800 * 6 * 2);
    file.audio = {
      codec: "pcm-s16",
      packets: [{ timestamp: FIRST_TIMESTAMP, duration: 0.1, type: "key", data: pcmBytes }],
    };
    stubDecoder();
    const { posted, send } = await openWorker({
      audio: { ordinal: 0, codec: "pcm_s16le", channels: 6 },
    });

    // Video starts before AudioWorklet is ready.
    send({ type: "start", generation: 1, position: 0 });
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "video-ended" && m.generation === 1)).toBe(true),
    );
    expect(posted.some((m) => m.type === "audio-ended")).toBe(false);

    // Connecting audio-output later immediately launches the audio pump for generation 1.
    const port = { postMessage: vi.fn(), onmessage: null } as unknown as MessagePort;
    send({ type: "audio-output", port, channels: 6, sampleRate: 48_000 });
    await vi.waitFor(() =>
      expect(posted.some((m) => m.type === "audio-ended" && m.generation === 1)).toBe(true),
    );
    expect(posted).toContainEqual({ type: "audio-buffered", generation: 1 });
  });
});
