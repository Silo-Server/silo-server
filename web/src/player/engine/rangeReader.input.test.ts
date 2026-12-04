/**
 * Mediabunny's `Input` over a `CustomSource`, at a seek: the reads it holds are errored, and the
 * same `Input` must then read on. The engine keeps one `Input` for a playback on this behaviour,
 * so these cases use only Mediabunny's public API and a Matroska file built here with its muxer.
 */
import { ReadableStream } from "node:stream/web";
import {
  ALL_FORMATS,
  BufferSource,
  BufferTarget,
  CustomSource,
  EncodedPacket,
  EncodedPacketSink,
  EncodedVideoPacketSource,
  Input,
  MkvOutputFormat,
  Output,
} from "mediabunny";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { READ_CANCELLED } from "./rangeReader";
import { openReaderSource } from "./readerSource";
import {
  disposeReaders,
  FakeServer,
  isProbe,
  makeReader,
  media,
  MIB,
} from "./rangeReader.test-support";

beforeEach(() => {
  // The VM test context has no web streams; Mediabunny checks `instanceof ReadableStream`.
  vi.stubGlobal("ReadableStream", ReadableStream);
});

afterEach(() => {
  disposeReaders();
  vi.unstubAllGlobals();
});

const FPS = 30;
const SECONDS = 8;
/**
 * 8000-byte packets make clusters of about 240 KB, so each held cluster starts well past the
 * 128 KiB window in which Mediabunny joins a read to a running read worker.
 */
const PACKET_BYTES = 8000;
const JOIN_WINDOW = 2 ** 17;
const SETUP_MS = 2000;

/** One video track of synthetic packets, a key packet every second, default clusters and cues. */
async function buildFile(
  packetBytes = PACKET_BYTES,
  seconds = SECONDS,
  fps = FPS,
): Promise<Uint8Array> {
  const target = new BufferTarget();
  const output = new Output({ format: new MkvOutputFormat(), target });
  const video = new EncodedVideoPacketSource("vp9");
  output.addVideoTrack(video);
  await output.start();
  for (let i = 0; i < fps * seconds; i++) {
    const packet = new EncodedPacket(
      new Uint8Array(packetBytes).fill(i & 0xff),
      i % fps === 0 ? "key" : "delta",
      i / fps,
      1 / fps,
    );
    await video.add(
      packet,
      i === 0
        ? { decoderConfig: { codec: "vp09.00.10.08", codedWidth: 64, codedHeight: 64 } }
        : undefined,
    );
  }
  await output.finalize();
  return new Uint8Array(target.buffer as ArrayBuffer);
}

/** An EBML element ID, marker bits kept, and its length. */
function elementId(bytes: Uint8Array, pos: number): { id: number; length: number } {
  const first = bytes[pos]!;
  const length = Math.clz32(first) - 23;
  let id = 0;
  for (let i = 0; i < length; i++) id = id * 256 + bytes[pos + i]!;
  return { id, length };
}

/** An EBML size, marker bit removed, and its length. */
function elementSize(bytes: Uint8Array, pos: number): { size: number; length: number } {
  const first = bytes[pos]!;
  const length = Math.clz32(first) - 23;
  let size = first & (0xff >> length);
  for (let i = 1; i < length; i++) size = size * 256 + bytes[pos + i]!;
  return { size, length };
}

const SEGMENT = 0x18538067;
const CLUSTER = 0x1f43b675;
const CLUSTER_TIMESTAMP = 0xe7;

interface ClusterSpan {
  start: number;
  end: number;
  /** The cluster's timestamp in seconds (Matroska's default scale of 1 ms). */
  time: number;
}

/** The byte span and timestamp of every cluster, from the file's top-level elements. */
function clusters(bytes: Uint8Array): ClusterSpan[] {
  let pos = 0;
  const header = elementId(bytes, pos);
  const headerSize = elementSize(bytes, pos + header.length);
  pos += header.length + headerSize.length + headerSize.size;
  const segment = elementId(bytes, pos);
  expect(segment.id).toBe(SEGMENT);
  pos += segment.length + elementSize(bytes, pos + segment.length).length;
  const found: ClusterSpan[] = [];
  while (pos < bytes.length) {
    const child = elementId(bytes, pos);
    const size = elementSize(bytes, pos + child.length);
    const body = pos + child.length + size.length;
    if (child.id === CLUSTER) {
      const timestamp = elementId(bytes, body);
      expect(timestamp.id).toBe(CLUSTER_TIMESTAMP);
      const length = elementSize(bytes, body + timestamp.length);
      let ms = 0;
      for (let i = 0; i < length.size; i++) {
        ms = ms * 256 + bytes[body + timestamp.length + length.length + i]!;
      }
      found.push({ start: pos, end: body + size.size, time: ms / 1000 });
    }
    pos = body + size.size;
  }
  return found;
}

/** The packet at `time` read through a stock `BufferSource` over the same bytes. */
async function expectedPacket(file: Uint8Array, time: number): Promise<EncodedPacket> {
  const input = new Input({ formats: ALL_FORMATS, source: new BufferSource(file) });
  try {
    const track = await input.getPrimaryVideoTrack();
    const packet = await new EncodedPacketSink(track!).getPacket(time);
    expect(packet).not.toBeNull();
    return packet!;
  } finally {
    input.dispose();
  }
}

const settle = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

const outcome = (read: Promise<unknown>) =>
  read.then(
    () => "resolved",
    (error: unknown) => error,
  );

describe("an Input over a CustomSource after its held reads are errored", () => {
  it("reads on correctly one macrotask after the barrier", async () => {
    const file = await buildFile();
    const spans = clusters(file);
    expect(spans.length).toBeGreaterThanOrEqual(6);
    const [c2, c3, c4, c5] = [spans[2]!, spans[3]!, spans[4]!, spans[5]!];
    // The fixture's predicate: a cluster's first read is its header, at most 16 bytes, so no read
    // of the next cluster can join that read's worker.
    expect(c3.start).toBeGreaterThan(c2.start + 16 + JOIN_WINDOW);
    expect(c4.start).toBeGreaterThan(c3.start + 16 + JOIN_WINDOW);

    const X = new Error("X");
    const log: Array<[number, number]> = [];
    const held: Array<{ start: number; error: (error: unknown) => void }> = [];
    const holding = [c2, c3];
    let barrier = false;
    const source = new CustomSource({
      getSize: () => file.length,
      read: (start, end) => {
        log.push([start, end]);
        if (barrier) throw X;
        const hold = holding.some((span) => span.start <= start && start < span.end);
        return new ReadableStream<Uint8Array>({
          start(controller) {
            if (hold) {
              held.push({ start, error: (error) => controller.error(error) });
              return;
            }
            controller.enqueue(file.slice(start, end));
            controller.close();
          },
        }) as unknown as globalThis.ReadableStream<Uint8Array>;
      },
      prefetchProfile: "none",
      maxCacheSize: 0,
    });
    const input = new Input({ formats: ALL_FORMATS, source });
    try {
      const track = await input.getPrimaryVideoTrack();
      expect(track).not.toBeNull();
      const sink = new EncodedPacketSink(track!);
      // One unheld read loads the cues.
      expect(await sink.getPacket(spans[0]!.time + 0.5)).not.toBeNull();

      const old2 = outcome(sink.getPacket(c2.time));
      const old3 = outcome(sink.getPacket(c3.time));
      // Both read workers run: one held callback in each held cluster.
      await vi.waitFor(() => expect(held).toHaveLength(2), {
        timeout: SETUP_MS,
      });
      expect(held.every((h) => holding.some((s) => s.start <= h.start && h.start < s.end))).toBe(
        true,
      );
      const before = log.length;
      const old4 = outcome(sink.getPacket(c4.time));
      // The third read finds both workers running and joins neither: it queues.
      for (let i = 0; i < 20; i++) await settle();
      expect(log.slice(before)).toEqual([]);

      barrier = true;
      for (const h of held) h.error(X);
      const old = await Promise.race([
        Promise.all([old2, old3, old4]),
        new Promise((resolve) => setTimeout(() => resolve("timeout"), SETUP_MS)),
      ]);
      expect(old).toEqual([X, X, X]);
      await settle();
      barrier = false;

      const expected = await expectedPacket(file, c5.time);
      const packet = await sink.getPacket(c5.time);
      expect(packet?.timestamp).toBe(expected.timestamp);
      expect(packet?.data).toEqual(expected.data);
    } finally {
      input.dispose();
    }
  });
});

describe("the reader under an Input at a seek", () => {
  it("errors the held reads at the barrier and serves the next one at once", async () => {
    // 3 MB clusters, a second each: far enough apart that every held read gets its own stretch.
    const file = await buildFile(300_000, 32, 10);
    const spans = clusters(file);
    const server = new FakeServer(file);
    let holding: ClusterSpan[] = [];
    server.fault = (request) =>
      !isProbe(request) && holding.some((s) => s.start <= request.start && request.start < s.end)
        ? { kind: "holdBody" }
        : undefined;
    const { reader } = makeReader(server);
    const log: Array<[number, number]> = [];
    const read = reader.read.bind(reader);
    reader.read = (start, end) => {
      log.push([start, end]);
      return read(start, end);
    };
    // The engine's own adapter, so its Mediabunny options are the ones under test.
    const source = await openReaderSource(reader);
    expect(source).not.toBeNull();
    expect(await source!.getSize()).toBe(file.length);
    const input = new Input({ formats: ALL_FORMATS, source: source! });
    try {
      const track = await input.getPrimaryVideoTrack();
      const sink = new EncodedPacketSink(track!);
      expect(await sink.getPacket(spans[0]!.time + 0.5)).not.toBeNull();
      await vi.waitFor(() => expect(server.inFlight).toBe(0), { timeout: SETUP_MS });

      // The fixture's predicate: each held read lies beyond every byte the open's head, its
      // read-ahead and the cue stretch fetched, and outside the other's stretch.
      const fetched = media(server).map((r) => [r.start, Math.min(r.last, file.length - 1)]);
      const untouched = (span: ClusterSpan) =>
        fetched.every(([first, last]) => span.end <= first! || last! < span.start);
      // The open stretch fetched one run from byte 0; the cue stretch sits at the file's end.
      let openEnd = 0;
      for (const [first, last] of [...fetched].sort((x, y) => x[0]! - y[0]!)) {
        if (first! <= openEnd) openEnd = Math.max(openEnd, last! + 1);
      }
      // A held read's stretch reaches its read's end plus the floor.
      const reach = 16 + 32 * MIB + 128 * 2 ** 10;
      const next = spans.find((s) => s.start > openEnd + JOIN_WINDOW && untouched(s))!;
      const a = spans.find((s) => s.start > next.end + MIB && untouched(s))!;
      const queued = spans[spans.indexOf(a) + 1]!;
      const b = spans.find((s) => s.start > a.start + reach + JOIN_WINDOW && untouched(s))!;
      expect([next, a, queued, b].every(Boolean)).toBe(true);

      holding = [a, b];
      const oldA = outcome(sink.getPacket(a.time));
      const oldB = outcome(sink.getPacket(b.time));
      // Each held read is backed by a media range in flight.
      await vi.waitFor(
        () => {
          expect(media(server).some((r) => r.start === a.start)).toBe(true);
          expect(media(server).some((r) => r.start === b.start)).toBe(true);
        },
        { timeout: SETUP_MS },
      );
      const calls = log.length;
      const oldQueued = outcome(sink.getPacket(queued.time));
      // Both read workers run: the third read queues inside Mediabunny.
      for (let i = 0; i < 20; i++) await settle();
      expect(log.length).toBe(calls);

      // The engine's order: the seek errors the held streams, then the barrier passes.
      const seeking = reader.seek();
      expect(await Promise.all([oldA, oldB, oldQueued])).toEqual([
        READ_CANCELLED,
        READ_CANCELLED,
        READ_CANCELLED,
      ]);
      await seeking;
      const before = server.requests.length;
      const expected = await expectedPacket(file, next.time);
      const packet = await sink.getPacket(next.time);
      expect(packet?.timestamp).toBe(expected.timestamp);
      expect(packet?.data).toEqual(expected.data);
      // The seek's first request is the new read's, made while the fake still holds both old
      // heads: it holds them until the case ends.
      expect(server.requests[before]?.start).toBe(next.start);
    } finally {
      input.dispose();
      server.releaseHeld();
    }
  });
});
