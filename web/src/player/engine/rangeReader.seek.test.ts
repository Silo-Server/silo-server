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
  isProbe,
  KIB,
  makeReader,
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
    // The open stretch's 4 ranges, from 16 MiB, stay in flight until they are released; the first
    // one ends when it is aborted, as a closed connection does.
    server.fault = (request): Fault | undefined => {
      if (request.start < 16 * MIB || request.start >= 24 * MIB) return undefined;
      return request.start === 16 * MIB ? { kind: "holdBodyUntilAbort" } : { kind: "holdBody" };
    };
    const { reader } = await opened(server);
    let reading: Promise<Uint8Array> | undefined;
    try {
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      const old = media(server).filter((r) => r.start >= 16 * MIB);
      expect(old.map((r) => r.start)).toEqual([16, 18, 20, 22].map((mib) => mib * MIB));
      await reader.seek();
      const before = media(server).length;
      // The first read after the seek starts a stretch at 40 MiB, outside every old range, and
      // takes the slot of the old range that owes the most bytes, the first of four equals.
      reading = readBytes(reader, 40 * MIB, 40 * MIB + KIB);
      reading.catch(() => undefined);
      const requested = () => media(server).some((r) => r.start === 40 * MIB);
      await vi.waitFor(() => expect(requested(), "a request for the new read").toBe(true));
      expect(same(await reading, server.bytes.subarray(40 * MIB, 40 * MIB + KIB))).toBe(true);
      expect(old.map((r) => r.signal.aborted)).toEqual([true, false, false, false]);
      server.releaseHeld();
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      // The slots the other old ranges free go to the new stretch: its ranges follow in order,
      // and the old stretch plans nothing.
      const fresh = media(server).slice(before);
      expect(fresh.length).toBeGreaterThanOrEqual(4);
      expect(fresh[0]!.start).toBe(40 * MIB);
      expect(fresh.every((r) => r.start >= 40 * MIB)).toBe(true);
      // The old ranges that ended kept their bytes: a read in them asks for nothing again.
      expect(
        same(
          await readBytes(reader, 18 * MIB, 18 * MIB + KIB),
          server.bytes.subarray(18 * MIB, 18 * MIB + KIB),
        ),
      ).toBe(true);
      expect(media(server).filter((r) => r.start === 18 * MIB).length).toBe(1);
    } finally {
      server.releaseHeld();
      await reading?.catch(() => undefined);
    }
  });

  describe("with every slot held by old ranges that send nothing", () => {
    // One URL, as for a proxy node or the page's own origin: the old ranges' bodies stay open
    // until they are aborted, the read-ahead of the open stretch from 16 MiB to 24 MiB.
    const held = (request: Served): Fault | undefined => {
      const readAhead = request.start >= 16 * MIB && request.start < 24 * MIB;
      return readAhead ? { kind: "holdBodyUntilAbort" } : undefined;
    };

    it("aborts one old range for the first read after a seek and keeps the others", async () => {
      const server = new FakeServer(pattern(SIZE));
      server.fault = held;
      const getRetryDelay = vi.fn<RetryDelay>(() => 0);
      const { reader } = await opened(server, { getRetryDelay }, HEAD_URL);
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      const old = media(server).filter((r) => r.start >= 16 * MIB);
      expect(old.map((r) => r.start)).toEqual([16, 18, 20, 22].map((mib) => mib * MIB));
      await reader.seek();
      const before = media(server).length;
      // Without the abort no request for 40 MiB is ever sent: the old ranges stay held.
      const reading = readBytes(reader, 40 * MIB, 41 * MIB);
      reading.catch(() => undefined);
      const requested = () => media(server).some((r) => r.start === 40 * MIB);
      await vi.waitFor(() => expect(requested(), "a request for the new read").toBe(true));
      const got = await reading;
      expect(same(got, server.bytes.subarray(40 * MIB, 41 * MIB))).toBe(true);
      // The new stretch reads on with the slot it has, while the other three old ranges stay held.
      await vi.waitFor(() => expect(server.inFlight).toBe(3), { timeout: 5000 });
      expect(old.map((r) => r.signal.aborted)).toEqual([true, false, false, false]);
      expect(
        media(server)
          .slice(before)
          .every((r) => r.start >= 40 * MIB),
      ).toBe(true);
      // The abort is no failure: no retry, no outage report, and no second request for its bytes.
      expect(getRetryDelay).not.toHaveBeenCalled();
      expect(media(server).filter((r) => r.start === 16 * MIB).length).toBe(1);
    });

    it("aborts no range when a slot is free for the first read after a seek", async () => {
      const server = new FakeServer(pattern(SIZE));
      // The range at 22 MiB completes: three old ranges are in flight, so one slot is free.
      server.fault = (request) => (request.start === 22 * MIB ? undefined : held(request));
      const { reader } = await opened(server, {}, HEAD_URL);
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(media(server).length).toBe(5));
      await vi.waitFor(() => expect(server.inFlight).toBe(3));
      const old = media(server).filter((r) => r.start >= 16 * MIB && r.start < 22 * MIB);
      expect(old.map((r) => r.start)).toEqual([16, 18, 20].map((mib) => mib * MIB));
      await reader.seek();
      const got = await readBytes(reader, 40 * MIB, 41 * MIB);
      expect(same(got, server.bytes.subarray(40 * MIB, 41 * MIB))).toBe(true);
      expect(old.map((r) => r.signal.aborted)).toEqual([false, false, false]);
    });

    it("aborts a range other than the one a waiting read needs", async () => {
      const server = new FakeServer(pattern(SIZE));
      server.fault = held;
      const { reader } = await opened(server, {}, HEAD_URL);
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      const old = media(server).filter((r) => r.start >= 16 * MIB);
      expect(old.map((r) => r.start)).toEqual([16, 18, 20, 22].map((mib) => mib * MIB));
      await reader.seek();
      // The read lies in the old range at 16 MiB, which sends nothing: no new request serves it.
      void readBytes(reader, 16 * MIB, 16 * MIB + KIB).catch(() => undefined);
      const before = media(server).length;
      for (let i = 0; i < 5; i++) await tick();
      expect(old.map((r) => r.signal.aborted)).toEqual([false, false, false, false]);
      expect(media(server).length).toBe(before);
      // A read past the old stretch's target starts a stretch of its own, which needs a new range
      // and frees one slot, from a range no read waits on.
      void readBytes(reader, 60 * MIB, 60 * MIB + KIB).catch(() => undefined);
      const started = () => media(server).length - before;
      await vi.waitFor(() => {
        expect(started(), "ranges started for the new read").toBeGreaterThan(0);
      });
      expect(old.map((r) => r.signal.aborted)).toEqual([false, true, false, false]);
    });

    it("aborts one old range for one read that needs several ranges", async () => {
      const server = new FakeServer(pattern(SIZE));
      server.fault = held;
      const { reader } = await opened(server, {}, HEAD_URL);
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      const old = media(server).filter((r) => r.start >= 16 * MIB);
      await reader.seek();
      // 5 MiB, like a cluster: the new stretch plans three ranges, each in the one slot it has.
      const reading = readBytes(reader, 40 * MIB, 45 * MIB);
      reading.catch(() => undefined);
      const requested = () => media(server).some((r) => r.start === 40 * MIB);
      await vi.waitFor(() => expect(requested(), "a request for the new read").toBe(true));
      const got = await reading;
      expect(same(got, server.bytes.subarray(40 * MIB, 45 * MIB))).toBe(true);
      const aborted = old.filter((r) => r.signal.aborted).length;
      expect(aborted, "old ranges aborted for one read").toBe(1);
    });

    it("aborts one old range for two reads that overlap", async () => {
      const server = new FakeServer(pattern(SIZE));
      server.fault = held;
      const { reader } = await opened(server, {}, HEAD_URL);
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      const old = media(server).filter((r) => r.start >= 16 * MIB);
      await reader.seek();
      // Mediabunny reads a cluster's header and then its body, which starts a few bytes before the
      // header's end.
      const reading = Promise.all([
        readBytes(reader, 40 * MIB, 45 * MIB),
        readBytes(reader, 40 * MIB + 16, 44 * MIB),
      ]);
      reading.catch(() => undefined);
      const requested = () => media(server).some((r) => r.start === 40 * MIB);
      await vi.waitFor(() => expect(requested(), "a request for the new read").toBe(true));
      await reading;
      const aborted = old.filter((r) => r.signal.aborted).length;
      expect(aborted, "old ranges aborted for two overlapping reads").toBe(1);
    });

    it("frees a slot for a stretch that holds its own most ranges, some landed and some silent", async () => {
      const server = new FakeServer(pattern(SIZE));
      // The first request at 16, 18 and 20 MiB and at 60 MiB sends nothing until aborted; a request
      // for the same bytes after it is answered.
      const silent = new Set([16, 18, 20, 60].map((mib) => mib * MIB));
      server.fault = (request) =>
        silent.delete(request.start) ? { kind: "holdBodyUntilAbort" } : undefined;
      const getRetryDelay = vi.fn<RetryDelay>(() => 0);
      const { reader } = await opened(server, { getRetryDelay }, HEAD_URL);
      await readBytes(reader, 0, KIB);
      // The open stretch holds 4 ranges: three silent and the one at 22 MiB, which landed.
      await vi.waitFor(() => expect(media(server).length).toBe(5));
      await vi.waitFor(() => expect(server.inFlight).toBe(3));
      const old = media(server).filter((r) => r.start >= 16 * MIB && r.start < 22 * MIB);
      expect(old.map((r) => r.start)).toEqual([16, 18, 20].map((mib) => mib * MIB));
      // Another stretch takes the free slot with a silent request, so all 4 slots are held.
      void readBytes(reader, 60 * MIB, 60 * MIB + KIB).catch(() => undefined);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      await reader.seek();
      // The first read after the seek lies past the landed range, in the open stretch's target.
      const reading = readBytes(reader, 25 * MIB, 25 * MIB + KIB);
      reading.catch(() => undefined);
      const requested = () => media(server).some((r) => r.start === 24 * MIB);
      await vi.waitFor(() => expect(requested(), "a request for the new read").toBe(true));
      expect(same(await reading, server.bytes.subarray(25 * MIB, 25 * MIB + KIB))).toBe(true);
      // The other stretch's 16 MiB head owes the most bytes, so it goes; the open stretch's
      // silent ranges stay.
      const other = media(server).find((r) => r.start === 60 * MIB)!;
      expect([...old, other].map((r) => r.signal.aborted)).toEqual([false, false, false, true]);
      expect(getRetryDelay).not.toHaveBeenCalled();
    });

    // A range from byte 0 starts a play in the activity log, so the open stretch would ask for
    // byte 0 again if its silent warm head were the range aborted.
    it("aborts no range from byte 0", async () => {
      const server = new FakeServer(pattern(SIZE));
      const silent = new Set([0, 16, 18, 60].map((mib) => mib * MIB));
      server.fault = (request) =>
        silent.delete(request.start) ? { kind: "holdBodyUntilAbort" } : undefined;
      const { reader } = await opened(server, {}, HEAD_URL);
      void readBytes(reader, 0, KIB).catch(() => undefined);
      await vi.waitFor(() => expect(server.inFlight).toBe(3));
      void readBytes(reader, 60 * MIB, 60 * MIB + KIB).catch(() => undefined);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      await reader.seek();
      const got = await readBytes(reader, 30 * MIB, 30 * MIB + KIB);
      expect(same(got, server.bytes.subarray(30 * MIB, 30 * MIB + KIB))).toBe(true);
      expect(media(server).filter((r) => r.start === 0).length, "requests from byte 0").toBe(1);
    });

    // The ranges that land past the silent ones count against the stretch's limit and never move
    // on, so without the waiting read lifting it the stretch stops 2 ranges short of the read.
    it("serves a read several ranges past the stretch's silent ranges", async () => {
      const server = new FakeServer(pattern(SIZE));
      const silent = new Set([16, 18, 20, 60].map((mib) => mib * MIB));
      server.fault = (request) =>
        silent.delete(request.start) ? { kind: "holdBodyUntilAbort" } : undefined;
      const { reader } = await opened(server, {}, HEAD_URL);
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(media(server).length).toBe(5));
      await vi.waitFor(() => expect(server.inFlight).toBe(3));
      void readBytes(reader, 60 * MIB, 60 * MIB + KIB).catch(() => undefined);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      await reader.seek();
      const reading = readBytes(reader, 30 * MIB, 30 * MIB + KIB);
      reading.catch(() => undefined);
      const requested = () => media(server).some((r) => r.start === 30 * MIB);
      await vi.waitFor(() => expect(requested(), "a request for the new read").toBe(true));
      expect(same(await reading, server.bytes.subarray(30 * MIB, 30 * MIB + KIB))).toBe(true);
    });
  });

  // The worker reports an outage to the page for each failure `getRetryDelay` hears of, and the
  // page then tells the player the stream stalled. A range a seek left running serves no read at
  // the new position, so its connection reset is no outage there: the reader marks it quiet.
  it("marks a transport failure of a range a seek left behind as quiet", async () => {
    const server = new FakeServer(pattern(SIZE));
    const reset = new Set<number>();
    // The open stretch's ranges, 16 to 24 MiB, stay in flight until released, then reset once.
    server.fault = (request): Fault | undefined => {
      if (request.start < 16 * MIB || request.start >= 24 * MIB || reset.has(request.start)) {
        return undefined;
      }
      reset.add(request.start);
      return { kind: "holdBodyThenError" };
    };
    const getRetryDelay = vi.fn<RetryDelay>(() => 0);
    const { reader } = await opened(server, { getRetryDelay });
    let reading: Promise<Uint8Array> | undefined;
    try {
      await readBytes(reader, 0, KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(4));
      await reader.seek();
      reading = readBytes(reader, 40 * MIB, 40 * MIB + KIB);
      reading.catch(() => undefined);
      server.releaseHeld();
      // The new position reads fine while the old ranges reset and retry.
      expect(same(await reading, server.bytes.subarray(40 * MIB, 40 * MIB + KIB))).toBe(true);
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      // Only the range on the plan URL asks `getRetryDelay`: a stripe range's failure moves it to
      // the plan URL with no retry.
      const quiet = getRetryDelay.mock.calls.map((call) => call[3]);
      expect(quiet, "failures reported as quiet after the seek").toEqual([true]);
    } finally {
      server.releaseHeld();
      await reading?.catch(() => undefined);
    }
  });

  it("reports a transport failure of a range the current position waits for", async () => {
    const server = new FakeServer(pattern(SIZE));
    let failed = false;
    server.fault = (request) => {
      if (failed || request.start !== 16 * MIB) return undefined;
      failed = true;
      return { kind: "fetchError" };
    };
    const getRetryDelay = vi.fn<RetryDelay>(() => 0);
    // One URL, so the failure is retried and not moved to the plan URL.
    const { reader } = await opened(server, { getRetryDelay }, HEAD_URL);
    expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
      true,
    );
    expect(getRetryDelay.mock.calls.map((call) => call[3] ?? false)).toEqual([false]);
  });

  it("starts no range for an old stretch after it", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The range at 16 MiB holds the open stretch at its 4 ranges until it is released.
    server.fault = (request) => (request.start === 16 * MIB ? { kind: "holdBody" } : undefined);
    const { reader } = await opened(server);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(1));
    const asked = media(server).length;
    await reader.seek();
    server.releaseHeld();
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    for (let i = 0; i < 5; i++) await tick();
    expect(media(server).length).toBe(asked);
  });

  it("serves a straggler read at the old position without aborting the new stretch's ranges", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) =>
      request.start >= 40 * MIB ? { kind: "holdBodyUntilAbort" } : undefined;
    const { reader } = await opened(server);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    await reader.seek();
    const before = media(server).length;
    void reader.read(40 * MIB, 40 * MIB + KIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(4));
    const fresh = media(server).slice(before);
    // The old playback's pump reads once more, at the old position.
    expect(same(await readBytes(reader, KIB, 2 * KIB), server.bytes.subarray(KIB, 2 * KIB))).toBe(
      true,
    );
    expect(fresh.some((r) => r.signal.aborted)).toBe(false);
    expect(server.inFlight).toBe(4);
  });

  it("gives a lone stretch all 4 slots once a seek ends the warm head", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The first four media ranges stay in flight, so only the slot limit can stop a fourth.
    server.fault = (request) =>
      !isProbe(request) && mediaIndex(server, request) <= 3 ? { kind: "holdBody" } : undefined;
    const { reader } = await opened(server);
    const reading = readBytes(reader, 0, 20 * MIB);
    reading.catch(() => undefined);
    try {
      await vi.waitFor(() => expect(media(server).length).toBe(3));
      for (let i = 0; i < 5; i++) await tick();
      expect(media(server).length).toBe(3);
      await reader.seek();
      // A read inside the held stretch's span makes it current again, with the reserve over.
      void reader.read(10 * MIB, 10 * MIB + KIB);
      await vi.waitFor(() => expect(media(server).length).toBe(4));
      expect(server.maxInFlight).toBe(4);
    } finally {
      server.releaseHeld();
      await reading.catch(() => undefined);
    }
  });

  it("starts a new stretch with 2 MiB ranges, three on the stripe URL, after it", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader } = await opened(server);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    await reader.seek();
    const before = media(server).length;
    await readBytes(reader, 40 * MIB, 40 * MIB + KIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    const fresh = media(server).slice(before);
    expect(fresh.length).toBeGreaterThanOrEqual(4);
    // Not a head range: 2 MiB, and the first three go to the stripe URL. The fourth finds it full.
    expect(fresh[0]!.last - fresh[0]!.start + 1).toBe(2 * MIB);
    expect(fresh.slice(0, 3).every((r) => r.url === STRIPE_URL)).toBe(true);
    expect(fresh[3]?.url).toBe(HEAD_URL);
  });

  it.each([
    ["a 502", { kind: "status", status: 502 }],
    ["a 404", { kind: "status", status: 404 }],
    ["a Content-Range without the file's size", { kind: "unknownSize" }],
    [
      "a Content-Range that names other bytes",
      { kind: "contentRange", value: `bytes 1-2/${SIZE}` },
    ],
    ["a Content-Range that names another file size", { kind: "total", total: SIZE + 1 }],
    ["a network error", { kind: "fetchError" }],
    ["a body-read error", { kind: "bodyError", afterBytes: 512 * KIB }],
    ["a short body", { kind: "short", bytes: 256 * KIB }],
    ["a body longer than its range", { kind: "long", extra: 1 }],
  ] satisfies Array<[string, Fault]>)(
    "keeps every range on the plan URL after it, once the stripe URL failed with %s",
    async (_name, fault) => {
      const server = new FakeServer(pattern(SIZE));
      server.fault = (request) =>
        request.url === STRIPE_URL && !isProbe(request) ? fault : undefined;
      const { reader } = await opened(server, { getRetryDelay: () => 0 });
      expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
        true,
      );
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      await reader.seek();
      const before = media(server).length;
      const stripeBefore = media(server).filter((r) => r.url === STRIPE_URL).length;
      expect(
        same(
          await readBytes(reader, 40 * MIB, 41 * MIB),
          server.bytes.subarray(40 * MIB, 41 * MIB),
        ),
      ).toBe(true);
      expect(media(server).length).toBeGreaterThan(before);
      expect(media(server).filter((r) => r.url === STRIPE_URL).length).toBe(stripeBefore);
    },
  );
});

/**
 * The maintainer's post-seek stall measurement, as a model: about 63 s of play after a seek.
 * Every request waits 500 ms for its headers, then its body moves at 512 KiB/s (one connection
 * per request). The page plays 5 MiB clusters at 10 Mbit/s, each read one cluster ahead of the
 * playback clock. The bounds are main's figures under the same driver, with one 20 ms step of
 * tolerance; a figure past its bound is a regression to report, not a bound to loosen.
 */
describe("RangeReader after a seek, under the stall model", () => {
  const RATE = 512 * KIB;
  const HEADER_MS = 500;
  const CLUSTER = 5 * MIB;
  const CLUSTERS = 16;
  // 10 Mbit/s is 1.25e6 bytes per second.
  const PLAY_MS = (CLUSTER / 1_250_000) * 1000;
  const SEEK_AT = 40 * MIB;
  const STEP_MS = 20;
  const STEP_S = STEP_MS / 1000;
  const FIRST_CLUSTER_S = 4.502;
  const STALL_S = 0.307696044921875;

  function sleep(ms: number, signal?: AbortSignal): Promise<void> {
    return new Promise((resolve) => {
      const timer = setTimeout(resolve, ms);
      signal?.addEventListener(
        "abort",
        () => {
          clearTimeout(timer);
          resolve();
        },
        { once: true },
      );
    });
  }

  it("fetches the first cluster and plays on as main does", async () => {
    vi.useFakeTimers();
    const server = new FakeServer(new Uint8Array(200 * MIB));
    // Requests in flight, counted from the call, since the fake server sees a request only once
    // its headers are due.
    let inFlight = 0;
    let firstPending = false;
    let maxWhileFirstPending = 0;
    const count = (delta: number) => {
      inFlight += delta;
      if (firstPending) maxWhileFirstPending = Math.max(maxWhileFirstPending, inFlight);
    };
    const slow: FakeServer["fetch"] = async (input, init, run) => {
      const signal = init?.signal as AbortSignal;
      count(1);
      let open = true;
      const end = () => {
        if (open) count(-1);
        open = false;
      };
      signal.addEventListener("abort", end, { once: true });
      await sleep(HEADER_MS, signal);
      if (signal.aborted) throw new Error("aborted");
      const response = await server.fetch(input, init, run);
      const reader = response.body.getReader();
      const body = new ReadableStream<Uint8Array>({
        pull: async (controller) => {
          const { done, value } = await reader.read();
          if (done) {
            end();
            controller.close();
            return;
          }
          await sleep((value.length / RATE) * 1000, signal);
          if (signal.aborted) {
            controller.error(new Error("aborted"));
            return;
          }
          controller.enqueue(value);
        },
        cancel: () => {
          end();
          return reader.cancel();
        },
      });
      return { ...response, body };
    };
    const wrapped = Object.create(server) as FakeServer;
    wrapped.fetch = slow;
    const { reader } = makeReader(wrapped);
    const now = () => Date.now();

    let finished = false;
    const result = { firstClusterS: 0, stallS: 0 };
    const drive = (async () => {
      await reader.open();
      // The open: the first read, then the reader goes quiet, as it does while a page plays.
      await readBytes(reader, 0, KIB);
      // Quiet means nothing in flight for 3 s, past the gap between one range's end and the
      // next range's request.
      for (let quiet = 0; quiet < 3000; ) {
        await sleep(100);
        quiet = inFlight === 0 ? quiet + 100 : 0;
      }
      const start = now();
      await reader.seek();
      // One cluster lookup: the header, the header again and the body just after it.
      for (const [from, to] of [
        [SEEK_AT, SEEK_AT + 16],
        [SEEK_AT, SEEK_AT + 16],
        [SEEK_AT + 12, SEEK_AT + MIB],
      ] as [number, number][]) {
        await readBytes(reader, from, to);
      }
      firstPending = true;
      count(0);
      await readBytes(reader, SEEK_AT, SEEK_AT + CLUSTER);
      firstPending = false;
      const first = now();
      result.firstClusterS = (first - start) / 1000;
      let playing = first; // when playback of the cluster in hand began
      let stall = 0;
      for (let i = 1; i < CLUSTERS; i++) {
        await readBytes(reader, SEEK_AT + i * CLUSTER, SEEK_AT + (i + 1) * CLUSTER);
        const due = playing + PLAY_MS;
        const arrived = now();
        stall += Math.max(0, arrived - due);
        playing = Math.max(arrived, due);
        if (arrived < due) await sleep(due - arrived);
      }
      result.stallS = stall / 1000;
    })();
    drive.then(
      () => (finished = true),
      () => (finished = true),
    );
    // Up to 20 minutes of fake time: a slow variant still finishes and reports its figures.
    for (let guard = 0; !finished && guard < 60_000; guard++) {
      await vi.advanceTimersByTimeAsync(STEP_MS);
    }
    expect(finished, "the driver finished").toBe(true);
    await drive;
    // Each outcome is reported on its own, so a run shows every bound it misses.
    // The cause: 4 post-seek ranges in flight while the first cluster read is pending.
    expect.soft(maxWhileFirstPending, "post-seek requests in flight").toBeGreaterThanOrEqual(4);
    expect
      .soft(result.firstClusterS, "first cluster, seconds after seek()")
      .toBeLessThanOrEqual(FIRST_CLUSTER_S + STEP_S);
    expect
      .soft(result.stallS, "stall over clusters 2-16, seconds")
      .toBeLessThanOrEqual(STALL_S + STEP_S);
  }, 240_000);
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

  /**
   * After the seek the video pump trails the audio pump by about one read-ahead. The audio pump's
   * next read starts where its last one ended, so it continues that pump's own sequence; it says
   * nothing about the video pump, whose read-ahead the store must keep when it comes under
   * pressure, whatever the distance to the audio pump's new position.
   */
  it("keeps the trailing pump's read-ahead when the leading pump continues its own read", async () => {
    const trail = 20 * MIB; // past the warm head
    const lead = trail + FLOOR - MIB;
    const size = lead + 5 * MIB + FLOOR + 4 * MIB;
    const server = new FakeServer(new Uint8Array(size));
    // The store is smaller than the read-ahead, so it must evict something.
    const { reader } = makeReader(server, { storeBytes: Math.round(0.625 * FLOOR) });
    const idle = () => vi.waitFor(() => expect(server.inFlight).toBe(0), { interval: 1 });
    await reader.open();
    await idle();
    await reader.seek();
    await readBytes(reader, trail, trail + KIB);
    await idle();
    // The audio pump's first read after the seek lies just inside the video pump's read-ahead.
    await readBytes(reader, lead, lead + MIB);
    await idle();
    // Its next read starts where this one ended, and ends past the video pump's read-ahead.
    await readBytes(reader, lead + MIB, lead + 5 * MIB);
    await idle();
    const before = media(server).length;
    await readBytes(reader, trail + KIB, trail + 2 * KIB);
    await idle();
    const asked = media(server);
    const repeated = asked
      .slice(before)
      .filter((r) => asked.slice(0, before).some((o) => o.start <= r.last && r.start <= o.last))
      .map((r) => `${r.start}-${r.last}`);
    expect(repeated, "ranges that repeat bytes an earlier range asked for").toEqual([]);
  });
});
