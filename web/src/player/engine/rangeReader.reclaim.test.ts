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
  // until they are aborted, the read-ahead from 1 MiB to 11 MiB.
  const held = (request: Served): Fault | undefined => {
    const readAhead = request.start >= MIB && request.start < 11 * MIB;
    return readAhead ? { kind: "holdBodyUntilAbort" } : undefined;
  };

  it("aborts one old range for the first read after a seek and keeps the others", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = held;
    const getRetryDelay = vi.fn<RetryDelay>(() => 0);
    const { reader } = await opened(server, { getRetryDelay }, HEAD_URL);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => {
      expect(media(server).length).toBe(5);
      expect(server.inFlight).toBe(4);
    });
    const old = media(server).filter((r) => r.start >= MIB);
    expect(old.map((r) => r.start)).toEqual([1, 5, 7, 9].map((mib) => mib * MIB));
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
    expect(media(server).filter((r) => r.start === MIB).length).toBe(1);
  });

  it("aborts a range other than the one a waiting read needs", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = held;
    const { reader } = await opened(server, {}, HEAD_URL);
    await readBytes(reader, 0, KIB);
    await vi.waitFor(() => {
      expect(media(server).length).toBe(5);
      expect(server.inFlight).toBe(4);
    });
    const old = media(server).filter((r) => r.start >= MIB);
    expect(old.map((r) => r.start)).toEqual([1, 5, 7, 9].map((mib) => mib * MIB));
    await reader.seek();
    // The read lies in the old range at 1 MiB, which sends nothing: no new request serves it.
    void readBytes(reader, MIB, MIB + KIB).catch(() => undefined);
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

  // A range from byte 0 starts a play in the activity log, so going back to the start would ask for
  // byte 0 again if the open's silent range from there were aborted. The other old ranges hold
  // bytes that waiting reads need, so that range is the only one left to abort.
  it("aborts no range from byte 0", async () => {
    const server = new FakeServer(pattern(SIZE));
    const silent = new Set([0, 1, 3, 5].map((mib) => mib * MIB));
    server.fault = (request) =>
      silent.delete(request.start) ? { kind: "holdBodyUntilAbort" } : undefined;
    const { reader } = await opened(server, {}, HEAD_URL);
    void readBytes(reader, 0, KIB).catch(() => undefined);
    await vi.waitFor(() => expect(server.inFlight).toBe(4));
    const old = media(server).map((r) => r.start);
    await reader.seek();
    for (const start of [...old.slice(1), 30 * MIB]) {
      void readBytes(reader, start, start + KIB).catch(() => undefined);
    }
    for (let i = 0; i < 10; i++) await tick();
    void readBytes(reader, 0, KIB).catch(() => undefined);
    for (let i = 0; i < 10; i++) await tick();
    expect(media(server).filter((r) => r.start === 0).length, "requests from byte 0").toBe(1);
  });

  // The ranges that land past the silent ones count against the stretch's limit and never move
  // on, so without the waiting read lifting it the stretch stops 2 ranges short of the read.
  it("serves a read several ranges past the stretch's silent ranges", async () => {
    const server = new FakeServer(pattern(SIZE));
    const silent = new Set([1, 5, 7, 60].map((mib) => mib * MIB));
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
});
