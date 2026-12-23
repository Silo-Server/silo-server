/**
 * `RangeReader` driven directly over the fake server: scheduling and the store. Request counts
 * and indices refer to media requests (`media(server)`, every request but the open's probe)
 * unless a case says otherwise.
 */
import { ReadableStream } from "node:stream/web";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  disposeReaders,
  FakeServer,
  HEAD_URL,
  isProbe,
  KIB,
  media,
  mediaIndex,
  MIB,
  opened,
  pattern,
  readBytes,
  same,
  SIZE,
  STRIPE_URL,
  tick,
  type Fault,
} from "./rangeReader.test-support";

beforeEach(() => {
  // The VM test context has no web streams; the reader builds its streams with the global one.
  vi.stubGlobal("ReadableStream", ReadableStream);
});

afterEach(() => {
  disposeReaders();
  vi.unstubAllGlobals();
});

describe("RangeReader reads", () => {
  it("returns the file's bytes in order across the head and the stripes", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader } = await opened(server);
    for (let pos = 0; pos < SIZE; pos += MIB) {
      const end = Math.min(pos + MIB, SIZE);
      expect(same(await readBytes(reader, pos, end), server.bytes.subarray(pos, end))).toBe(true);
    }
  });

  it("stays inside the stretch's target, with a head and 2 MiB stripes", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader } = await opened(server);
    await readBytes(reader, 0, KIB);
    // The floor makes the target the read's end plus 32 MiB and 128 KiB. The stretch fills it in
    // whole ranges: the last 129 KiB wait for a read to move the target a range further.
    const fetched = 32 * MIB;
    await vi.waitFor(() => {
      expect(server.inFlight).toBe(0);
      expect(media(server).reduce((sum, r) => sum + (r.last - r.start + 1), 0)).toBe(fetched);
    });
    expect(Math.max(...media(server).map((r) => r.last))).toBe(fetched - 1);
    const [head, ...stripes] = media(server);
    expect([head?.url, head?.start, head?.last]).toEqual([HEAD_URL, 0, 16 * MIB - 1]);
    // The first three stripes find the stripe URL free; a later one can be the fourth lane.
    expect(stripes.slice(0, 3).every((stripe) => stripe.url === STRIPE_URL)).toBe(true);
    expect(server.maxStripeInFlight).toBeLessThanOrEqual(3);
    for (const stripe of stripes) expect(stripe.last - stripe.start + 1).toBe(2 * MIB);
  });

  it("keeps at most 4 ranges in flight across two stretches, in one meter run", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader, runs } = await opened(server);
    await Promise.all([readBytes(reader, 0, KIB), readBytes(reader, 40 * MIB, 40 * MIB + KIB)]);
    await vi.waitFor(() => {
      expect(server.inFlight).toBe(0);
      expect(media(server).length).toBeGreaterThan(16);
    });
    expect(server.maxInFlight).toBe(4);
    expect(server.maxPerRun).toBeLessThanOrEqual(4);
    // One run for every request, the head and the probe included, so the page's meter counts the
    // striped read as one request.
    expect(runs()).toBe(1);
    expect(new Set(server.requests.map((r) => r.run)).size).toBe(1);
    expect(server.requests[0]?.run).toBeDefined();
  });

  it("completes a read whose range reaches past the end of the file", async () => {
    const small = 5 * MIB + 100;
    const server = new FakeServer(pattern(small));
    const { reader } = await opened(server);
    expect(same(await readBytes(reader, 0, small), server.bytes)).toBe(true);
    // The head asked for 16 MiB and the server ended its 206 at the last byte.
    expect(media(server)[0]?.last).toBe(16 * MIB - 1);
  });

  it("aborts every in-flight range when the reader is disposed", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) =>
      !isProbe(request) && mediaIndex(server, request) === 0
        ? { kind: "holdBodyUntilAbort" }
        : undefined;
    const { reader } = await opened(server);
    const reading = readBytes(reader, 0, 20 * MIB).catch(() => undefined);
    await vi.waitFor(() => expect(media(server).length).toBeGreaterThanOrEqual(4));
    reader.dispose();
    await reading;
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    expect(server.requests.every((r) => r.signal.aborted)).toBe(true);
  });

  // A failed read-ahead range that no read waits for stops its stretch, as a failed worker run
  // did; a later read asks again from the first byte it misses.
  it("stops planning after a read-ahead range fails, until a read asks for its bytes", async () => {
    const server = new FakeServer(pattern(SIZE));
    let failing = true;
    server.fault = (request) =>
      failing && request.start === 20 * MIB ? { kind: "fetchError" } : undefined;
    const getRetryDelay = vi.fn((attempts: number) => (attempts < 2 ? 0 : null));
    const { reader } = await opened(server, { getRetryDelay });
    expect(same(await readBytes(reader, 0, KIB), server.bytes.subarray(0, KIB))).toBe(true);
    // The range at 20 MiB fails on the stripe URL, then twice on the plan URL.
    await vi.waitFor(() => {
      expect(getRetryDelay).toHaveBeenCalledTimes(2);
      expect(server.inFlight).toBe(0);
    });
    const asked = media(server).length;
    for (let i = 0; i < 20; i++) await tick();
    expect(media(server).length).toBe(asked);
    expect(getRetryDelay).toHaveBeenCalledTimes(2);

    failing = false;
    const at = 20 * MIB;
    expect(same(await readBytes(reader, at, at + KIB), server.bytes.subarray(at, at + KIB))).toBe(
      true,
    );
    const later = media(server).slice(asked);
    expect(later[0]?.start).toBe(at);
    expect(later.filter((r) => r.start === at).length).toBe(1);
    expect(getRetryDelay).toHaveBeenCalledTimes(2);
  });

  it("keeps the bytes a waiting read still needs when the store evicts", async () => {
    const size = 140 * MIB;
    const server = new FakeServer(pattern(size));
    const budget = 34 * MIB;
    // The open stretch's head and its range at 16 MiB stay in flight until released.
    server.fault = (request) =>
      !isProbe(request) && (request.start === 0 || request.start === 16 * MIB)
        ? { kind: "holdBody" }
        : undefined;
    const { reader } = await opened(server, { storeBytes: budget });
    const [a, b] = [16 * MIB, 20 * MIB];
    const reads: Promise<Uint8Array>[] = [];
    try {
      // A stretch at 18 MiB lands [a + 2 MiB, b) and the rest of its 32 MiB read-ahead.
      await readBytes(reader, 18 * MIB, 18 * MIB + KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(1));
      // The open stretch asks for [16 MiB, 18 MiB), held, so the read of [a, b) waits on it.
      reads.push(readBytes(reader, 0, KIB));
      await vi.waitFor(() => expect(server.inFlight).toBe(2));
      const waiting = readBytes(reader, a, b);
      reads.push(waiting);
      reads.forEach((read) => read.catch(() => undefined));
      // Other reads land more than the budget outside [a, b).
      const before = media(server).length;
      await readBytes(reader, 60 * MIB, 60 * MIB + KIB);
      await readBytes(reader, 100 * MIB, 100 * MIB + KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(2));
      const outside = media(server)
        .slice(before)
        .filter((r) => r.last < a || r.start >= b)
        .reduce((sum, r) => sum + r.last - r.start + 1, 0);
      expect(outside).toBeGreaterThan(budget);

      server.releaseHeld();
      expect(same(await waiting, server.bytes.subarray(a, b))).toBe(true);
      expect(media(server).filter((r) => r.start === 18 * MIB).length).toBe(1);
    } finally {
      server.releaseHeld();
      await Promise.allSettled(reads);
    }
  });

  // Mediabunny's audio and video reads each walk the clusters, and after a seek one runs ahead.
  // A byte between the trailing read's read-ahead and the leading read can be evicted once; from
  // when the trailing read's stretch reaches it, whichever stretch fetched it, it stays until read.
  it("fetches no byte more than twice for two reads 40 MiB apart", async () => {
    const server = new FakeServer(new Uint8Array(200 * MIB));
    const { reader } = await opened(server);
    const settle = () => vi.waitFor(() => expect(server.inFlight).toBe(0), { interval: 1 });
    let lead = 0;
    for (; lead < 40 * MIB; lead += MIB) {
      await readBytes(reader, lead, lead + MIB);
      await settle();
    }
    for (let lag = 0; lead < 180 * MIB; lead += MIB, lag += MIB) {
      await readBytes(reader, lag, lag + MIB);
      await readBytes(reader, lead, lead + MIB);
      await settle();
    }
    const edges = media(server)
      .flatMap((r) => [
        [r.start, 1],
        [r.last + 1, -1],
      ])
      .sort((a, b) => a[0]! - b[0]! || a[1]! - b[1]!);
    let covering = 0;
    let most = 0;
    for (const [, step] of edges) {
      covering += step!;
      most = Math.max(most, covering);
    }
    expect(most, "the most ranges that fetched one byte").toBeLessThanOrEqual(2);
  });

  // The open stretch lands 4 ranges past another stretch's warm head; when that head fails, the
  // ranges count against the open stretch's limit, and only planning one more moves it on.
  it("serves a read past a failed range that held up a stretch at its range limit", async () => {
    const server = new FakeServer(pattern(200 * MIB));
    let held = false;
    server.fault = (request): Fault | undefined => {
      if (held || request.start !== 40 * MIB) return undefined;
      held = true;
      return { kind: "holdBodyThenError" };
    };
    const { reader } = await opened(server, { getRetryDelay: () => null }, HEAD_URL);
    await readBytes(reader, 0, KIB);
    const reads = [
      readBytes(reader, 40 * MIB, 40 * MIB + KIB),
      readBytes(reader, 10 * MIB, 41 * MIB),
    ];
    reads.forEach((read) => read.catch(() => undefined));
    try {
      await vi.waitFor(() => {
        expect(media(server).some((r) => r.start === 62 * MIB)).toBe(true);
        expect(server.inFlight).toBe(1);
      });
      const late = readBytes(reader, 73 * MIB, 73 * MIB + KIB);
      server.releaseHeld();
      expect(same(await late, server.bytes.subarray(73 * MIB, 73 * MIB + KIB))).toBe(true);
    } finally {
      server.releaseHeld();
      await Promise.allSettled(reads);
    }
  });
});
