/**
 * `RangeReader` at a seek: the barrier, old stretches and their ranges, and the post-seek fetch
 * the maintainer's stall measurement drives. Request counts refer to media requests
 * (`media(server)`, every request but the open's probe) unless a case says otherwise.
 */
import { readFileSync } from "node:fs";
import { ReadableStream } from "node:stream/web";
import { fileURLToPath } from "node:url";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { READ_CANCELLED } from "./rangeReader";
import type { RetryDelay } from "./rangeRequest";
import {
  disposeReaders,
  FakeServer,
  HEAD_URL,
  KIB,
  makeReader,
  media,
  MIB,
  opened,
  pattern,
  readBytes,
  same,
  SIZE,
  tick,
  type Fault,
  type Served,
} from "./rangeReader.test-support";

beforeEach(() => {
  // The VM test context has no web streams; the reader builds its streams with the global one.
  vi.stubGlobal("ReadableStream", ReadableStream);
});

afterEach(() => {
  disposeReaders();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

/** What `fn` throws, or undefined. */
function thrown(fn: () => unknown): unknown {
  try {
    fn();
  } catch (error) {
    return error;
  }
  return undefined;
}

describe("RangeReader seek", () => {
  it("errors the streams handed out before it and every read until it resolves", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) => (request.start >= 16 * MIB ? { kind: "holdBody" } : undefined);
    const getRetryDelay = vi.fn(() => 0);
    const { reader } = await opened(server, { getRetryDelay });
    try {
      const old = readBytes(reader, 16 * MIB, 18 * MIB);
      const seeking = reader.seek();
      await expect(old).rejects.toBe(READ_CANCELLED);
      expect(thrown(() => reader.read(0, KIB))).toBe(READ_CANCELLED);
      await seeking;
      expect(same(await readBytes(reader, 0, KIB), server.bytes.subarray(0, KIB))).toBe(true);
      expect(getRetryDelay).not.toHaveBeenCalled();
    } finally {
      server.releaseHeld();
    }
  });

  it("lets the old ranges finish and gives the slots they free to the new stretch first", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The 4 ranges that follow the open's head stay in flight until they are released; the first
    // one ends when it is aborted, as a closed connection does.
    server.fault = (request): Fault | undefined => {
      if (request.start < MIB || request.start >= 11 * MIB) return undefined;
      return request.start === MIB ? { kind: "holdBodyUntilAbort" } : { kind: "holdBody" };
    };
    const { reader } = await opened(server);
    let reading: Promise<Uint8Array> | undefined;
    try {
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => {
        expect(media(server).length).toBe(5);
        expect(server.inFlight).toBe(4);
      });
      const old = media(server).filter((r) => r.start >= MIB);
      expect(old.map((r) => r.start)).toEqual([1, 5, 7, 9].map((mib) => mib * MIB));
      await reader.seek();
      const before = media(server).length;
      // The first read after the seek starts a stretch at 40 MiB, outside every old range, and
      // takes the slot of the old range that owes the most bytes, the warm head.
      reading = readBytes(reader, 40 * MIB, 40 * MIB + KIB);
      reading.catch(() => undefined);
      const requested = () => media(server).some((r) => r.start === 40 * MIB);
      await vi.waitFor(() => expect(requested(), "a request for the new read").toBe(true));
      expect(same(await reading, server.bytes.subarray(40 * MIB, 40 * MIB + KIB))).toBe(true);
      expect(old.map((r) => r.signal.aborted)).toEqual([true, false, false, false]);
      server.releaseHeld();
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      // Until the page can play again, nothing is read ahead beside what the seek needs.
      expect(media(server).slice(before).length).toBe(1);
      reader.readAhead();
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      // The slots the other old ranges free go to the new stretch: its ranges follow in order,
      // and the old stretch plans nothing.
      const fresh = media(server).slice(before);
      expect(fresh.length).toBeGreaterThanOrEqual(4);
      expect([fresh[0]!.start, fresh[0]!.last]).toEqual([40 * MIB, 44 * MIB - 1]);
      expect(fresh.every((r) => r.start >= 40 * MIB)).toBe(true);
      // The old ranges that ended kept their bytes: a read in them asks for nothing again.
      expect(
        same(
          await readBytes(reader, 5 * MIB, 5 * MIB + KIB),
          server.bytes.subarray(5 * MIB, 5 * MIB + KIB),
        ),
      ).toBe(true);
      expect(media(server).filter((r) => r.start === 5 * MIB).length).toBe(1);
    } finally {
      server.releaseHeld();
      await reading?.catch(() => undefined);
    }
  });

  // The viewer skips past what is buffered, but not past the old read-ahead's target. Fetching what
  // lies between first would freeze playback at the end of the new position's first range.
  it("fetches nothing between the old ranges and a short skip forward", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) =>
      request.start >= MIB && request.start < 11 * MIB ? { kind: "holdBody" } : undefined;
    const { reader } = await opened(server, {}, HEAD_URL);
    try {
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(media(server).length).toBe(5));
      await reader.seek();
      const before = media(server).length;
      const [at, end] = [20 * MIB, 30 * MIB];
      const reading = readBytes(reader, at, end);
      reading.catch(() => undefined);
      server.releaseHeld();
      expect(same(await reading, server.bytes.subarray(at, end))).toBe(true);
      reader.readAhead();
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      const fresh = media(server).slice(before);
      expect(fresh.filter((r) => r.start < at)).toEqual([]);
    } finally {
      server.releaseHeld();
    }
  });

  // The worker reports an outage to the page for each failure `getRetryDelay` hears of, and the
  // page then tells the player the stream stalled. A range a seek left running serves no read at
  // the new position, so its connection reset is no outage there: the reader marks it quiet.
  it("marks a transport failure of a range a seek left behind as quiet", async () => {
    const server = new FakeServer(pattern(SIZE));
    const reset = new Set<number>();
    // The ranges from 1 to 11 MiB stay in flight until released, then reset once.
    server.fault = (request): Fault | undefined => {
      if (request.start < MIB || request.start >= 11 * MIB || reset.has(request.start)) {
        return undefined;
      }
      reset.add(request.start);
      return { kind: "holdBodyThenError" };
    };
    const getRetryDelay = vi.fn<RetryDelay>(() => 0);
    // One URL: a stripe range's failure would move it to the plan URL with no retry.
    const { reader } = await opened(server, { getRetryDelay }, HEAD_URL);
    let reading: Promise<Uint8Array> | undefined;
    try {
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => {
        expect(media(server).length).toBe(5);
        expect(server.inFlight).toBe(4);
      });
      await reader.seek();
      reading = readBytes(reader, 40 * MIB, 40 * MIB + KIB);
      reading.catch(() => undefined);
      server.releaseHeld();
      // The new position reads fine while the old ranges reset and retry.
      expect(same(await reading, server.bytes.subarray(40 * MIB, 40 * MIB + KIB))).toBe(true);
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      // The new read aborts one of the 4 old ranges for its slot; the others fail and retry.
      const quiet = getRetryDelay.mock.calls.map((call) => call[3]);
      expect(quiet, "failures reported as quiet after the seek").toEqual([true, true, true]);
    } finally {
      server.releaseHeld();
      await reading?.catch(() => undefined);
    }
  });
});

/**
 * The maintainer's post-seek stall measurement, as a model: about 63 s of play after a seek.
 * Every request waits 500 ms for its headers, then its body moves at 512 KiB/s (one connection
 * per request). The page plays 5 MiB clusters at 10 Mbit/s, each read one cluster ahead of the
 * playback clock. The bounds are main's figures under the same driver, with one 20 ms step of
 * tolerance; a figure past its bound is a regression to report, not a bound to loosen.
 */
describe("RangeReader after a seek, when an old range fails", () => {
  // The new stretch reads on past an old range that never answers and lands its 4 ranges behind it.
  it("fetches the hole an old range leaves when it fails", async () => {
    const server = new FakeServer(pattern(SIZE));
    let failing = true;
    server.fault = (request): Fault | undefined => {
      if (request.start !== 5 * MIB || !failing) return undefined;
      failing = false;
      return { kind: "holdBodyThenError" };
    };
    const { reader } = await opened(server, { getRetryDelay: () => null }, HEAD_URL);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(1));
    await reader.seek();
    const before = media(server).length;
    await readBytes(reader, 2 * MIB, 2 * MIB + KIB);
    reader.readAhead();
    await vi.waitFor(() => {
      expect(media(server).length).toBeGreaterThanOrEqual(before + 4);
      expect(server.inFlight).toBe(1);
    });
    server.releaseHeld();
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    const got = await readBytes(reader, 5 * MIB, 5 * MIB + KIB);
    expect(same(got, server.bytes.subarray(5 * MIB, 5 * MIB + KIB))).toBe(true);
  });

  // The old stretch's range at 17 MiB fails for good after a read made after the seek, in a stretch
  // that starts at 10 MiB, came to wait on it. That stretch fetches the bytes again.
  it("serves a read in another stretch that the failed range covered", async () => {
    const server = new FakeServer(pattern(SIZE));
    let failing = true;
    server.fault = (request) => {
      if (request.start !== 17 * MIB || !failing) return undefined;
      failing = false;
      return { kind: "holdBodyThenError" };
    };
    const getRetryDelay = vi.fn<RetryDelay>(() => null);
    const { reader } = await opened(server, { getRetryDelay, storeBytes: 8 * MIB }, HEAD_URL);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => expect(media(server).some((r) => r.start === 23 * MIB)).toBe(true));
    await vi.waitFor(() => expect(server.inFlight).toBe(1));
    await reader.seek();
    // A read elsewhere lands and the store evicts what the open read, so a read at 10 MiB starts a stretch.
    await readBytes(reader, 60 * MIB, 60 * MIB + KIB);
    // With only the old range in flight, the read at 10 MiB takes a free slot and aborts nothing.
    await vi.waitFor(() => expect(server.inFlight).toBe(1));
    await readBytes(reader, 10 * MIB, 10 * MIB + KIB);
    reader.readAhead();
    expect(media(server).some((r) => r.start === 10 * MIB)).toBe(true);
    const reading = readBytes(reader, 17 * MIB, 17 * MIB + KIB);
    reading.catch(() => undefined);
    // The read waits on the old range, then the old range fails.
    for (let i = 0; i < 5; i++) await tick();
    server.releaseHeld();
    expect(same(await reading, server.bytes.subarray(17 * MIB, 17 * MIB + KIB))).toBe(true);
    // The read waited on that range, so the page hears of the outage: the failure is not quiet.
    expect(getRetryDelay.mock.calls.map((call) => call[3])).toEqual([false]);
  });
});

/**
 * The engine's two packet pumps across a seek (`engine.worker.ts`), reading a Matroska file as
 * Mediabunny does: the Cues at the file's end first, then a cluster's 16-byte header, then its
 * body from just before the header's end, one cluster after the next. Both pumps read every
 * cluster, except one the other pump read last, which Mediabunny keeps. After the seek the video
 * pump starts at the keyframe before the position and decodes up to it at 2.4 times real time,
 * then reads 0.4 s ahead of the clock. The audio pump starts 0.5 s before the position and reads
 * up to 3.5 s ahead of the clock, as far past the position as the trace's reads reach in the
 * first second after its seek. The clock starts when the video pump reaches the position. Every
 * request waits 1 ms for its headers, and the bodies in flight share one link.
 *
 * The case scales with the reader's read-ahead, read from `rangeReader.ts`, so it holds for every
 * knob record the measurement harness builds from this file. At the 12-in-flight record's 96 MiB
 * floor it is the 80 Mbit/s trace file, its 5 s keyframe interval and that record's 144 MiB
 * store, on a 110 MB/s link; another floor keeps the same seconds of media in the read-ahead.
 */
describe("RangeReader after a seek, with the engine's two read positions", () => {
  // A literal `new URL("./x", import.meta.url)` is rewritten by Vite as an asset URL.
  const here = (name: string) => fileURLToPath(new URL(name, import.meta.url));
  const FLOOR_MIB = /^const READ_AHEAD_BYTES = (\d+) \* 2 \*\* 20;$/m.exec(
    readFileSync(here("./rangeReader.ts"), "utf8"),
  )?.[1];
  const FLOOR = Number(FLOOR_MIB) * MIB;
  const SCALE = FLOOR / (96 * MIB);
  const RATE = 10_085_000 * SCALE; // bytes of media per second
  const CLUSTER = Math.round(1_670_677 * SCALE);
  const CLUSTER_S = CLUSTER / RATE;
  const KEYFRAME_S = 5.005;
  const LINK = 110e6 * SCALE; // bytes per second, shared by the bodies in flight
  const STORE = 1.5 * FLOOR;
  const BEFORE_S = 20;
  /** The Matroska Cues sit at the file's end; Mediabunny reads them while it opens the file. */
  const CUES_BYTES = 1987;
  const SEEK_S = 40;
  const AFTER_S = 20;
  const SIZE = Math.ceil((SEEK_S + AFTER_S + 20) * RATE);
  const STEP_MS = 5;

  const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

  it("fetches no byte twice while the video pump trails the audio pump", async () => {
    expect(FLOOR_MIB, "READ_AHEAD_BYTES in rangeReader.ts").toBeDefined();
    vi.useFakeTimers();
    const server = new FakeServer(new Uint8Array(SIZE));
    let bodies = 0;
    const linked: FakeServer["fetch"] = async (input, init, run) => {
      const signal = init?.signal as AbortSignal;
      await sleep(1);
      const response = await server.fetch(input, init, run);
      const source = response.body.getReader();
      let open = true;
      bodies++;
      const end = () => {
        if (open) bodies--;
        open = false;
      };
      signal.addEventListener("abort", end, { once: true });
      const body = new ReadableStream<Uint8Array>({
        pull: async (controller) => {
          const { done, value } = await source.read();
          if (done) {
            end();
            controller.close();
            return;
          }
          await sleep(((value.length * bodies) / LINK) * 1000);
          if (signal.aborted) {
            controller.error(new Error("aborted"));
            return;
          }
          controller.enqueue(value);
        },
        cancel: () => {
          end();
          return source.cancel();
        },
      });
      return { ...response, body };
    };
    const wrapped = Object.create(server) as FakeServer;
    wrapped.fetch = linked;
    const { reader } = makeReader(wrapped, { storeBytes: STORE });

    let lastCluster = -1;
    async function readCluster(index: number) {
      if (lastCluster === index) return;
      const at = index * CLUSTER;
      await readBytes(reader, at, at + 16);
      await readBytes(reader, at + 12, at + CLUSTER);
      lastCluster = index;
    }

    /** Both pumps from `position` until `seconds` of media past it. */
    async function play(position: number, seconds: number) {
      let started: number | null = null;
      const clock = () => (started === null ? position : position + (Date.now() - started) / 1000);
      const until = position + seconds;
      const keyframe = Math.floor(position / KEYFRAME_S) * KEYFRAME_S;
      const video = async () => {
        for (let i = Math.floor(keyframe / CLUSTER_S); i * CLUSTER_S < until; i++) {
          const t = i * CLUSTER_S;
          if (t + CLUSTER_S <= position) {
            await readCluster(i);
            await sleep((CLUSTER_S / 2.4) * 1000);
            continue;
          }
          started ??= Date.now();
          while (t > clock() + 0.4) await sleep(STEP_MS);
          await readCluster(i);
        }
      };
      const audio = async () => {
        for (
          let i = Math.floor(Math.max(0, position - 0.5) / CLUSTER_S);
          i * CLUSTER_S < until;
          i++
        ) {
          while (i * CLUSTER_S > clock() + 3.5) await sleep(STEP_MS);
          await readCluster(i);
        }
      };
      await Promise.all([video(), audio()]);
    }

    let finished = false;
    const drive = (async () => {
      await reader.open();
      await readBytes(reader, SIZE - CUES_BYTES, SIZE);
      reader.start();
      reader.readAhead();
      await play(0, BEFORE_S);
      await reader.seek();
      lastCluster = -1;
      await play(SEEK_S, AFTER_S);
    })();
    drive.then(
      () => (finished = true),
      () => (finished = true),
    );
    for (let guard = 0; !finished && guard < 200_000; guard++) {
      await vi.advanceTimersByTimeAsync(STEP_MS);
    }
    expect(finished, "the driver finished").toBe(true);
    await drive;
    const asked: Served[] = [];
    const repeated: string[] = [];
    for (const request of media(server)) {
      if (asked.some((r) => r.start <= request.last && request.start <= r.last)) {
        repeated.push(`${request.start}-${request.last}`);
      }
      asked.push(request);
    }
    expect(repeated, "ranges that repeat bytes an earlier range asked for").toEqual([]);
  }, 240_000);
});
