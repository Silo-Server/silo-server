/** Helpers for one range request of `RangeReader`: the transport, its retries and its checks. */
import type { createMeteredFetch, MediaRun } from "./mediaFetch";

/**
 * A signal for one request: it aborts when `signal` (the range's) aborts, and when the
 * request goes `ms` without `touch()`, which a received chunk calls. The timer starts here, before
 * the fetch. `dispose()` ends the timer and the link to `signal`, and aborts the request's signal,
 * which frees a response that nobody read to its end. A deadline abort ends only this request.
 */
function inactivitySignal(
  signal: AbortSignal,
  ms: number,
): { signal: AbortSignal; touch: () => void; dispose: () => void } {
  const controller = new AbortController();
  const abort = () => controller.abort();
  let timer: ReturnType<typeof setTimeout>;
  const touch = () => {
    clearTimeout(timer);
    timer = setTimeout(abort, ms);
  };
  const dispose = () => {
    clearTimeout(timer);
    signal.removeEventListener("abort", abort);
    abort();
  };
  if (signal.aborted) abort();
  else signal.addEventListener("abort", abort, { once: true });
  touch();
  return { signal: controller.signal, touch, dispose };
}

/**
 * The protocol the browser reports for the latest completed response from `url` (`http/1.1`,
 * `h2`, `h3`), or an empty string when it reports none: a cross-origin response says only when
 * its server sent `Timing-Allow-Origin`.
 */
function responseProtocol(url: string): string {
  const name = typeof location === "undefined" ? url : new URL(url, location.href).href;
  const entries = performance.getEntriesByName?.(name, "resource") as
    | PerformanceResourceTiming[]
    | undefined;
  return entries?.[entries.length - 1]?.nextHopProtocol ?? "";
}

/**
 * True when the latest completed response from `url` came over HTTP/2 or HTTP/3, where one
 * connection carries every request; false when the browser does not say.
 */
export function sharesConnection(url: string): boolean {
  const protocol = responseProtocol(url);
  return protocol === "h2" || protocol === "h3";
}

/**
 * How long a stripe request may go without a byte, from the request until its first chunk and
 * between chunks, before it counts as failed. A cold connection on a lossy link answers within a
 * few seconds, so this leaves the plan's URL 12 s of the page's 20 s stall timeout
 * (`STALL_TIMEOUT_MS` in `EnginePlayer.ts`) to take the read over.
 */
const STRIPE_INACTIVITY_MS = 8_000;

/**
 * The most of a `Retry-After` to wait, in seconds: the page gives up on a read after 20 s
 * (`STALL_TIMEOUT_MS` in `EnginePlayer.ts`).
 */
const MAX_RETRY_AFTER_SECONDS = 10;

/** A `Content-Range` that names the range and the file's size. */
const CONTENT_RANGE = /^bytes (\d+)-(\d+)\/(\d+)$/;

export type MeteredFetch = Pick<ReturnType<typeof createMeteredFetch>, "fetch" | "newRun">;

/**
 * Returns the delay in seconds before the next attempt, or null to give up. `quiet` is true when
 * the failed range no longer serves the current position, so its failure is no outage to report.
 */
export type RetryDelay = (
  attempts: number,
  error: unknown,
  url: string,
  quiet?: boolean,
) => number | null;

/** What every range request of one reader shares. */
export interface RangeTransport {
  /** The plan's own stream URL. */
  readonly planUrl: string;
  readonly stripeUrl: string;
  /**
   * False when the stripe URL is the plan's own URL, as it is for a proxy node and for the
   * page's own origin: the ranges then have one URL, so no range is a stripe range. A transport
   * failure is retried there and a refusal fails the read, as for any read from the plan's URL.
   */
  readonly twoOrigins: boolean;
  readonly requestInit: { headers: Record<string, string>; cache?: RequestCache };
  readonly fetch: MeteredFetch["fetch"];
  /**
   * Every request of the reader counts into one run, so the page's meter sees the striped read as
   * one long request.
   */
  readonly run: MediaRun;
  readonly getRetryDelay: RetryDelay;
  /** The first response's size and modification time; every later response must match. */
  identity: { total: number; modified: string | null } | null;
  /**
   * Set by the first refusal or transport failure on the stripe URL; every range then uses the
   * plan's URL.
   */
  stripeFailed: boolean;
}

/** One closed range: `end` is cut to the file's end when the server ends its answer there. */
export interface TransportRange {
  start: number;
  end: number;
  /** True when the range uses the stripe URL; false for a head range and for the plan-URL lane. */
  stripe: boolean;
  /** False once a seek has moved on from the range's stretch: its failures are then quiet. */
  serving: () => boolean;
  /** True while a read waits on bytes the range still owes. */
  waitedOn: () => boolean;
}

/** Resolves after `ms`, or at once when `signal` aborts. */
function wait(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const done = () => {
      clearTimeout(timer);
      signal.removeEventListener("abort", done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    signal.addEventListener("abort", done, { once: true });
  });
}

/**
 * The seconds to wait after a refusal that passes, 0 when it names none: a 429, as a proxy with a
 * request limit sends, or a 503, as the server sends while it cannot check access. Null for any
 * other answer.
 */
function busySeconds(response: Response): number | null {
  if (response.status !== 429 && response.status !== 503) return null;
  const seconds = Number(response.headers.get("Retry-After") ?? 0);
  // `Retry-After` can also be a date, which is no number: it gets the usual delay.
  return seconds > 0 ? Math.min(seconds, MAX_RETRY_AFTER_SECONDS) : 0;
}

/**
 * Reads `[range.start, range.end)`, handing each chunk to `onChunk` in order. A transport failure
 * (a fetch error, a body-read error, a body that ends early) retries the rest of the range
 * through `getRetryDelay`, counted from 1 since the range last received bytes, and fails the
 * range when the delay is null. A body from the plan's URL that ends early after sending bytes is
 * asked for again with no retry counted. A 429 or a 503 from the plan's URL is retried as a
 * transport failure is, after at least its `Retry-After`. A body-read error after the response's
 * last expected byte ends the response as complete, with no retry. An answer that is not a
 * readable 206 matching the request, a transport failure, a body longer than its range, or a
 * stripe request silent for `STRIPE_INACTIVITY_MS`, from the stripe URL is no retry: it switches
 * the reader to the plan's URL, which then serves the rest of the range. Any other response from
 * the plan's URL that breaks the checks fails the range at once. Any failure, and an abort of
 * `signal`, rejects.
 *
 * `onResponse` runs once a response passes the byte checks, before its body. Resolves false,
 * having cancelled the body, when the plan's URL answers a reader's first response with a
 * whole-file `200`: it ignores `Range`.
 */
export async function readRange(
  transport: RangeTransport,
  range: TransportRange,
  signal: AbortSignal,
  onChunk: (chunk: Uint8Array) => void,
  onResponse?: () => void,
): Promise<boolean> {
  let failures = 0;
  let position = range.start;
  while (position < range.end) {
    // Read each pass: a failure on the stripe URL moves this range's retry to the plan's URL.
    const onStripe = range.stripe && !transport.stripeFailed;
    const url = onStripe ? transport.stripeUrl : transport.planUrl;
    const headers = {
      ...transport.requestInit.headers,
      Range: `bytes=${position}-${range.end - 1}`,
    };
    // A stripe request has its own signal, which the range's abort also aborts, so the inactivity
    // deadline can end that request alone. The plan's URL has no deadline.
    const stripe = onStripe ? inactivitySignal(signal, STRIPE_INACTIVITY_MS) : null;
    try {
      let response: Response;
      try {
        response = await transport.fetch(
          url,
          { ...transport.requestInit, headers, signal: stripe?.signal ?? signal },
          transport.run,
        );
      } catch (error) {
        failures = await failed(transport, range, failures, error, url, signal, onStripe);
        continue;
      }
      // The plan's URL answered the reader's first request with the whole file: it ignores
      // `Range`, so no stripe can work either.
      if (!onStripe && response.status === 200 && transport.identity === null) {
        void response.body?.cancel().catch(() => {});
        return false;
      }
      const busy = onStripe ? null : busySeconds(response);
      if (busy !== null) {
        void response.body?.cancel().catch(() => {});
        const error = new Error(`Error fetching the stream: got ${response.status}`);
        failures = await failed(transport, range, failures, error, url, signal, onStripe, busy);
        continue;
      }
      let responseEnd: number;
      try {
        responseEnd = checkResponse(transport, response, position, range.end) + 1;
      } catch (error) {
        // Nobody reads a rejected body: cancel it before its slot frees, whichever URL it
        // came from.
        void response.body?.cancel().catch(() => {});
        // Any answer from the stripe URL that is not a readable 206 for these bytes of this
        // file is the stripe URL failing: a refusal there says nothing about the plan's URL,
        // which serves the range and is checked the same way.
        if (!onStripe) throw error;
        transport.stripeFailed = true;
        continue;
      }
      onResponse?.();
      if (!response.body) {
        throw new Error(
          "Missing HTTP response body stream. The used fetch function must provide the response body as a ReadableStream.",
        );
      }
      const reader = response.body.getReader();
      // A response that delivered bytes made progress: its failure starts the count again,
      // as the stock source does, so a link that keeps dropping still finishes the range.
      let received = 0;
      let bodyFailed = false;
      while (true) {
        let result: ReadableStreamReadResult<Uint8Array>;
        try {
          result = await reader.read();
        } catch (error) {
          // Every byte of this response arrived: an error after the last one ends the
          // response, and the range, instead of failing a transport that finished its work.
          if (position >= responseEnd) break;
          failures = await failed(
            transport,
            range,
            received > 0 ? 0 : failures,
            error,
            url,
            signal,
            onStripe,
          );
          bodyFailed = true;
          break;
        }
        if (result.done) break;
        if (position + result.value.length > responseEnd) {
          void reader.cancel().catch(() => {});
          // On the stripe URL this is the stripe failing, like any other answer that is not
          // the bytes asked for: the chunk is dropped whole and the plan's URL serves the
          // range from `position`.
          if (onStripe) {
            transport.stripeFailed = true;
            bodyFailed = true;
            break;
          }
          throw new Error(
            `Response for bytes=${range.start}-${range.end - 1} is longer than its range`,
          );
        }
        stripe?.touch();
        position += result.value.length;
        received += result.value.length;
        onChunk(result.value);
      }
      if (bodyFailed) continue;
      if (position < responseEnd) {
        // The plan's URL ended its answer early after sending bytes: ask for the rest, as the
        // stock source does, without a retry or a stall report.
        if (received > 0 && !onStripe) {
          failures = 0;
          continue;
        }
        failures = await failed(
          transport,
          range,
          failures,
          new Error(`Response for bytes=${range.start}-${range.end - 1} ended early`),
          url,
          signal,
          onStripe,
        );
        continue;
      }
      // A range that reached past the end of the file ends at its last byte.
      range.end = Math.min(range.end, responseEnd);
    } finally {
      stripe?.dispose();
    }
  }
  return true;
}

/**
 * Asks the stripe URL for byte 1, the second byte: the activity log starts a play for a range
 * from byte 0, and the open already sends one. Resolves true when the answer is the matching
 * `206` of 1 byte and the browser does not report HTTP/2 or HTTP/3 for it: a browser that reports
 * no protocol leaves the stripes on. Anything else resolves false, so every range goes to the
 * plan's URL: another answer, a body other than 1 byte, a transport failure, an abort of
 * `signal`, or `STRIPE_INACTIVITY_MS` of silence. An answer that is not the matching `206` is
 * aborted on its headers, and a longer body on the chunk that passes 1 byte. A 1-byte file has no
 * byte 1, so its probe resolves false. Never rejects.
 */
export async function probeStripeUrl(
  transport: RangeTransport,
  signal: AbortSignal,
): Promise<boolean> {
  const url = transport.stripeUrl;
  const request = inactivitySignal(signal, STRIPE_INACTIVITY_MS);
  try {
    const response = await transport.fetch(
      url,
      {
        ...transport.requestInit,
        headers: { ...transport.requestInit.headers, Range: "bytes=1-1" },
        signal: request.signal,
      },
      transport.run,
    );
    const match = CONTENT_RANGE.exec(response.headers.get("Content-Range") ?? "");
    if (response.status !== 206 || match?.[1] !== "1" || match[2] !== "1" || !response.body) {
      void response.body?.cancel().catch(() => {});
      return false;
    }
    // A body longer than the 1 byte asked for is the stripe URL failing, as for a range.
    const body = response.body.getReader();
    let received = 0;
    for (let chunk = await body.read(); !chunk.done; chunk = await body.read()) {
      received += chunk.value.length;
      if (received > 1) {
        void body.cancel().catch(() => {});
        return false;
      }
      request.touch();
    }
    // A matching 206 whose body ends before its byte did not answer the probe.
    if (received !== 1) return false;
    return !sharesConnection(url);
  } catch {
    // The probe's failure is the stripe URL failing.
    return false;
  } finally {
    request.dispose();
  }
}

/**
 * Counts one transport failure of a range and waits out its retry delay.
 * Rethrows `error` when the retry delay is null or the read was aborted.
 * A failure on the stripe URL (`onStripe`) is no retry: it switches the
 * reader to the plan's URL and returns `failures` as it was. A range that no longer serves the
 * current position retries on the same delays, quietly. So does a refusal no read waits
 * on yet; `busy` is the least seconds to wait after one.
 */
async function failed(
  transport: RangeTransport,
  range: TransportRange,
  failures: number,
  error: unknown,
  url: string,
  signal: AbortSignal,
  onStripe: boolean,
  busy: number | null = null,
): Promise<number> {
  if (signal.aborted) throw error;
  if (onStripe) {
    transport.stripeFailed = true;
    return failures;
  }
  const count = failures + 1;
  const quiet = busy === null ? !range.serving() : !range.waitedOn();
  const delay = transport.getRetryDelay(count, error, url, quiet);
  if (delay === null) throw error;
  if (!Number.isFinite(delay) || delay < 0) {
    throw new TypeError("Retry delay must be a non-negative finite number.");
  }
  const seconds = Math.max(delay, busy ?? 0);
  if (seconds > 0) await wait(1000 * seconds, signal);
  if (signal.aborted) throw error;
  return count;
}

/**
 * Checks that `response` is the `206` for `[start, end)` of the same file the
 * first response described, and returns its last byte, inclusive. The
 * server ends a range that reaches past the file at the file's last byte.
 * Throws without retry on any mismatch: a replaced or re-served file must
 * not be stitched together. Sets the identity on the first response.
 */
function checkResponse(
  transport: RangeTransport,
  response: Response,
  start: number,
  end: number,
): number {
  if (response.status !== 206) {
    throw new Error(
      `Error fetching the stream: expected 206 Partial Content, got ${response.status}`,
    );
  }
  const match = CONTENT_RANGE.exec(response.headers.get("Content-Range") ?? "");
  if (!match) throw new Error("Error fetching the stream: no usable Content-Range");
  const [first, last, total] = [Number(match[1]), Number(match[2]), Number(match[3])];
  if (first !== start || last !== Math.min(end - 1, total - 1)) {
    throw new Error(
      `Error fetching the stream: asked for bytes ${start}-${end - 1}, got ${first}-${last} of ${total}`,
    );
  }
  const modified = response.headers.get("Last-Modified");
  const identity = transport.identity;
  if (identity === null) {
    transport.identity = { total, modified };
  } else if (total !== identity.total) {
    throw new Error(`The file's size changed from ${identity.total} to ${total} bytes`);
  } else if (identity.modified !== null && modified !== identity.modified) {
    throw new Error("The file changed while it was being read");
  }
  return last;
}
