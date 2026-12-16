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
  it.each([
    ["a 200", { kind: "status", status: 200 }],
    [
      "a Content-Range that starts elsewhere",
      {
        kind: "contentRange",
        value: `bytes ${FIRST_STRIPE + 1}-${FIRST_STRIPE + 2 * MIB}/${SIZE}`,
      },
    ],
    ["a changed total", { kind: "total", total: SIZE + 1 }],
    ["a changed Last-Modified", { kind: "lastModified", value: "Tue, 10 Nov 2026 10:00:00 GMT" }],
    ["a body longer than its range", { kind: "long", extra: 1 }],
  ] satisfies Array<[string, Fault]>)("fails the read on %s", async (_name, fault) => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) => (request.start === FIRST_STRIPE ? fault : undefined);
    const getRetryDelay = vi.fn(() => 0);
    const { reader } = await opened(server, { getRetryDelay });
    await expect(readBytes(reader, 0, 20 * MIB)).rejects.toThrow();
    // A mismatch is not a transport failure: it is never retried.
    expect(getRetryDelay).not.toHaveBeenCalled();
  });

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

  it("starts the retry count again after a short body that delivered bytes", async () => {
    const server = new FakeServer(pattern(SIZE));
    const faults: Fault[] = [
      { kind: "fetchError" },
      { kind: "fetchError" },
      { kind: "short", bytes: 512 * KIB },
      { kind: "fetchError" },
      { kind: "fetchError" },
    ];
    let seen = 0;
    server.fault = (request) =>
      request.url === HEAD_URL && request.start < FIRST_STRIPE ? faults[seen++] : undefined;
    const getRetryDelay = vi.fn((attempts: number) => (attempts < 4 ? 0 : null));
    const { reader } = await opened(server, { getRetryDelay });
    expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
      true,
    );
    expect(getRetryDelay.mock.calls.map(([attempts]) => attempts)).toEqual([1, 2, 1, 2]);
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

  // A proxy node and the page's own origin have one URL: the server names the plan's own URL as
  // the stripe URL. There is then no second origin to give up on, so a transport failure is
  // retried on that URL like any read's, and the ranges stay parallel.
  it("reads every range from the one URL and retries a transport failure there", async () => {
    const server = new FakeServer(pattern(SIZE));
    server.fault = (request) =>
      !isProbe(request) && mediaIndex(server, request) === 3 && request.start >= FIRST_STRIPE
        ? { kind: "fetchError" }
        : undefined;
    const getRetryDelay = vi.fn(() => 0);
    const { reader } = await opened(server, { getRetryDelay }, HEAD_URL);
    expect(same(await readBytes(reader, 0, 30 * MIB), server.bytes.subarray(0, 30 * MIB))).toBe(
      true,
    );
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    expect(server.requests.every((r) => r.url === HEAD_URL)).toBe(true);
    expect(getRetryDelay).toHaveBeenCalledTimes(1);
    expect(server.maxInFlight).toBe(4);
    // Still 2 MiB ranges after the failure: the failed one is asked again, and later ones follow.
    const failed = media(server)[3]!;
    expect(media(server).filter((r) => r.start === failed.start).length).toBe(2);
    expect(media(server).some((r) => r.start > failed.start && r.last - r.start < 2 * MIB)).toBe(
      true,
    );
  });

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

  // The deadline is for silence, not for the whole answer: a stripe that keeps sending chunks
  // finishes on the stripe URL, however long that takes in total.
  it("keeps a stripe body that sends a chunk before each deadline on the stripe URL", async () => {
    vi.useFakeTimers();
    try {
      const server = new FakeServer(pattern(SIZE));
      // 4 chunks of 512 KiB, 5 s apart: 20 s in total, past the 8 s deadline, never silent for it.
      server.fault = (request) =>
        request.url === STRIPE_URL && !isProbe(request)
          ? { kind: "slowBody", intervalMs: 5_000 }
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
      await vi.advanceTimersByTimeAsync(30_000);
      expect(bytes, "the read finished within 30 s").toBeDefined();
      await reading;
      expect(same(bytes as Uint8Array, server.bytes.subarray(0, 20 * MIB))).toBe(true);
      expect(getRetryDelay).not.toHaveBeenCalled();
      // The read's two stripe ranges, 16-20 MiB, stayed on the stripe URL: none went to the plan's.
      const inRead = media(server).filter((r) => r.start >= FIRST_STRIPE && r.start < 20 * MIB);
      expect(inRead.map((r) => r.url)).toEqual([STRIPE_URL, STRIPE_URL]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("retries the rest of a range after a body failure", async () => {
    const server = new FakeServer(pattern(SIZE));
    let failed = false;
    server.fault = (request) => {
      if (failed || request.start !== FIRST_STRIPE) return undefined;
      failed = true;
      return { kind: "bodyError", afterBytes: 512 * KIB };
    };
    const { reader } = await opened(server);
    expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
      true,
    );
    expect(media(server).some((r) => r.start === FIRST_STRIPE + 512 * KIB)).toBe(true);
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

  // With one URL a probe asks nothing: there is no stripe to turn on, so it would be one wasted
  // request per play.
  it("opens ranged with one URL, sends no probe, and keeps its ranges parallel", async () => {
    const server = new FakeServer(pattern(SIZE));
    const { reader } = await opened(server, {}, HEAD_URL);
    expect(same(await readBytes(reader, 0, 20 * MIB), server.bytes.subarray(0, 20 * MIB))).toBe(
      true,
    );
    await vi.waitFor(() => expect(server.inFlight).toBe(0));
    expect(server.requests.filter(isProbe).length, "probe requests with one URL").toBe(0);
    expect(server.requests.every((r) => r.url === HEAD_URL)).toBe(true);
    expect(server.maxInFlight).toBeGreaterThanOrEqual(3);
  });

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

    it("starts no read-ahead while the probe and the head are in flight", async () => {
      const server = new FakeServer(pattern(SIZE));
      try {
        const { covered } = await openHeld(server);
        expect(
          media(server).map((r) => r.start),
          HELD,
        ).toEqual([0]);
        server.releaseHeld("head");
        expect(same(await collect(covered), server.bytes.subarray(0, 2 * MIB))).toBe(true);
      } finally {
        releaseAll(server);
      }
    });

    // A read the head does not cover waits for its bytes: the hold lets that range through, and
    // only that one, on the plan URL.
    it("fetches the range a waiting read needs outside the head during the hold", async () => {
      const server = new FakeServer(pattern(SIZE));
      try {
        const { reader } = await openHeld(server);
        const end = 40 * MIB + 64 * KIB;
        const outside = await collect(reader.read(40 * MIB, end));
        expect(same(outside, server.bytes.subarray(40 * MIB, end))).toBe(true);
        // Only the probe and the first head stay in flight once that stretch's own head is done.
        await vi.waitFor(() => expect(server.inFlight).toBe(2), { interval: 1, timeout: 5_000 });
        expect(
          startsOn(server, HEAD_URL),
          "ranges started past the read a waiting read needs",
        ).toEqual([0, 40 * MIB]);
        expect(startsOn(server, STRIPE_URL)).toEqual([]);
      } finally {
        releaseAll(server);
      }
    });

    // A waiting read whose bytes are already in flight needs no range. The read at 40 MiB has its
    // own head and the read at 12 MiB lies inside the first head, yet each raises its stretch's
    // target over the gaps between the heads; neither may release them.
    it("plans no read-ahead for waiting reads whose bytes are already in flight", async () => {
      const server = new FakeServer(pattern(SIZE));
      try {
        const { reader } = await openHeld(server);
        const headed = server.fault;
        server.fault = (request, attempt) =>
          request.start === 40 * MIB
            ? { kind: "holdBody", gate: "head" }
            : headed?.(request, attempt);
        const end = 40 * MIB + 64 * KIB;
        const far = reader.read(40 * MIB, end);
        const inside = reader.read(12 * MIB, 13 * MIB);
        expect(
          startsOn(server, HEAD_URL),
          "ranges started for reads whose bytes are already in flight",
        ).toEqual([0, 40 * MIB]);
        expect(startsOn(server, STRIPE_URL)).toEqual([]);
        server.releaseHeld("head");
        expect(same(await collect(far), server.bytes.subarray(40 * MIB, end))).toBe(true);
        expect(same(await collect(inside), server.bytes.subarray(12 * MIB, 13 * MIB))).toBe(true);
      } finally {
        releaseAll(server);
      }
    });

    it("starts the read-ahead on the stripe URL when a usable probe settles first", async () => {
      const server = new FakeServer(pattern(SIZE));
      try {
        await openHeld(server);
        server.releaseHeld("probe");
        // The head's body is still held: no read, no landed byte and no range end wakes the
        // reader, so the probe's own settlement must.
        await vi.waitFor(
          () =>
            expect(
              startsOn(server, STRIPE_URL)[0],
              "read-ahead on the stripe URL after the probe settled first",
            ).toBe(16 * MIB),
          { interval: 1 },
        );
        expect(startsOn(server, HEAD_URL), HELD).toEqual([0]);
      } finally {
        releaseAll(server);
      }
    });

    it.each([
      ["refuses the probe", { kind: "status", status: 403 }, undefined],
      ["answers the probe over HTTP/2", undefined, "h2"],
    ] satisfies Array<[string, Fault | undefined, string | undefined]>)(
      "starts the read-ahead on the plan URL when an unusable probe settles first (it %s)",
      async (_name, probe, protocol) => {
        const server = new FakeServer(pattern(SIZE));
        if (protocol) timing.getEntriesByName = () => [{ nextHopProtocol: protocol }];
        try {
          await openHeld(server, probe);
          expect(
            media(server).map((r) => r.start),
            HELD,
          ).toEqual([0]);
          server.releaseHeld("probe");
          await vi.waitFor(
            () =>
              expect(
                startsOn(server, HEAD_URL)[1],
                "read-ahead on the plan URL after the probe settled first",
              ).toBe(16 * MIB),
            { interval: 1 },
          );
          expect(startsOn(server, STRIPE_URL)).toEqual([]);
        } finally {
          releaseAll(server);
        }
      },
    );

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
