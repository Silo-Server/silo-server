/**
 * Shared fakes for the `RangeReader` tests: a ranged in-memory server, a reader wired to it, and
 * the helpers that read and compare bytes. Not a test file itself; imported by
 * `rangeReader.test.ts`, `rangeReader.failures.test.ts`, `rangeReader.seek.test.ts`,
 * `rangeReader.reclaim.test.ts` and
 * `rangeReader.input.test.ts`.
 */
import { Buffer } from "node:buffer";
import { ReadableStream } from "node:stream/web";
import { expect, vi } from "vitest";
import type { MediaRun } from "./mediaFetch";
import { RangeReader, type RangeReaderOptions } from "./rangeReader";

export const MIB = 2 ** 20;
export const KIB = 2 ** 10;
export const HEAD_URL = "https://app.example.test/api/v2/stream/s?st=x";
export const STRIPE_URL = "https://media.example.test/api/v2/stream/s?st=x&token=t";
const MODIFIED = "Mon, 09 Nov 2026 10:00:00 GMT";
export const SIZE = 70 * MIB + 12345;

export const tick = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

// Filling 70 MiB a byte at a time is a third of a second, and nearly every
// test asks for the same file. The bytes of a size are made once a test file
// and shared: the fake server only reads them, and hands out copies.
const patterns = new Map<number, Uint8Array>();

export function pattern(size: number): Uint8Array {
  const made = patterns.get(size);
  if (made) return made;
  const bytes = new Uint8Array(size);
  // The higher terms keep 512 KiB chunks and 2 MiB ranges from repeating one another.
  for (let i = 0; i < size; i++) {
    bytes[i] = (i * 31 + (i >>> 8) + (i >>> 16) * 7 + (i >>> 24) * 13) & 0xff;
  }
  patterns.set(size, bytes);
  return bytes;
}

export function same(a: Uint8Array, b: Uint8Array): boolean {
  return Buffer.from(a.buffer, a.byteOffset, a.length).equals(
    Buffer.from(b.buffer, b.byteOffset, b.length),
  );
}

export interface Served {
  url: string;
  start: number;
  /** Last byte asked for, inclusive. */
  last: number;
  run: MediaRun | undefined;
  signal: AbortSignal;
  index: number;
}

export type Fault =
  | { kind: "status"; status: number; retryAfter?: string }
  | { kind: "contentRange"; value: string }
  /** The request's own first and last byte, with `*` where the file's size goes. */
  | { kind: "unknownSize" }
  | { kind: "total"; total: number }
  | { kind: "lastModified"; value: string }
  | { kind: "fetchError" }
  | { kind: "bodyError"; afterBytes: number }
  | { kind: "short"; bytes: number }
  /** One chunk with the range's bytes and the `extra` bytes of the file that follow them. */
  | { kind: "long"; extra: number }
  | { kind: "ignoreRange" }
  /** The body waits for `releaseHeld(gate)`, the default gate when none is named. */
  | { kind: "holdBody"; gate?: string }
  /** The reply waits for `releaseHeld(gate)`, then follows `then`, or the plain answer. */
  | { kind: "gated"; gate: string; then?: Fault }
  | { kind: "holdBodyUntilAbort" }
  /** The body waits for `releaseHeld()`, then fails like a reset connection, with no byte sent. */
  | { kind: "holdBodyThenError" }
  | { kind: "slowBody"; intervalMs: number }
  | { kind: "holdHeaders" };

/** The parts of a `Response` the reader reads. */
interface FakeReply {
  ok: boolean;
  status: number;
  statusText: string;
  type: "basic";
  redirected: false;
  headers: { get(name: string): string | null; has(name: string): boolean };
  body: ReadableStream<Uint8Array>;
}

type MeteredFetch = RangeReaderOptions["metered"];

/** A ranged server over an in-memory file, standing in for the metered fetch. */
export class FakeServer {
  readonly requests: Served[] = [];
  inFlight = 0;
  maxInFlight = 0;
  private stripeInFlight = 0;
  maxStripeInFlight = 0;
  completed = 0;
  fault: ((request: Served, attempt: number) => Fault | undefined) | undefined;
  private perRun = new Map<MediaRun, number>();
  maxPerRun = 0;
  private readonly gates = new Map<string, { held: Promise<void>; release: () => void }>();

  constructor(readonly bytes: Uint8Array) {}

  /** The named gate; the unnamed one is the default that `holdHeaders` and `holdBody` wait on. */
  private gate(name = "") {
    let gate = this.gates.get(name);
    if (!gate) {
      let release = () => {};
      const held = new Promise<void>((resolve) => (release = resolve));
      gate = { held, release };
      this.gates.set(name, gate);
    }
    return gate;
  }

  releaseHeld(name?: string) {
    this.gate(name).release();
  }

  fetch = async (
    input: RequestInfo | URL,
    init?: RequestInit,
    run?: MediaRun,
  ): Promise<FakeReply> => {
    const headers = init?.headers as Record<string, string>;
    const asked = /^bytes=(\d+)-(\d*)$/.exec(headers.Range ?? "");
    if (!asked) throw new Error(`unexpected Range ${headers.Range}`);
    const request: Served = {
      url: String(input),
      start: Number(asked[1]),
      // An open-ended range, which only the stock source sends, asks for the rest of the file.
      last: asked[2] === "" ? Number.POSITIVE_INFINITY : Number(asked[2]),
      run,
      signal: init?.signal as AbortSignal,
      index: this.requests.length,
    };
    this.requests.push(request);
    this.inFlight++;
    this.maxInFlight = Math.max(this.maxInFlight, this.inFlight);
    const onStripeUrl = request.url === STRIPE_URL;
    if (onStripeUrl) {
      this.stripeInFlight++;
      this.maxStripeInFlight = Math.max(this.maxStripeInFlight, this.stripeInFlight);
    }
    if (run) {
      this.perRun.set(run, (this.perRun.get(run) ?? 0) + 1);
      this.maxPerRun = Math.max(this.maxPerRun, this.perRun.get(run) ?? 0);
    }
    let finished = false;
    const finish = () => {
      if (finished) return;
      finished = true;
      this.inFlight--;
      if (onStripeUrl) this.stripeInFlight--;
      this.completed++;
      if (run) this.perRun.set(run, (this.perRun.get(run) ?? 1) - 1);
    };
    request.signal.addEventListener("abort", finish, { once: true });

    await tick();
    let planned = this.fault?.(request, request.index);
    if (planned?.kind === "gated") {
      await this.gate(planned.gate).held;
      planned = planned.then;
    }
    const fault = planned;
    if (fault?.kind === "fetchError") {
      finish();
      throw new TypeError("network error");
    }
    if (fault?.kind === "holdHeaders") await this.gate().held;
    const size = this.bytes.length;
    const last = Math.min(request.last, size - 1);
    let payload = this.bytes.subarray(request.start, last + 1);
    // A server that ignores Range sends the whole file from byte 0, with its length.
    if (fault?.kind === "ignoreRange") payload = this.bytes;
    if (fault?.kind === "short") payload = payload.subarray(0, fault.bytes);
    if (fault?.kind === "long")
      payload = this.bytes.subarray(request.start, last + 1 + fault.extra);
    const total = fault?.kind === "total" ? fault.total : size;
    const modified = fault?.kind === "lastModified" ? fault.value : MODIFIED;
    const contentRange =
      fault?.kind === "contentRange"
        ? fault.value
        : `bytes ${request.start}-${last}/${fault?.kind === "unknownSize" ? "*" : total}`;
    const status =
      fault?.kind === "status" ? fault.status : fault?.kind === "ignoreRange" ? 200 : 206;
    const responseHeaders = new Map([["last-modified", modified]]);
    if (fault?.kind === "ignoreRange") responseHeaders.set("content-length", String(size));
    else responseHeaders.set("content-range", contentRange);
    if (fault?.kind === "status" && fault.retryAfter) {
      responseHeaders.set("retry-after", fault.retryAfter);
    }
    let sent = 0;
    const body = new ReadableStream<Uint8Array>({
      pull: async (controller) => {
        if (fault?.kind === "holdBody") await this.gate(fault.gate).held;
        if (fault?.kind === "holdBodyThenError") {
          await this.gate().held;
          finish();
          controller.error(new Error("connection reset"));
          return;
        }
        if (fault?.kind === "slowBody") {
          // Like a real body, the wait ends when the request aborts.
          await new Promise<void>((resolve) => {
            const timer = setTimeout(resolve, fault.intervalMs);
            request.signal.addEventListener(
              "abort",
              () => {
                clearTimeout(timer);
                resolve();
              },
              { once: true },
            );
          });
        }
        if (fault?.kind === "holdBodyUntilAbort" && !request.signal.aborted) {
          await new Promise<void>((resolve) =>
            request.signal.addEventListener("abort", () => resolve(), { once: true }),
          );
        }
        await tick();
        if (request.signal.aborted) {
          controller.error(new Error("aborted"));
          return;
        }
        if (fault?.kind === "bodyError" && sent >= fault.afterBytes) {
          finish();
          controller.error(new Error("connection reset"));
          return;
        }
        if (sent >= payload.length) {
          finish();
          controller.close();
          return;
        }
        const chunk = payload.slice(sent, sent + (fault?.kind === "long" ? Infinity : 512 * KIB));
        sent += chunk.length;
        controller.enqueue(chunk);
      },
      cancel: () => finish(),
    });
    return {
      ok: status >= 200 && status < 300,
      status,
      statusText: "",
      type: "basic",
      redirected: false,
      headers: {
        get: (name: string) => responseHeaders.get(name.toLowerCase()) ?? null,
        has: (name: string) => responseHeaders.has(name.toLowerCase()),
      },
      body,
    };
  };
}

/** True for the open's probe: the request for byte 1 alone. No data range asks for byte 1 alone. */
export function isProbe(request: Served): boolean {
  return request.start === 1 && request.last === 1;
}

/** The server's requests without the probe, in order. */
export function media(server: FakeServer): Served[] {
  return server.requests.filter((request) => !isProbe(request));
}

/** Reads a `read()` result, bytes or a stream of bytes, into one array. */
export async function collect(
  result: Uint8Array | globalThis.ReadableStream<Uint8Array>,
): Promise<Uint8Array> {
  if (result instanceof Uint8Array) return result;
  const parts: Uint8Array[] = [];
  const reader = result.getReader();
  while (true) {
    const { done, value } = await reader.read();
    if (done) break;
    parts.push(value);
  }
  const bytes = new Uint8Array(parts.reduce((sum, part) => sum + part.length, 0));
  let at = 0;
  for (const part of parts) {
    bytes.set(part, at);
    at += part.length;
  }
  return bytes;
}

const readers: RangeReader[] = [];

/** Disposes every reader `makeReader` created. Each test file calls it from its own `afterEach`. */
export function disposeReaders() {
  for (const reader of readers.splice(0)) reader.dispose();
}

export function makeReader(
  server: FakeServer,
  options: Partial<Pick<RangeReaderOptions, "getRetryDelay" | "storeBytes">> = {},
  stripeUrl = STRIPE_URL,
) {
  let runs = 0;
  const metered: MeteredFetch = {
    fetch: server.fetch as unknown as MeteredFetch["fetch"],
    newRun: (): MediaRun => ({
      request: runs++,
      bytes: 0,
      first: 0,
      last: 0,
      spans: [],
      report: null,
    }),
  };
  const reader = new RangeReader({
    url: HEAD_URL,
    stripeUrl,
    requestInit: { headers: {}, cache: "no-store" },
    storeBytes: 96 * MIB,
    getRetryDelay: () => 0,
    ...options,
    metered,
  });
  readers.push(reader);
  return { reader, runs: () => runs };
}

export const readBytes = (reader: RangeReader, start: number, end: number) =>
  collect(reader.read(start, end));

/** The request's position among the media requests. */
export const mediaIndex = (server: FakeServer, request: Served) => media(server).indexOf(request);

/**
 * A reader on `server` in steady playback: opened, with its probe answered, started and playable,
 * so nothing holds its read-ahead. With one URL there is no probe to wait for.
 */
export async function opened(...args: Parameters<typeof makeReader>) {
  const made = makeReader(...args);
  expect(await made.reader.open()).toEqual({ mode: "ranged", size: args[0].bytes.length });
  if ((args[2] ?? STRIPE_URL) === STRIPE_URL) {
    await vi.waitFor(() => expect(args[0].requests.find(isProbe)?.signal.aborted).toBe(true), {
      interval: 1,
    });
    // The probe's verdict reaches the reader just after its signal ends.
    await tick();
  }
  made.reader.start();
  made.reader.readAhead();
  return made;
}
