import type Hls from "hls.js";
import type {
  Fragment,
  FragmentLoaderConstructor,
  FragmentLoaderContext,
  HlsConfig,
  Loader,
  LoaderCallbacks,
  LoaderConfiguration,
  LoaderStats,
} from "hls.js";
import { hasStreamEndMarker, STREAM_END_HEADER } from "../utils/hlsMediaEnd";
import {
  joinRanges,
  nextSegment,
  pauseAfterDownloadMs,
  segmentsToEvict,
  type Segment,
  type StoredSegment,
} from "./policy";
import { openSegmentStore, type SegmentStore } from "./segmentStore";

/** The download waits until hls.js holds this much media past the playhead. */
const MIN_FOREGROUND_AHEAD_SECONDS = 20;
/**
 * What hls.js holds in memory on each side of the playhead while the disk has
 * the rest. A media buffer filled to the browser's limit makes a seek wait
 * for evictions.
 */
const MEMORY_SECONDS = 30;
const IDLE_CHECK_MS = 1_000;
/** A smaller limit is not worth the round trip through the disk. */
const MIN_LIMIT_BYTES = 50 * 2 ** 20;
/** Segments waiting to be written. Past this a slow disk skips some instead of filling memory. */
const MAX_PENDING_BYTES = 64 * 2 ** 20;
/** The longest a download may take. A segment can wait for the server to produce it. */
const DOWNLOAD_TIMEOUT_MS = 45_000;
/**
 * How long hls.js waits on the disk, or on a download already fetching its
 * segment, before it asks the server itself under its own timeouts and retries.
 */
const LOCAL_WAIT_MS = 10_000;
/** The longest rest after failed downloads, so an outage is noticed ending. */
const MAX_RETRY_MS = 30_000;

/** What the disk buffer holds. */
export interface DiskBufferContents {
  bytes: number;
  /** The stored stretches, in player time. */
  ranges: [number, number][];
}

export interface DiskBufferTransport {
  hls: Hls;
  video: HTMLVideoElement;
  /**
   * How far past the playhead to download. A transcode is work the server does
   * for this viewer only, so its caller keeps this short.
   */
  maxAheadSeconds: number;
  /** What is stored changed. */
  onChange: (contents: DiskBufferContents) => void;
  /** A segment arrived from the server outside hls.js. `performance.now()` times. */
  onDownload: (request: object, bytes: number, first: number, last: number) => void;
}

type FragmentLoader = Loader<FragmentLoaderContext>;

/** Null for an init segment, which hls.js holds on to, and for subtitles. */
function keyOf(frag: Fragment): string | null {
  return frag.type === "main" && frag.sn !== "initSegment" ? `${frag.level}/${frag.sn}` : null;
}

function segmentOf(frag: Fragment): Segment {
  return {
    key: `${frag.level}/${frag.sn}`,
    start: frag.start,
    end: frag.start + frag.duration,
  };
}

/**
 * Buffers an HLS stream on disk, past what the browser lets a page hold in its
 * media buffer (about 150 MB of video in Chromium).
 *
 * hls.js keeps running the media buffer and asks `fragmentLoader` for each
 * segment. That answers from disk when it can; what the server answers instead
 * is stored on its way through. Between those requests a download fills in the
 * segments past the playhead. Any storage failure leaves hls.js loading from
 * the server as it does without this class.
 *
 * It outlives one hls.js instance: a plan change that keeps the stream, such as
 * another subtitle, detaches it and attaches it to the next.
 */
export class DiskBuffer {
  private store: SegmentStore | null = null;
  private opening: Promise<void>;
  private transport: DiskBufferTransport | null = null;
  private stored = new Map<string, StoredSegment>();
  private bytes = 0;
  private limit: number;
  private writes: Promise<void> = Promise.resolve();
  /** The size of each segment waiting to be written. */
  private pending = new Map<string, number>();
  /** The size of segments that did not fit or could not wait, which the average size hides. */
  private tooBig = new Map<string, number>();
  /** Segments with a stream-end marker that hls.js must load itself. */
  private marked = new Set<string>();
  private fromDisk = new WeakSet<object>();
  /** Requests hls.js has open with the server. The download yields to them. */
  private foreground = 0;
  private download: {
    key: string;
    abort: AbortController;
    done: Promise<ArrayBuffer | null>;
  } | null = null;
  private timer: ReturnType<typeof setTimeout> | null = null;
  private failures = 0;
  /** Set for good once the store goes, also while it is still opening. */
  private closed = false;
  private restoreMemory: (() => void) | null = null;

  constructor(limitBytes: number) {
    this.limit = limitBytes;
    this.opening = this.open();
  }

  private async open(): Promise<void> {
    try {
      const { quota, usage } = (await navigator.storage?.estimate?.()) ?? {};
      if (quota !== undefined) {
        this.limit = Math.min(this.limit, Math.max(0, quota - (usage ?? 0)));
      }
      if (this.limit < MIN_LIMIT_BYTES) return;
      const store = await openSegmentStore();
      if (this.closed) store.destroy();
      else this.store = store;
    } catch (error) {
      console.warn("[disk buffer] unavailable", error);
    }
  }

  attach(transport: DiskBufferTransport): void {
    this.transport = transport;
    this.failures = 0;
    this.marked.clear();
    void this.opening.then(() => {
      if (!this.store || this.transport !== transport) return;
      const { config } = transport.hls;
      const memory = {
        maxBufferLength: config.maxBufferLength,
        maxMaxBufferLength: config.maxMaxBufferLength,
        backBufferLength: config.backBufferLength,
      };
      this.restoreMemory = () => Object.assign(config, memory);
      config.maxBufferLength = MEMORY_SECONDS;
      config.maxMaxBufferLength = MEMORY_SECONDS;
      config.backBufferLength = MEMORY_SECONDS;
      if (this.stored.size > 0) this.report();
      this.schedule(0);
    });
  }

  /** Stops working for the current hls.js instance and keeps what is stored. */
  detach(): void {
    this.transport = null;
    this.restoreMemory = null;
    if (this.timer !== null) clearTimeout(this.timer);
    this.timer = null;
    this.download?.abort.abort();
  }

  /** Whether playback can go on from `position` (player time) without the server. */
  holds(position: number): boolean {
    return this.ranges().some(([start, end]) => start <= position && end - position >= 1);
  }

  /** Whether hls.js got the load behind `stats` from disk, so it says nothing about the network. */
  servedFromDisk(stats: object): boolean {
    return this.fromDisk.has(stats);
  }

  destroy(): void {
    this.detach();
    this.closeStore();
  }

  /** Deletes what is stored and goes on without the disk: hls.js gets its own buffer lengths back. */
  clear(): void {
    this.restoreMemory?.();
    this.download?.abort.abort();
    this.closeStore();
    this.transport?.onChange({ bytes: 0, ranges: [] });
  }

  private closeStore(): void {
    this.closed = true;
    this.store?.destroy();
    this.store = null;
    this.stored.clear();
    this.bytes = 0;
  }

  /** The `fLoader` for hls.js. */
  fragmentLoader(): FragmentLoaderConstructor {
    // eslint-disable-next-line @typescript-eslint/no-this-alias -- the class below has a `this` of its own
    const buffer = this;
    return class implements FragmentLoader {
      private readonly network: FragmentLoader;
      private closed = false;
      private onNetwork = false;
      context: FragmentLoaderContext | null = null;
      callbacks: LoaderCallbacks<FragmentLoaderContext> | null = null;

      constructor(config: HlsConfig) {
        this.network = new config.loader(config) as unknown as FragmentLoader;
      }

      get stats(): LoaderStats {
        return this.network.stats;
      }

      private leaveNetwork() {
        if (!this.onNetwork) return;
        this.onNetwork = false;
        buffer.foreground--;
      }

      destroy() {
        this.closed = true;
        this.leaveNetwork();
        this.network.destroy();
      }

      abort() {
        const wasOnNetwork = this.onNetwork;
        const closed = this.closed;
        this.closed = true;
        this.leaveNetwork();
        if (wasOnNetwork) this.network.abort();
        else if (!closed && this.context) {
          this.stats.aborted = true;
          this.callbacks?.onAbort?.(this.stats, this.context, null);
        }
      }

      getCacheAge() {
        return this.onNetwork ? (this.network.getCacheAge?.() ?? null) : null;
      }

      getResponseHeader(name: string) {
        return this.onNetwork ? (this.network.getResponseHeader?.(name) ?? null) : null;
      }

      load(
        context: FragmentLoaderContext,
        config: LoaderConfiguration,
        callbacks: LoaderCallbacks<FragmentLoaderContext>,
      ) {
        this.context = context;
        this.callbacks = callbacks;
        const key = keyOf(context.frag);
        const started = performance.now();
        const fromNetwork = () => {
          this.onNetwork = true;
          buffer.foreground++;
          buffer.stopDownload();
          this.network.load(context, config, {
            ...callbacks,
            onSuccess: (response, stats, ctx, details) => {
              this.leaveNetwork();
              // Disk hits have no response headers, which hls.js needs to detect the end.
              if (
                key !== null &&
                response.data instanceof ArrayBuffer &&
                !hasStreamEndMarker(details)
              ) {
                buffer.keep(context.frag, response.data);
              }
              callbacks.onSuccess(response, stats, ctx, details);
            },
            onError: (...args) => {
              this.leaveNetwork();
              callbacks.onError(...args);
            },
            onTimeout: (...args) => {
              this.leaveNetwork();
              callbacks.onTimeout(...args);
            },
          });
        };
        const local = key === null ? null : buffer.read(key);
        if (!local) {
          fromNetwork();
          return;
        }
        void local.then((data) => {
          if (this.closed) return;
          if (!data) {
            fromNetwork();
            return;
          }
          const { stats } = this;
          stats.loading.start = started;
          stats.loading.first = stats.loading.end = performance.now();
          stats.loaded = stats.total = data.byteLength;
          buffer.fromDisk.add(stats);
          callbacks.onSuccess({ url: context.url, data, code: 200 }, stats, context, null);
        });
      }
    } as unknown as FragmentLoaderConstructor;
  }

  /**
   * The segment from disk or from the download already fetching it. Null when
   * neither has it, and null in the end when neither delivers it in time.
   */
  private read(key: string): Promise<ArrayBuffer | null> | null {
    const local = this.localRead(key);
    if (!local) return null;
    let timer: ReturnType<typeof setTimeout>;
    const late = new Promise<null>((resolve) => {
      timer = setTimeout(() => resolve(null), LOCAL_WAIT_MS);
    });
    return Promise.race([local, late]).finally(() => clearTimeout(timer));
  }

  private localRead(key: string): Promise<ArrayBuffer | null> | null {
    if (this.download?.key === key) {
      return this.download.done.then((data) => data?.slice(0) ?? null);
    }
    if (!this.store || !this.stored.has(key)) return null;
    return this.store.get(key).then(
      (data) => data ?? this.forget([key]),
      () => this.forget([key]),
    );
  }

  private forget(keys: string[]): null {
    for (const key of keys) {
      this.bytes -= this.stored.get(key)?.bytes ?? 0;
      this.stored.delete(key);
    }
    return null;
  }

  /** hls.js is asking the server itself, so a download would only compete for the link. */
  private stopDownload(): void {
    this.download?.abort.abort();
  }

  private keep(frag: Fragment, data: ArrayBuffer): void {
    if (!this.canQueue(data.byteLength)) return;
    // hls.js hands the original to its worker, which detaches it.
    void this.write(segmentOf(frag), data.slice(0));
  }

  private canQueue(bytes: number): boolean {
    let pending = 0;
    for (const size of this.pending.values()) pending += size;
    return this.store !== null && (pending === 0 || pending + bytes <= MAX_PENDING_BYTES);
  }

  private ranges() {
    return joinRanges([...this.stored.values()].map(({ start, end }) => [start, end] as const));
  }

  private report(): void {
    this.transport?.onChange({ bytes: this.bytes, ranges: this.ranges() });
  }

  /** Stores one segment, making room first. False when it did not fit. */
  private write(segment: Segment, data: ArrayBuffer): Promise<boolean> {
    const bytes = data.byteLength;
    if (this.pending.has(segment.key)) return Promise.resolve(true);
    if (!this.canQueue(bytes)) {
      this.tooBig.set(segment.key, bytes);
      return Promise.resolve(false);
    }
    this.pending.set(segment.key, bytes);
    const result = this.writes.then(async () => {
      const { store } = this;
      if (!store || this.stored.has(segment.key)) return true;
      const playhead = this.transport?.video.currentTime ?? 0;
      const evict = segmentsToEvict(this.stored, playhead, segment.start, bytes, this.limit);
      if (!evict) {
        this.tooBig.set(segment.key, bytes);
        return false;
      }
      try {
        if (evict.length > 0) {
          this.forget(evict);
          await store.delete(evict);
        }
        await store.put(segment.key, data);
      } catch (error) {
        if (this.store !== store) return false;
        // The browser allows less than it said: live within what it took.
        console.warn("[disk buffer] write failed", error);
        this.limit = this.bytes * 0.9;
        if (this.limit < MIN_LIMIT_BYTES) this.clear();
        return false;
      }
      if (this.store !== store) return false;
      this.tooBig.delete(segment.key);
      this.stored.set(segment.key, { ...segment, bytes });
      this.bytes += bytes;
      this.report();
      return true;
    });
    const settled = () => void this.pending.delete(segment.key);
    this.writes = result.then(settled, settled);
    return result;
  }

  private schedule(delayMs: number): void {
    const { transport } = this;
    if (!transport || !this.store) return;
    if (this.timer !== null) clearTimeout(this.timer);
    this.timer = setTimeout(() => {
      this.timer = null;
      void this.step(transport).then(
        (next) => {
          if (this.transport === transport) this.schedule(next);
        },
        // hls.js was destroyed after a fatal error; there is nothing to download for.
        () => {},
      );
    }, delayMs);
  }

  /** Downloads one segment when there is one to get. Returns how long to rest. */
  private async step(transport: DiskBufferTransport): Promise<number> {
    const { hls, video } = transport;
    if (this.foreground > 0) return IDLE_CHECK_MS;
    const ahead = hls.mainForwardBufferInfo?.len ?? 0;
    if (!hls.bufferedToEnd && ahead < MIN_FOREGROUND_AHEAD_SECONDS) return IDLE_CHECK_MS;
    const fragments = hls.levels[hls.currentLevel]?.details?.fragments ?? [];
    const playhead = video.currentTime;
    const next = nextSegment(
      fragments.map(segmentOf),
      { has: (key) => this.stored.has(key) || this.pending.has(key) || this.marked.has(key) },
      playhead,
      transport.maxAheadSeconds,
    );
    const fragment = next && fragments.find((frag) => keyOf(frag) === next.key);
    if (!fragment) return IDLE_CHECK_MS;
    const average = this.stored.size > 0 ? this.bytes / this.stored.size : 0;
    const expected = Math.max(average, this.tooBig.get(next.key) ?? 0, ...this.pending.values());
    if (
      !this.canQueue(expected) ||
      !segmentsToEvict(this.stored, playhead, next.start, expected, this.limit)
    ) {
      return IDLE_CHECK_MS;
    }

    const started = performance.now();
    const abort = new AbortController();
    const timeout = setTimeout(() => abort.abort(), DOWNLOAD_TIMEOUT_MS);
    const done = this.fetchSegment(next.key, fragment, abort.signal, transport);
    this.download = { key: next.key, abort, done };
    const data = await done;
    clearTimeout(timeout);
    if (this.download?.done === done) this.download = null;
    if (abort.signal.aborted || this.transport !== transport) return IDLE_CHECK_MS;
    if (!data) {
      return Math.min(MAX_RETRY_MS, IDLE_CHECK_MS * 2 ** this.failures);
    }
    if (!(await this.write(next, data))) return IDLE_CHECK_MS;
    return pauseAfterDownloadMs(
      next,
      video.currentTime,
      video.playbackRate,
      performance.now() - started,
    );
  }

  private async fetchSegment(
    key: string,
    { url, byteRangeStartOffset: from = 0, byteRangeEndOffset: to }: Fragment,
    signal: AbortSignal,
    transport: DiskBufferTransport,
  ): Promise<ArrayBuffer | null> {
    try {
      const response = await fetch(url, {
        signal,
        credentials: "same-origin",
        headers: to ? { Range: `bytes=${from}-${to - 1}` } : undefined,
      });
      if (signal.aborted || this.transport !== transport) return null;
      if (!response.ok) throw new Error(`HTTP ${response.status}`);
      if (response.headers.get(STREAM_END_HEADER) === "1") {
        // Let hls.js fetch the response itself, including its end marker.
        this.marked.add(key);
        this.failures = 0;
        return null;
      }
      const first = performance.now();
      const data = await response.arrayBuffer();
      if (signal.aborted || this.transport !== transport) return null;
      transport.onDownload(response, data.byteLength, first, performance.now());
      this.failures = 0;
      return data;
    } catch (error) {
      if (!signal.aborted && this.transport === transport) {
        this.failures++;
        console.warn("[disk buffer] download failed", error);
      }
      return null;
    }
  }
}
