/**
 * `RangeReader` after a seek while the ranges planned before it hold every slot and send nothing:
 * the abort that frees a slot for a read made after the seek, and the stretch's range limit.
 * Request counts refer to media requests (`media(server)`, every request but the open's probe).
 */
import { ReadableStream } from "node:stream/web";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { RetryDelay } from "./rangeRequest";
import {
  disposeReaders,
  FakeServer,
  HEAD_URL,
  KIB,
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
  vi.unstubAllGlobals();
});

describe("RangeReader after a seek, with every slot held by old ranges that send nothing", () => {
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
    // Reading on, the stretch reads ahead again: the silent ranges hold nothing up.
    for (let mib = 31; mib < 40; mib++) {
      const got = await readBytes(reader, mib * MIB, (mib + 1) * MIB);
      expect(same(got, server.bytes.subarray(mib * MIB, (mib + 1) * MIB))).toBe(true);
    }
    await vi.waitFor(() => expect(media(server).some((r) => r.start >= 48 * MIB)).toBe(true));
  });

  // The open stretch, current again, reaches past the waiting read with its target but plans its
  // own read-ahead next: the freed slot must go to the stretch the read is in.
  it("gives the freed slot to the stretch the waiting read is in", async () => {
    const server = new FakeServer(pattern(SIZE));
    const answered = new Set([0, 20, 40, 46].map((mib) => mib * MIB));
    server.fault = (request) => {
      if (answered.has(request.start)) return undefined;
      if (request.start === 22 * MIB) return { kind: "holdBody", gate: "late" };
      return { kind: "holdBodyUntilAbort" };
    };
    const { reader } = await opened(server, {}, HEAD_URL);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => expect(media(server).length).toBe(5));
    await vi.waitFor(() => expect(server.inFlight).toBe(3));
    void readBytes(reader, 60 * MIB, 60 * MIB + KIB).catch(() => undefined);
    await vi.waitFor(() => expect(server.inFlight).toBe(4));
    await reader.seek();
    // A stretch at 40 MiB, then a read that makes the open stretch current with its target past
    // 46 MiB; the range at 22 MiB lands after both, and the stretch at 40 MiB takes its slot.
    await readBytes(reader, 40 * MIB, 40 * MIB + KIB);
    await vi.waitFor(() => expect(media(server).some((r) => r.start === 42 * MIB)).toBe(true));
    await readBytes(reader, 20 * MIB, 22 * MIB);
    server.releaseHeld("late");
    await vi.waitFor(() => expect(media(server).some((r) => r.start === 44 * MIB)).toBe(true));
    // The read is in the stretch at 40 MiB. The open stretch is first in line now; given the slot,
    // it would ask for 16 MiB again, behind its furthest read.
    const reading = readBytes(reader, 46 * MIB, 46 * MIB + KIB);
    reading.catch(() => undefined);
    const requested = () => media(server).some((r) => r.start === 46 * MIB);
    await vi.waitFor(() => expect(requested(), "a request for the waiting read").toBe(true));
    expect(same(await reading, server.bytes.subarray(46 * MIB, 46 * MIB + KIB))).toBe(true);
  });

  // A read made after the seek, 8 MiB past where the open stretch is current again: the freed slot
  // must ask for the read's bytes, not the stretch's next missing byte behind it, and so must the
  // slots that free after it while the read still needs bytes.
  it("starts the freed slot's range at the waiting read's first missing byte", async () => {
    const server = new FakeServer(pattern(SIZE));
    const answered = new Set([0, 20, 30, 32, 34].map((mib) => mib * MIB));
    server.fault = (request) =>
      answered.has(request.start) ? undefined : { kind: "holdBodyUntilAbort" };
    const { reader } = await opened(server, {}, HEAD_URL);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => expect(media(server).length).toBe(5));
    await vi.waitFor(() => expect(server.inFlight).toBe(3));
    void readBytes(reader, 60 * MIB, 60 * MIB + KIB).catch(() => undefined);
    await vi.waitFor(() => expect(server.inFlight).toBe(4));
    await reader.seek();
    await readBytes(reader, 20 * MIB, 22 * MIB);
    const reading = readBytes(reader, 30 * MIB, 35 * MIB);
    reading.catch(() => undefined);
    const requested = () => media(server).some((r) => r.start === 30 * MIB);
    await vi.waitFor(() => expect(requested(), "a request for the waiting read").toBe(true));
    expect(same(await reading, server.bytes.subarray(30 * MIB, 35 * MIB))).toBe(true);
  });
});
