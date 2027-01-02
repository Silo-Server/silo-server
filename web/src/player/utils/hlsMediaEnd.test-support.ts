import type HlsType from "hls.js";
import type {
  BufferCreatedData,
  BufferFlushedData,
  BufferFlushingData,
  FragLoadedData,
  Fragment,
} from "hls.js";
import { vi } from "vitest";
import { createHlsMediaEnd } from "./hlsMediaEnd";

type SourceBufferName = BufferFlushedData["type"];

const NO_STREAMS = { audio: null, video: null, audiovideo: null };
// hls.js marks an fMP4 segment as a gap when only one of its tracks has media.
export const ONE_TRACK_OF_FMP4 = { gap: true, elementaryStreams: NO_STREAMS };

interface StreamOptions {
  listed: number;
  live?: boolean;
  fmp4?: boolean;
  silent?: boolean;
}

const ranges = (...covered: [number, number][]) =>
  ({
    length: covered.length,
    start: (index: number) => covered[index]![0],
    end: (index: number) => covered[index]![1],
  }) as TimeRanges;

/** What hls.js reports for a loaded segment whose stream end header is `header`. */
export const response = (frag: Fragment, header: string | null) =>
  ({
    frag,
    networkDetails: {
      getResponseHeader: (name: string) => (name === "X-Silo-Stream-End" ? header : null),
    },
  }) as unknown as FragLoadedData;

/** A stream of two-second segments, listed up to `listed` seconds. */
export function stream({ listed, live = false, fmp4 = false, silent = false }: StreamOptions) {
  const fragments = Array.from(
    { length: listed / 2 },
    (_, sn) =>
      ({
        sn,
        level: 0,
        type: "main",
        start: sn * 2,
        end: sn * 2 + 2,
        elementaryStreams: NO_STREAMS,
      }) as unknown as Fragment,
  );
  const details = { fragments, live, edge: listed, endSN: fragments.length - 1 };
  const video = { currentTime: 0, seeking: false, buffered: ranges([0, listed]) };
  const signalEnd = vi.fn();
  const level = { details, fragmentError: 0 };
  const hls = {
    levels: [level],
    bufferedToEnd: false,
    hasEnoughToStart: true,
    startPosition: 0,
    startLoad: vi.fn(),
  };
  // hls.js does the operations of each source buffer in order. A removal that
  // starts past the end of the media takes nothing, and one that takes media
  // goes on until the test says that it is `flushed`. Any removal from a buffer
  // that the stream doesn't have fails at once.
  const queues: Record<string, BufferFlushingData[]> = {};
  const takeNothing = (type: SourceBufferName) => {
    const queue = (queues[type] ??= []);
    while (queue[0] && queue[0].startOffset > listed) {
      const { startOffset, endOffset } = queue.shift()!;
      end.bufferFlushed({ type, start: startOffset, end: endOffset });
    }
  };
  const queueRemoval = (data: BufferFlushingData) => {
    const names = data.type ? [data.type] : bufferNames;
    for (const name of names) {
      if (bufferNames.includes(name)) (queues[name] ??= []).push(data);
      else failed(name);
    }
    names.forEach(takeNothing);
    end.bufferFlushing(data);
  };
  const end = createHlsMediaEnd(hls as unknown as HlsType, video, signalEnd, queueRemoval);
  const bufferNames: SourceBufferName[] = fmp4
    ? ["audiovideo"]
    : silent
      ? ["video"]
      : ["audio", "video"];
  const tracks = Object.fromEntries(bufferNames.map((name) => [name, {}]));
  end.buffersCreated({ tracks } as BufferCreatedData);
  const failed = (type: SourceBufferName) =>
    end.bufferFlushed({ type, start: 0, end: 0, error: new Error() });
  const finish = (type: SourceBufferName, report: () => void) => {
    report();
    queues[type]!.shift();
    takeNothing(type);
  };
  return {
    details,
    level,
    hls,
    video,
    end,
    signalEnd,
    /** What sound and picture both cover. */
    buffer: (...covered: [number, number][]) => {
      video.buffered = ranges(...covered);
    },
    load: (from: number, to: number, media: object = {}) => {
      for (const frag of details.fragments.slice(from, to + 1)) {
        const elementaryStreams = { ...NO_STREAMS, video: {}, audio: {} };
        end.segmentBuffered(Object.assign(frag, { elementaryStreams }, media));
      }
    },
    flush: (type: BufferFlushingData["type"], startOffset: number, endOffset = Infinity) =>
      queueRemoval({ type, startOffset, endOffset }),
    flushed: (type: SourceBufferName, start: number, to = Infinity) =>
      finish(type, () => end.bufferFlushed({ type, start, end: to })),
    flushFailed: (type: SourceBufferName) => finish(type, () => failed(type)),
    /** hls.js reports a failure at once, before its event for the start gets here. */
    flushRefused: (type: BufferFlushingData["type"], refusedBy: SourceBufferName) => {
      failed(refusedBy);
      for (const name of type ? [type] : bufferNames)
        if (name !== refusedBy) (queues[name] ??= []).push({ type, startOffset: 0, endOffset: 1 });
      end.bufferFlushing({ type, startOffset: 29.5, endOffset: Infinity });
    },
    /** hls.js or the browser makes room by itself, ahead of what is queued. */
    makeRoom: (type: SourceBufferName, start: number, to: number) =>
      end.bufferFlushed({ type, start, end: to }),
    makeRoomFailed: failed,
    queues,
    // hls.js forgets what a segment held once some of it left the buffer.
    evict: (from: number, to: number) => {
      for (const frag of details.fragments.slice(from, to + 1))
        Object.assign(frag, { elementaryStreams: NO_STREAMS });
    },
    // An empty segment, marked by the server as past the end unless told not to.
    empty: (sn: number, { gap = true, header = "1" as string | null } = {}) => {
      const frag = Object.assign(fragments[sn]!, { gap });
      end.segmentLoaded(response(frag, header));
      end.segmentEmpty(frag);
    },
    lastListed: () => details.fragments.at(-1),
  };
}

/** An fMP4 stream loaded from 0:28 to the end, with nothing in `buffered`. */
export function tail({ started = false, playhead = 0, startPosition = 28.2, from = 14 } = {}) {
  const player = stream({ listed: 34, fmp4: true });
  player.buffer();
  Object.assign(player.hls, { hasEnoughToStart: started, startPosition });
  player.video.currentTime = playhead;
  player.load(from, 14, ONE_TRACK_OF_FMP4);
  player.empty(15);
  player.end.check();
  return player;
}
