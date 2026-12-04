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

/** Asks, one macrotask later, what `read` settled to: `"resolved"`, its error, or `"pending"`. */
const settled = (read: Promise<unknown>) => {
  const state = read.then(
    () => "resolved",
    (error: unknown) => error,
  );
  return () => Promise.race([state, tick().then(() => "pending")]);
};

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

  // Once a stretch has fetched up to its target, each read moves the target by the read's length.
  // Mediabunny reads a cluster as a 16-byte header and then its body, from inside the header.
  it("plans whole 2 MiB ranges once a stretch has caught up with its target", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader } = await opened(server);
    const cluster = 1_600_000;
    for (let at = 0; at + cluster <= 30 * MIB; at += cluster) {
      await readBytes(reader, at, at + 16);
      await readBytes(reader, at + 12, at + cluster);
      await vi.waitFor(() => expect(server.inFlight).toBe(0), { interval: 1 });
    }
    const [head, ...stripes] = media(server);
    expect([head?.start, head?.last]).toEqual([0, 16 * MIB - 1]);
    // The last read's target, 62 MiB and 128 KiB, is short of the file's end.
    const odd = stripes.map((r) => r.last - r.start + 1).filter((length) => length !== 2 * MIB);
    expect(odd, "ranges that are not 2 MiB").toEqual([]);
    expect(stripes.length).toBeGreaterThan(20);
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

  it("holds one slot back from a lone stretch while its warm head is in flight, for a second", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The head's response carries the size, but no body byte arrives, and the stripes stay in flight.
    server.fault = (request) =>
      !isProbe(request) && mediaIndex(server, request) <= 2 ? { kind: "holdBody" } : undefined;
    const { reader } = await opened(server);
    const reading = readBytes(reader, 0, 20 * MIB);
    reading.catch(() => undefined);
    let second: Promise<Uint8Array> | undefined;
    try {
      await vi.waitFor(() => expect(media(server).length).toBe(3));
      for (let i = 0; i < 5; i++) await tick();
      // The head and two stripes: the lone stretch leaves the fourth slot free.
      expect(media(server).length).toBe(3);
      expect(server.maxInFlight).toBe(3);

      // The second stretch (the cue read) is requested at once, before any media range completes.
      // The first read's target is 52 MiB and 128 KiB, so the cue read lies past it, at 60 MiB.
      second = readBytes(reader, 60 * MIB, 60 * MIB + KIB);
      second.catch(() => undefined);
      await vi.waitFor(() => expect(media(server).length).toBe(4));
      expect(media(server)[3]?.start).toBeGreaterThanOrEqual(32 * MIB);
      // Only the probe has completed.
      expect(server.completed).toBe(1);

      server.releaseHeld();
      expect(same(await reading, server.bytes.subarray(0, 20 * MIB))).toBe(true);
      expect(same(await second, server.bytes.subarray(60 * MIB, 60 * MIB + KIB))).toBe(true);
    } finally {
      server.releaseHeld();
      await reading.catch(() => undefined);
      await second?.catch(() => undefined);
    }
  });

  it("gives a lone stretch all 4 slots once its warm head range has completed", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The head completes; every stripe stays in flight, so only the slot limit can stop a fourth.
    server.fault = (request) =>
      !isProbe(request) && request.start > 0 ? { kind: "holdBody" } : undefined;
    const { reader } = await opened(server);
    const reading = readBytes(reader, 0, 20 * MIB);
    reading.catch(() => undefined);
    try {
      // No seek and no second stretch: the warm head is still open, but the reserve is over.
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      expect(media(server).length).toBe(5);
      // The three held stripes fill the stripe URL's lanes; the head's slot, freed now, goes to
      // the plan URL.
      expect(media(server).filter((r) => r.url === STRIPE_URL).length).toBe(3);
      expect(media(server)[4]?.url).toBe(HEAD_URL);
      expect(media(server)[4]?.start).toBe(22 * MIB);
      server.releaseHeld();
      expect(same(await reading, server.bytes.subarray(0, 20 * MIB))).toBe(true);
    } finally {
      server.releaseHeld();
      await reading.catch(() => undefined);
    }
  });

  it("gives the first stretch all 4 slots once a second stretch has started", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The first stretch's ranges, the head included, stay in flight until released.
    server.fault = (request) =>
      !isProbe(request) && request.start < 32 * MIB ? { kind: "holdBody" } : undefined;
    const { reader } = await opened(server);
    // A 1 KiB read keeps the first target at 32 MiB and 129 KiB, so 40 MiB starts a stretch.
    const reading = readBytes(reader, 0, KIB);
    reading.catch(() => undefined);
    try {
      await vi.waitFor(() => expect(media(server).length).toBe(3));
      // The second stretch is served and settles.
      expect(
        same(
          await readBytes(reader, 40 * MIB, 40 * MIB + KIB),
          server.bytes.subarray(40 * MIB, 40 * MIB + KIB),
        ),
      ).toBe(true);
      // The head is still in flight and nothing has seeked, but the reserve ended when the
      // second stretch started.
      await vi.waitFor(() => {
        expect(media(server).some((request) => request.start === 20 * MIB)).toBe(true);
        expect(server.inFlight).toBe(4);
      });
      server.releaseHeld();
      expect(same(await reading, server.bytes.subarray(0, KIB))).toBe(true);
    } finally {
      server.releaseHeld();
      await reading.catch(() => undefined);
    }
  });

  it("holds at most 4 of a stretch's own ranges past its furthest read, delivered or not", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) =>
      !isProbe(request) && mediaIndex(server, request) === 0 ? { kind: "holdBody" } : undefined;
    const { reader } = await opened(server);
    const reading = readBytes(reader, 0, 20 * MIB);
    reading.catch(() => undefined);
    try {
      // The head's size answer lets stripes start; its body is held. The read's own bytes past
      // the head (16 to 20 MiB) land and count no longer, so after them only three ranges past the
      // read may start, beside the head. The probe completed too.
      await vi.waitFor(() => expect(server.completed).toBe(1 + 5));
      for (let i = 0; i < 5; i++) await tick();
      expect(media(server).length).toBe(6);
      expect(media(server).at(-1)?.start).toBe(24 * MIB);
      server.releaseHeld();
      expect(same(await reading, server.bytes.subarray(0, 20 * MIB))).toBe(true);
    } finally {
      server.releaseHeld();
      await reading.catch(() => undefined);
    }
  });

  it("sends the first range of a stretch to the plan URL while the warm head is open", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader } = await opened(server);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    expect(media(server)[0]?.url).toBe(HEAD_URL);
    expect(
      media(server)
        .slice(1, 4)
        .every((r) => r.url === STRIPE_URL),
    ).toBe(true);
    expect(server.maxStripeInFlight).toBeLessThanOrEqual(3);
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

  // A stretch's cap counts only its own ranges: entries another stretch landed must not fill it.
  it("keeps starting a stretch's ranges past touching entries another stretch landed", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The open stretch's head stays in flight for the whole case.
    server.fault = (request) =>
      !isProbe(request) && mediaIndex(server, request) === 0 ? { kind: "holdBody" } : undefined;
    const { reader } = await opened(server);
    try {
      // A second stretch at 20 MiB, past the open stretch's 16 MiB head, lands 15 touching
      // entries: its 16 MiB head and fourteen whole ranges, up to 128 KiB short of its target, the
      // read's end plus the floor.
      const secondEnd = 32 * MIB + 32 * MIB;
      await readBytes(reader, 20 * MIB, 32 * MIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(1));
      const fromSecond = media(server).filter((r) => r.start >= 20 * MIB);
      expect(fromSecond.length).toBe(15);
      expect(Math.max(...fromSecond.map((r) => r.last))).toBe(secondEnd - 1);
      // The open stretch reads ahead behind its held head, up to the second stretch's entries.
      void reader.read(0, 1);
      await vi.waitFor(() => expect(server.inFlight).toBe(1));
      expect(media(server).filter((r) => r.start >= 16 * MIB && r.start < 20 * MIB).length).toBe(2);
      // Its target now reaches past those entries, which are not its own: it starts a range there.
      void reader.read(0, 34 * MIB);
      await vi.waitFor(() => expect(media(server).some((r) => r.start >= secondEnd)).toBe(true));
    } finally {
      server.releaseHeld();
    }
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

  it("keeps the read-ahead its stretch has not reached, past the store's budget", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The open stretch's head stays in flight, so nothing has been delivered and every landed
    // range lies ahead of the stretch's next missing byte.
    server.fault = (request) =>
      !isProbe(request) && request.start === 0 ? { kind: "holdBody" } : undefined;
    const { reader } = await opened(server, { storeBytes: MIB });
    try {
      void reader.read(0, 1);
      // The stretch holds the head and three ranges of its own: 16, 18 and 20 MiB.
      await vi.waitFor(() => {
        expect(media(server).length).toBe(4);
        expect(server.inFlight).toBe(1);
      });
      for (let i = 0; i < 20; i++) await tick();
      expect(media(server).map((r) => r.start / MIB)).toEqual([0, 16, 18, 20]);
      // The three ranges are 6 MiB, over the 1 MiB budget, and every one is still stored.
      for (const at of [16, 18, 20].map((mib) => mib * MIB)) {
        const stored = reader.read(at, at + KIB);
        expect(stored, `stored at ${at / MIB} MiB`).toBeInstanceOf(Uint8Array);
        expect(same(stored as Uint8Array, server.bytes.subarray(at, at + KIB))).toBe(true);
      }
      // The reads raise the target, so read-ahead past 22 MiB may start, but nothing below it.
      expect(media(server).every((r, i) => i < 4 || r.start >= 22 * MIB)).toBe(true);
    } finally {
      server.releaseHeld();
    }
  });

  // With the read-ahead past half the store, the bytes that landed longest ago are read-ahead the
  // reads have not reached yet, not the bytes they have passed.
  it("evicts the bytes reads have passed before the read-ahead they have not reached", async () => {
    const size = 120 * MIB;
    const server = new FakeServer(pattern(size));
    const { reader } = await opened(server, { storeBytes: 48 * MIB });
    for (let at = 0; at < 80 * MIB; at += MIB) {
      expect(same(await readBytes(reader, at, at + MIB), server.bytes.subarray(at, at + MIB))).toBe(
        true,
      );
      await vi.waitFor(() => expect(server.inFlight).toBe(0), { interval: 1 });
    }
    // Every byte is fetched once: the sum of the ranges equals the bytes they cover.
    const ranges = media(server)
      .map((r) => [r.start, r.last + 1] as const)
      .sort((a, b) => a[0] - b[0]);
    let covered = 0;
    let end = 0;
    for (const [start, last] of ranges) {
      covered += Math.max(0, last - Math.max(start, end));
      end = Math.max(end, last);
    }
    const fetched = ranges.reduce((sum, [start, last]) => sum + last - start, 0);
    expect(fetched - covered, "bytes fetched more than once").toBe(0);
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

  it("evicts the entries past a failed range once reads move on, before any seek", async () => {
    const server = new FakeServer(pattern(200 * MIB));
    server.fault = (request) => (request.start === 16 * MIB ? { kind: "fetchError" } : undefined);
    const getRetryDelay = vi.fn((attempts: number) => (attempts < 2 ? 0 : null));
    const { reader } = await opened(server, { getRetryDelay, storeBytes: 8 * MIB });
    await readBytes(reader, 0, 16 * MIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    // The stretch stopped at 16 MiB; its range at 18 MiB had landed and is past its target.
    expect(media(server).map((r) => r.start / MIB)).toEqual([0, 16, 18, 16, 16]);
    for (let at = 30 * MIB; at < 150 * MIB; at += 5 * MIB)
      await readBytes(reader, at, at + 5 * MIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    expect(reader.read(18 * MIB, 18 * MIB + KIB)).not.toBeInstanceOf(Uint8Array);
  });

  // A stretch plans its last 129 KiB only when a read moves its target a range further, so that
  // tail alone is no work. When the store has evicted the stretch's every entry and nothing waits
  // for it, the stretch is done: it must not stay in the scheduler until a seek.
  it("retires a stretch whose last entry the store evicted, with a tail short of a range left", async () => {
    const server = new FakeServer(pattern(200 * MIB));
    const { reader } = await opened(server, { storeBytes: 8 * MIB });
    const stretchStarts = () =>
      (reader as unknown as { stretches: Array<{ start: number }> }).stretches.map((s) => s.start);
    await readBytes(reader, 0, KIB);
    // The target is 32 MiB and 129 KiB: the stretch fetches 32 MiB and leaves the 129 KiB tail.
    await vi.waitFor(() => {
      expect(server.inFlight).toBe(0);
      expect(media(server).reduce((sum, r) => sum + (r.last - r.start + 1), 0)).toBe(32 * MIB);
    });
    expect(stretchStarts()).toEqual([0]);
    for (let at = 40 * MIB; at < 150 * MIB; at += 5 * MIB)
      await readBytes(reader, at, at + 5 * MIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    expect(stretchStarts(), "start of every stretch left").not.toContain(0);
  });

  it("errors the streams waiting on or past a failed read-ahead range and plans nothing past it", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) => (request.start === 20 * MIB ? { kind: "fetchError" } : undefined);
    const getRetryDelay = vi.fn((attempts: number) => (attempts < 2 ? 0 : null));
    const { reader } = await opened(server, { getRetryDelay });
    await readBytes(reader, 0, KIB);
    // A stream waits on bytes the read-ahead has not fetched yet; its range fails on the stripe
    // URL, then twice on the plan URL. A second stream waits further on, as a second Mediabunny
    // read worker does, at bytes no range has started when the stretch stops at the failed one.
    const at = 20 * MIB;
    const waiting = readBytes(reader, at, at + KIB);
    const past = settled(readBytes(reader, 30 * MIB, 30 * MIB + KIB));
    await expect(waiting).rejects.toThrow();
    await vi.waitFor(() => {
      expect(getRetryDelay).toHaveBeenCalledTimes(2);
      expect(server.inFlight).toBe(0);
    });
    expect(await past()).toBeInstanceOf(TypeError);
    expect(media(server).some((r) => r.start <= 30 * MIB && 30 * MIB <= r.last)).toBe(false);
    const asked = media(server).length;
    for (let i = 0; i < 20; i++) await tick();
    expect(media(server).length).toBe(asked);
    expect(getRetryDelay).toHaveBeenCalledTimes(2);
  });

  // A stretch at 40 MiB fails at 56 MiB while a read waits at 64 MiB. The open stretch, held at
  // its 16 MiB range, has its target raised first: past 64 MiB it will fetch the waiting read's
  // bytes, so that read stays; exactly at 64 MiB it stops below them, as `wants()` does. A target
  // 1 MiB past them leaves less than a whole range there, which the waiting read is fetched for.
  it.each([
    ["is served by another stretch that will fetch it", 40 * MIB, true],
    [
      "is served by a stretch whose target is less than a range past it",
      33 * MIB - 128 * KIB,
      true,
    ],
    ["errors at another stretch's target, its next byte", 32 * MIB - 128 * KIB, false],
  ])("a stream waiting past a failed range %s", async (_name, raisedEnd, served) => {
    const server = new FakeServer(pattern(200 * MIB));
    let failures = 0;
    server.fault = (request): Fault | undefined => {
      if (request.start === 16 * MIB) return { kind: "holdBody" };
      if (request.start !== 56 * MIB || failures >= 3) return undefined;
      failures++;
      return { kind: "fetchError" };
    };
    const getRetryDelay = vi.fn((attempts: number) => (attempts < 2 ? 0 : null));
    const { reader } = await opened(server, { getRetryDelay });
    const at = 64 * MIB;
    const reads = [readBytes(reader, 40 * MIB, 40 * MIB + KIB)];
    reads.push(readBytes(reader, 10 * MIB, raisedEnd), readBytes(reader, at, at + KIB));
    const waiting = settled(reads[2]!);
    reads.forEach((read) => read.catch(() => undefined));
    try {
      await vi.waitFor(() => expect(getRetryDelay).toHaveBeenCalledTimes(2));
      for (let i = 0; i < 20; i++) await tick();
      if (!served) {
        expect(await waiting()).toBeInstanceOf(TypeError);
        return;
      }
      expect(await waiting()).toBe("pending");
      server.releaseHeld();
      expect(same(await reads[2]!, server.bytes.subarray(at, at + KIB))).toBe(true);
    } finally {
      server.releaseHeld();
      reader.dispose();
      await Promise.allSettled(reads);
    }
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

  it("joins a read that starts exactly at a stretch's target to that stretch", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader } = await opened(server);
    // The open stretch's target is the end of its head, 16 MiB. A read there is inside it, so the
    // range that fetches it is a 2 MiB range; a stretch of its own would start with a 16 MiB head.
    void reader.read(16 * MIB, 16 * MIB + KIB);
    await vi.waitFor(() => expect(media(server).some((r) => r.start === 16 * MIB)).toBe(true));
    const range = media(server).find((r) => r.start === 16 * MIB)!;
    expect(range.last - range.start + 1).toBe(2 * MIB);
  });
});
