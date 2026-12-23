/**
 * `RangeReader` failures and the open's probe, driven directly over the fake server. Request
 * counts and indices refer to media requests (`media(server)`, every request but the open's
 * probe) unless a case says otherwise.
 */
import { ReadableStream } from "node:stream/web";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  collect,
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

const FIRST_STRIPE = 16 * MIB;

describe("RangeReader failures", () => {
  // A server can reset the connection after the last byte of the file. The range already holds
  // every byte it will get, so the error is the end of the response, not a transport failure.
  it("completes a read past the end of the file whose body errors after its last byte", async () => {
    const size = 5 * MIB + 100;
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

  // A lossy link drops a body again and again; each drop that delivered bytes is progress.
  it("finishes a range whose every answer fails after delivering bytes", async () => {
    const server = new FakeServer(pattern(SIZE));
    let seen = 0;
    server.fault = (request): Fault | undefined => {
      if (request.url !== HEAD_URL || request.start >= FIRST_STRIPE || seen >= 8) return undefined;
      return seen++ % 2 === 0
        ? { kind: "bodyError", afterBytes: MIB }
        : { kind: "short", bytes: MIB };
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
      await readBytes(reader, 40 * MIB, 40 * MIB + KIB);
      await vi.waitFor(() => expect(server.inFlight).toBe(0));
      expect(media(server).some((r) => r.url === STRIPE_URL)).toBe(true);
    } finally {
      server.releaseHeld();
    }
  });

  it.each([
    ["refuses the probe", { kind: "status", status: 403 }],
    ["answers the probe with more than 1 byte", { kind: "long", extra: 1 }],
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

  // With two URLs the head rides the plan URL's one connection. Read-ahead planned while the
  // probe and the head are both in flight shares that connection with the head and fills its
  // stretch's slots before the stripe connections open. The probe settling, or the head ending,
  // whichever is first, lifts the hold.
  describe("read-ahead hold", () => {
    const HELD = "ranges started while the probe and the head are in flight";
    const startsOn = (server: FakeServer, url: string) =>
      media(server)
        .filter((r) => r.url === url)
        .map((r) => r.start);
    const releaseAll = (server: FakeServer) => {
      server.releaseHeld("head");
      server.releaseHeld("probe");
    };

    // Opens with the probe's answer and the head's body on gates, then reads the head's first
    // 2 MiB: a read the head covers, which lifts the stretch's target and so would start
    // read-ahead without the hold. The stream stays unread until the test needs its bytes. The fake
    // server logs a request as `fetch` is called: the log is complete once `read()` returns.
    async function openHeld(server: FakeServer, probe?: Fault) {
      server.fault = (request) => {
        if (isProbe(request)) {
          return probe
            ? { kind: "gated", gate: "probe", then: probe }
            : { kind: "gated", gate: "probe" };
        }
        return request.start === 0 ? { kind: "holdBody", gate: "head" } : undefined;
      };
      const { reader } = makeReader(server);
      expect(await reader.open()).toEqual({ mode: "ranged", size: SIZE });
      const covered = reader.read(0, 2 * MIB);
      expect(server.requests.filter(isProbe).length, "probe requests").toBe(1);
      return { reader, covered };
    }

    // The probe stays silent: only the head ending can wake the reader, and a probe that never
    // answers must not keep read-ahead from the plan URL until its own 8 s deadline.
    it("starts the read-ahead on the plan URL when the head ends first and the probe is silent", async () => {
      const server = new FakeServer(pattern(SIZE));
      try {
        const { covered } = await openHeld(server);
        expect(
          media(server).map((r) => r.start),
          HELD,
        ).toEqual([0]);
        server.releaseHeld("head");
        expect(same(await collect(covered), server.bytes.subarray(0, 2 * MIB))).toBe(true);
        await vi.waitFor(
          () =>
            expect(
              startsOn(server, HEAD_URL)[1],
              "read-ahead on the plan URL after the head ended first",
            ).toBe(16 * MIB),
          { interval: 1 },
        );
        expect(startsOn(server, STRIPE_URL)).toEqual([]);
        expect(server.requests.find(isProbe)?.signal.aborted).toBe(false);
      } finally {
        releaseAll(server);
      }
    });
  });
});
