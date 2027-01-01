/**
 * `RangeReader` failures and the open's probe, driven directly over the fake server. Request
 * counts and indices refer to media requests (`media(server)`, every request but the open's
 * probe) unless a case says otherwise.
 */
import { ReadableStream } from "node:stream/web";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  disposeReaders,
  FakeServer,
  HEAD_URL,
  isProbe,
  KIB,
  makeReader,
  media,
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
import type { RangeReader } from "./rangeReader";
import { openReaderSource } from "./readerSource";

beforeEach(() => {
  // The VM test context has no web streams; the reader builds its streams with the global one.
  vi.stubGlobal("ReadableStream", ReadableStream);
});

afterEach(() => {
  disposeReaders();
  // A test that times out never reaches its `finally`; fake timers would hang every later test.
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const FIRST_STRIPE = 5 * MIB;

describe("RangeReader failures", () => {
  // A server can reset the connection after the last byte of the file. The range already holds
  // every byte it will get, so the error is the end of the response, not a transport failure.
  it("completes a read past the end of the file whose body errors after its last byte", async () => {
    // Shorter than the open's range, which then reaches past the end.
    const size = 512 * KIB + 100;
    const server = new FakeServer(pattern(size));
    server.fault = (request): Fault | undefined => {
      if (request.start >= size) return { kind: "status", status: 416 };
      return request.start === 0 && request.url === HEAD_URL
        ? { kind: "bodyError", afterBytes: size }
        : undefined;
    };
    const getRetryDelay = vi.fn(() => 0);
    const { reader } = await opened(server, { getRetryDelay });
    expect(same(await readBytes(reader, 0, size), server.bytes)).toBe(true);
    // The read resolves with its bytes, before the server's terminal error: wait for every
    // request to end, which is when a wrong retry would have shown.
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    for (let i = 0; i < 5; i++) await tick();
    expect(server.requests.some((request) => request.start >= size)).toBe(false);
    expect(getRetryDelay).not.toHaveBeenCalled();
  });

  it("fails a range at its fourth failure in a row that delivered nothing", async () => {
    const server = new FakeServer(pattern(SIZE));
    const failures: Fault[] = [
      // The stripe URL's fetch error moves the range to the plan URL and counts no failure.
      { kind: "fetchError" },
      { kind: "fetchError" },
      { kind: "bodyError", afterBytes: 0 },
      { kind: "short", bytes: 0 },
      { kind: "fetchError" },
    ];
    let seen = 0;
    server.fault = (request) =>
      request.start >= FIRST_STRIPE && request.start < FIRST_STRIPE + 2 * MIB
        ? failures[seen++]
        : undefined;
    const getRetryDelay = vi.fn((attempts: number) => (attempts < 4 ? 0 : null));
    const { reader } = await opened(server, { getRetryDelay });
    await expect(readBytes(reader, 0, 20 * MIB)).rejects.toThrow();
    expect(getRetryDelay.mock.calls.map(([attempts]) => attempts)).toEqual([1, 2, 3, 4]);
  });

  // A proxy with a request limit refuses a range now and then, and the server answers 503 while it
  // cannot check access. Both pass, so neither may end playback.
  it.each([
    ["a 429", { kind: "status", status: 429 }, 1_000],
    ["a 503 with Retry-After", { kind: "status", status: 503, retryAfter: "3" }, 3_000],
    // The page gives up after 20 s, so a longer wait than 10 s would end playback.
    ["a long Retry-After", { kind: "status", status: 429, retryAfter: "60" }, 10_000],
  ] satisfies Array<[string, Fault, number]>)(
    "asks again for a range the plan URL refused with %s, after a wait",
    async (_name, refusal, waits) => {
      vi.useFakeTimers();
      const server = new FakeServer(pattern(SIZE));
      let refused = 0;
      server.fault = (request) =>
        request.start === 30 * MIB && refused++ < 1 ? refusal : undefined;
      const getRetryDelay = vi.fn((..._args: unknown[]) => 1);
      const { reader } = makeReader(server, { getRetryDelay }, HEAD_URL);
      const opening = reader.open();
      await vi.advanceTimersByTimeAsync(50);
      await opening;
      let bytes: Uint8Array | undefined;
      const reading = readBytes(reader, 30 * MIB, 31 * MIB).then((read) => (bytes = read));
      await vi.advanceTimersByTimeAsync(waits - 50);
      expect(refused).toBe(1);
      await vi.advanceTimersByTimeAsync(100);
      await reading;
      expect(same(bytes!, server.bytes.subarray(30 * MIB, 31 * MIB))).toBe(true);
      // A read waits on it, so the page hears of an outage and keeps the quality.
      expect(getRetryDelay.mock.calls.map((args) => args[3])).toEqual([false]);
    },
  );

  // The page takes a reported failure for an outage, and a watch party for buffering.
  it("keeps a refused range that no read waits on to itself", async () => {
    const server = new FakeServer(pattern(SIZE));
    let refused = 0;
    server.fault = (request) =>
      request.start > 8 * MIB && refused++ < 1 ? { kind: "status", status: 429 } : undefined;
    const getRetryDelay = vi.fn((..._args: unknown[]) => 0);
    const { reader } = await opened(server, { getRetryDelay }, HEAD_URL);
    await readBytes(reader, 0, 4 * MIB);
    await vi.waitFor(() => expect(getRetryDelay).toHaveBeenCalled(), { interval: 1 });
    expect(getRetryDelay.mock.calls.map((args) => args[3])).toEqual([true]);
  });

  // A lossy link drops a body again and again; each drop that delivered bytes is progress.
  it("finishes a range whose every answer fails after delivering bytes", async () => {
    const server = new FakeServer(pattern(SIZE));
    let seen = 0;
    server.fault = (request): Fault | undefined => {
      if (request.url !== HEAD_URL || request.start >= FIRST_STRIPE || seen >= 8) return undefined;
      return seen++ % 2 === 0
        ? { kind: "bodyError", afterBytes: 512 * KIB }
        : { kind: "short", bytes: 512 * KIB };
    };
    const getRetryDelay = vi.fn((attempts: number) => (attempts < 4 ? 0 : null));
    const { reader } = await opened(server, { getRetryDelay });
    expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
      true,
    );
    // A body error restarts the count; a short body is asked for again with no retry.
    expect(getRetryDelay.mock.calls.map(([attempts]) => attempts)).toEqual([1, 1, 1, 1]);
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
    "sends the rest of a range to the plan URL after the stripe URL fails with %s",
    async (_name, fault) => {
      const server = new FakeServer(pattern(SIZE));
      server.fault = (request) =>
        request.url === STRIPE_URL && !isProbe(request) ? fault : undefined;
      const getRetryDelay = vi.fn(() => 0);
      const { reader } = await opened(server, { getRetryDelay });
      expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
        true,
      );
      // The rest of the failed range is asked again from the plan URL, with no retry spent on the
      // stripe URL.
      expect(getRetryDelay).not.toHaveBeenCalled();
      expect(
        media(server).some(
          (r) => r.url === HEAD_URL && r.start >= FIRST_STRIPE && r.start < FIRST_STRIPE + 2 * MIB,
        ),
      ).toBe(true);
    },
  );

  // A stripe whose body stops without closing would hold the read until the page's 20 s stall
  // timeout. Fake timers stand in for the wait.
  it("sends the range to the plan URL when a stripe body goes silent", async () => {
    vi.useFakeTimers();
    try {
      const server = new FakeServer(pattern(SIZE));
      // The probe is answered, so the open does not wait out its own deadline first.
      server.fault = (request) =>
        request.url === STRIPE_URL && !isProbe(request)
          ? { kind: "holdBodyUntilAbort" }
          : undefined;
      const getRetryDelay = vi.fn(() => 0);
      const { reader } = makeReader(server, { getRetryDelay });
      // The fake server answers on timers: advance them for the open and for the probe, whose
      // answer starts the stripes.
      const opening = reader.open();
      await vi.advanceTimersByTimeAsync(50);
      await opening;
      let bytes: Uint8Array | undefined;
      const reading = readBytes(reader, 0, 20 * MIB).then((read) => (bytes = read));
      await vi.advanceTimersByTimeAsync(10_000);
      expect(bytes, "the read finished within 10 s of stripe silence").toBeDefined();
      await reading;
      expect(same(bytes as Uint8Array, server.bytes.subarray(0, 20 * MIB))).toBe(true);
      expect(getRetryDelay).not.toHaveBeenCalled();
      // Only the silent stripe requests are aborted; the plan URL's requests are not.
      const stripes = media(server).filter((r) => r.url === STRIPE_URL);
      expect(stripes.length).toBeGreaterThan(0);
      expect(stripes.every((r) => r.signal.aborted)).toBe(true);
      expect(
        media(server)
          .filter((r) => r.url === HEAD_URL)
          .some((r) => r.signal.aborted),
      ).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });
});

// HTTP/2 and HTTP/3 put every request to an origin on one connection, so parallel ranges there
// add requests and no connections. The browser says which protocol the probe's response used.
describe("RangeReader open", () => {
  const timing = performance as { getEntriesByName?: unknown };
  afterEach(() => {
    delete timing.getEntriesByName;
  });

  const wait = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));
  const probeEnded = (server: FakeServer) =>
    vi.waitFor(() => expect(server.requests.find(isProbe)?.signal.aborted).toBe(true), {
      interval: 1,
    });

  // The activity log starts a play for each range from byte 0. The reader's head is that one
  // request, so a media origin on HTTP/2 or HTTP/3 must not hand the file to the stock source,
  // which asks for byte 0 again: the reader reads on from the plan URL.
  it.each(["h2", "h3"])(
    "serves the file from the plan URL with one byte-0 request when the probe reports %s",
    async (protocol) => {
      // The VM test context's `performance` has no resource timing.
      timing.getEntriesByName = () => [{ nextHopProtocol: protocol }];
      const server = new FakeServer(pattern(SIZE));
      const { reader } = makeReader(server);
      const source = await openReaderSource(reader);
      expect(source, "the reader serves a multiplexed media origin").not.toBeNull();
      await probeEnded(server);
      expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
        true,
      );
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      // The probe asks the stripe URL for byte 1; the head is the only request from byte 0.
      expect(server.requests.filter((r) => r.start === 0).map((r) => r.url)).toEqual([HEAD_URL]);
      expect(server.requests.filter(isProbe).map((r) => [r.url, r.start, r.last])).toEqual([
        [STRIPE_URL, 1, 1],
      ]);
      expect(media(server).every((r) => r.url === HEAD_URL)).toBe(true);
    },
  );

  // Where one connection carries every range, more of them at once gain nothing and slow a seek.
  it.each([
    ["2 ranges in flight on one HTTP/2 URL", HEAD_URL, 2],
    ["4 ranges in flight when an HTTP/2 page stripes over HTTP/1.1", STRIPE_URL, 4],
  ])("keeps %s", async (_name, stripeUrl, most) => {
    timing.getEntriesByName = (name: string) => [
      { nextHopProtocol: name === STRIPE_URL ? "http/1.1" : "h2" },
    ];
    const server = new FakeServer(pattern(SIZE));
    const { reader } = await opened(server, {}, stripeUrl);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    server.maxInFlight = 0;
    await readBytes(reader, 0, 40 * MIB);
    expect(server.maxInFlight).toBe(most);
  });

  // Small ranges keep a start and a seek quick. Far ahead of playback they only cost the server
  // requests, so steady playback over one connection asks for 8 MiB, one at a time.
  it("reads on in single large ranges once one HTTP/2 connection is far ahead", async () => {
    timing.getEntriesByName = () => [{ nextHopProtocol: "h2" }];
    const server = new FakeServer(pattern(SIZE));
    const steady: { start: number; bytes: number; inFlight: number }[] = [];
    server.fault = ({ start, last }) => {
      const bytes = last + 1 - start;
      // From the first large range to the end of the file.
      if (bytes === 8 * MIB || steady.length > 0) {
        steady.push({ start, bytes, inFlight: server.inFlight });
      }
      return undefined;
    };
    const { reader } = await opened(server, {}, HEAD_URL);
    for (let at = 0; at < 48 * MIB; at += 4 * MIB) {
      await readBytes(reader, at, at + 4 * MIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(0), { interval: 1 });
    }
    expect(steady[0]!.start).toBeGreaterThanOrEqual(16 * MIB);
    expect(steady.slice(0, -1).every(({ bytes }) => bytes === 8 * MIB)).toBe(true);
    expect(steady.every(({ inFlight }) => inFlight === 1)).toBe(true);
    // 2 MiB ranges throughout would be more than 32 requests.
    expect(media(server).length).toBeLessThan(18);
  });

  // A short skip forward can land late in the large range on its way.
  it.each([
    ["a seek", (reader: RangeReader) => reader.seek()],
    ["the first start", (reader: RangeReader) => reader.start()],
  ])("does not wait for a large range from before %s", async (_name, move) => {
    timing.getEntriesByName = () => [{ nextHopProtocol: "h2" }];
    const server = new FakeServer(pattern(SIZE));
    let large: number | undefined;
    server.fault = ({ start, last }) => {
      if (large !== undefined || last + 1 - start !== 8 * MIB) return undefined;
      large = start;
      return { kind: "holdBodyUntilAbort" };
    };
    const { reader } = await opened(server, {}, HEAD_URL);
    await readBytes(reader, 0, 4 * MIB);
    await vi.waitFor(() => expect(large).toBeDefined(), { interval: 1 });
    await move(reader);
    const at = large! + 6 * MIB;
    expect(same(await readBytes(reader, at, at + MIB), server.bytes.subarray(at, at + MIB))).toBe(
      true,
    );
  });

  // A media origin that drops the probe holds nothing up: the open settles on the head, every
  // range goes to the plan URL, and the stripes start when the probe answers.
  it("opens on the head while the probe is silent and starts the stripes when it answers", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) => (isProbe(request) ? { kind: "holdHeaders" } : undefined);
    const { reader } = makeReader(server);
    try {
      const open = await Promise.race([reader.open(), wait(1_000).then(() => "still waiting")]);
      expect(open, "open settled while the probe is held").toEqual({ mode: "ranged", size: SIZE });
      expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
        true,
      );
      await vi.waitFor(() => expect(server.inFlight).toBe(1));
      expect(media(server).every((r) => r.url === HEAD_URL)).toBe(true);

      server.releaseHeld();
      await probeEnded(server);
      reader.readAhead();
      await readBytes(reader, 40 * MIB, 40 * MIB + KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      expect(media(server).some((r) => r.url === STRIPE_URL)).toBe(true);
    } finally {
      server.releaseHeld();
    }
  });

  it.each([
    ["refuses the probe", { kind: "status", status: 403 }],
    ["answers the probe with no byte", { kind: "short", bytes: 0 }],
  ] satisfies Array<[string, Fault]>)(
    "opens ranged on the plan URL alone when the stripe URL %s",
    async (_name, fault) => {
      const server = new FakeServer(pattern(SIZE));
      server.fault = (request) => (isProbe(request) ? fault : undefined);
      const { reader } = await opened(server);
      const probe = server.requests.find(isProbe);
      expect(probe?.url).toBe(STRIPE_URL);
      expect(probe?.signal.aborted).toBe(true);
      expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
        true,
      );
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      expect(media(server).length).toBeGreaterThan(1);
      expect(media(server).some((r) => r.url === STRIPE_URL)).toBe(false);
    },
  );

  it("opens ignores-range on a whole-file head answer without waiting for the probe", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) =>
      isProbe(request) ? { kind: "holdHeaders" } : { kind: "ignoreRange" };
    const { reader } = makeReader(server);
    try {
      expect(await reader.open()).toEqual({ mode: "ignores-range" });
      const probe = server.requests.find(isProbe);
      expect(probe?.signal.aborted).toBe(true);
    } finally {
      server.releaseHeld();
    }
  });

  // Another stretch covers the byte the failed range stopped at, but not the end of the read.
  it("hands the whole of a read past a failed range to another stretch", async () => {
    const server = new FakeServer(pattern(SIZE));
    let failing = true;
    server.fault = (request) => {
      if (request.start !== 30 * MIB || !failing) return undefined;
      failing = false;
      return { kind: "bodyError", afterBytes: MIB };
    };
    const { reader } = makeReader(server, { getRetryDelay: () => null }, HEAD_URL);
    await reader.open();
    reader.start();
    // Longer than the 4 ranges in flight when its first one fails.
    const [at, end] = [30 * MIB, 42 * MIB];
    const reading = readBytes(reader, at, end);
    await readBytes(reader, 27 * MIB, at);
    expect(same(await reading, server.bytes.subarray(at, end))).toBe(true);
  });

  // Without an index or cluster sizes, Mediabunny steps through the file to find the position. The
  // page reports nothing until it has, so the reader has to notice.
  it("reads ahead before it is playable once a start steps through the file", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader } = makeReader(server, {}, HEAD_URL);
    await reader.open();
    for (let at = MIB; at < 9 * MIB; at += 256 * KIB) await readBytes(reader, at, at + 64 * KIB);
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    expect(Math.max(...media(server).map((r) => r.last))).toBeGreaterThan(30 * MIB);
    expect(media(server).length).toBeLessThan(32);
  });

  // Read-ahead before playback can start takes the link from what the start needs: the file's
  // index and, on a resume, the clusters at the position. After it, what the open read at the
  // file's start is behind the playback.
  it("reads only what reads ask for until it is playable, then ahead of the start position", async () => {
    const server = new FakeServer(pattern(SIZE));
    // The probe stays silent: it neither starts read-ahead nor keeps it from starting.
    server.fault = (request) => (isProbe(request) ? { kind: "holdHeaders" } : undefined);
    const { reader } = makeReader(server);
    try {
      await reader.open();
      await readBytes(reader, 0, 2 * MIB);
      // A read further on starts its own range, with nothing fetched in between.
      await readBytes(reader, 30 * MIB, 30 * MIB + KIB);
      await readBytes(reader, SIZE - KIB, SIZE);
      reader.start();
      const [at, end] = [40 * MIB, 45 * MIB];
      expect(same(await readBytes(reader, at, end), server.bytes.subarray(at, end))).toBe(true);
      // Only the probe is left in flight.
      await vi.waitFor(() => expect(server.inFlight).toBe(1));
      expect(media(server).map((r) => [r.start, r.last + 1])).toEqual([
        [0, MIB],
        [MIB, 2 * MIB + 128 * KIB],
        [30 * MIB, 34 * MIB],
        [SIZE - KIB, SIZE],
        [at, 44 * MIB],
        [44 * MIB, 46 * MIB],
      ]);
      const before = media(server).length;
      reader.readAhead();
      await vi.waitFor(() => expect(server.inFlight).toBe(1));
      const ahead = media(server).slice(before);
      expect(ahead.length).toBeGreaterThan(4);
      expect(ahead.every((r) => r.start >= 46 * MIB)).toBe(true);
    } finally {
      server.releaseHeld();
    }
  });
});
