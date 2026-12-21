/** In-memory tracks, demuxer and seekable reader for the decode worker tests. */
import { vi } from "vitest";

export interface Packet {
  timestamp: number;
  duration: number;
  type: "key" | "delta";
  data: Uint8Array;
  /** An IDR, the only H.264 key Mediabunny verifies on Chromium. */
  idr?: boolean;
}

/** A file whose packets start at 10 s, one key packet per second. */
export const FIRST_TIMESTAMP = 10;
export const closedGop: Packet[] = Array.from({ length: 12 }, (_, second) => ({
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
}));
/** The range reader's cancellation error, shared by the fake reader and the assertions. */
const READ_CANCELLED = vi.hoisted(() => new Error("The read was cancelled by a seek"));

export { file, READ_CANCELLED };

export function resetFile() {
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
}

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
