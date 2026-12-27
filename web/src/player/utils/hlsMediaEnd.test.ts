import type HlsType from "hls.js";
import type {
  BufferCreatedData,
  BufferFlushedData,
  BufferFlushingData,
  FragLoadedData,
  Fragment,
  InitPTSFoundData,
} from "hls.js";
import { describe, expect, it, vi } from "vitest";
import { createHlsMediaEnd } from "./hlsMediaEnd";

type SourceBufferName = BufferFlushedData["type"];

const NO_STREAMS = { audio: null, video: null, audiovideo: null };
// hls.js marks an fMP4 segment as a gap when only one of its tracks has media.
const ONE_TRACK_OF_FMP4 = { gap: true, elementaryStreams: NO_STREAMS };

interface StreamOptions {
  listed: number;
  live?: boolean;
  fmp4?: boolean;
}

const ranges = (...covered: [number, number][]) =>
  ({
    length: covered.length,
    start: (index: number) => covered[index]![0],
    end: (index: number) => covered[index]![1],
  }) as TimeRanges;

/** What hls.js reports for a loaded segment whose stream end header is `header`. */
const response = (frag: Fragment, header: string | null) =>
  ({
    frag,
    networkDetails: {
      getResponseHeader: (name: string) => (name === "X-Silo-Stream-End" ? header : null),
    },
  }) as unknown as FragLoadedData;

/** A stream of two-second segments, listed up to `listed` seconds. */
function stream({ listed, live = false, fmp4 = false }: StreamOptions) {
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
  // goes on until the test says that it is `flushed`.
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
    for (const name of names) (queues[name] ??= []).push(data);
    names.forEach(takeNothing);
    end.bufferFlushing(data);
  };
  const end = createHlsMediaEnd(hls as unknown as HlsType, video, signalEnd, queueRemoval);
  const bufferNames: SourceBufferName[] = fmp4 ? ["audiovideo"] : ["audio", "video"];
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

it("ends at the last segment with media, and again after a seek back", () => {
  const { details, hls, video, end, signalEnd, load, evict, empty, lastListed } = stream({
    listed: 34,
  });
  video.currentTime = 20;
  load(6, 14);
  expect(signalEnd).not.toHaveBeenCalled();

  empty(15);
  expect(lastListed()).toMatchObject({ sn: 14 });
  // Marked as the last one, hls.js would signal the end during a removal.
  expect(lastListed()?.endList).toBeUndefined();
  expect(details.endSN).toBe(14);
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
  hls.bufferedToEnd = true;
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();

  // Loading what the viewer went back to reopens the stream. It has not ended
  // while a segment before the end is missing or was evicted.
  hls.bufferedToEnd = false;
  video.currentTime = 2;
  load(1, 4);
  evict(7, 14);
  load(5, 13);
  expect(signalEnd).toHaveBeenCalledOnce();
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledTimes(2);
});

it.each([
  { why: "picture alone", media: { elementaryStreams: { video: {}, audio: null } } },
  { why: "sound alone", media: { elementaryStreams: { video: null, audio: {} } } },
  { why: "one track of an fMP4 stream", media: ONE_TRACK_OF_FMP4 },
])("ends when the last segment holds $why", ({ media }) => {
  const { video, end, signalEnd, load, empty } = stream({ listed: 34 });
  video.currentTime = 25;
  load(12, 13);
  load(14, 14, media);
  empty(15);
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("waits until both tracks of a removal are done, and what they took is back", () => {
  const { video, end, signalEnd, load, evict, empty, flush, flushed } = stream({ listed: 34 });
  load(9, 14);
  empty(15);
  video.currentTime = 28.5;
  // Only sound is left after 29.5, so the picture's removal takes nothing.
  flush(null, 29.5);
  flushed("video", 29.5);
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  evict(14, 14);
  flushed("audio", 29.5);
  expect(signalEnd).not.toHaveBeenCalled();
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("waits for every removal queued on one track", () => {
  const { queues, video, end, signalEnd, load, evict, empty, flush, flushed } = stream({
    listed: 34,
  });
  load(0, 14);
  empty(15);
  video.currentTime = 22.5;
  flush("video", 0, 2);
  flush("video", 20.05);
  // Any removal of sound would have hls.js append sound that it holds back.
  expect(queues).not.toHaveProperty("audio");
  evict(0, 0);
  flushed("video", 0, 2);
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  evict(10, 14);
  flushed("video", 20.05);
  load(10, 13);
  expect(signalEnd).not.toHaveBeenCalled();
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("is not misled by the room that hls.js and the browser make by themselves", () => {
  const player = stream({ listed: 34 });
  const { video, end, signalEnd, load, evict, empty, flush, flushed, flushFailed } = player;
  load(9, 14);
  empty(15);
  video.currentTime = 28.5;
  flush("audio", 0, 2);
  flush("audio", 29.5);
  // The source buffer was full, so hls.js removes some before those two. That
  // can fail, and can be the same range.
  player.makeRoomFailed("audio");
  player.makeRoom("audio", 0, 2);
  player.makeRoom("audio", 29.5, Infinity);
  end.check();
  flushed("audio", 0, 2);
  player.makeRoomFailed("audio");
  player.makeRoomFailed("video");
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  evict(14, 14);
  flushed("audio", 29.5);
  expect(signalEnd).not.toHaveBeenCalled();
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledOnce();

  // Nothing else has it end a paused video, also if hls.js's own removal and
  // then the queued one fail.
  flush("audio", 0, 2);
  player.makeRoomFailed("audio");
  expect(signalEnd).toHaveBeenCalledOnce();
  flushed("audio", 0, 2);
  expect(signalEnd).toHaveBeenCalledTimes(2);
  flush("audio", 0, 2);
  player.makeRoomFailed("audio");
  flushFailed("audio");
  expect(signalEnd).toHaveBeenCalledTimes(3);
});

it("does not wait for a removal that hls.js is done with at once", () => {
  const { video, end, signalEnd, load, empty, flush, flushRefused } = stream({ listed: 34 });
  load(9, 14);
  empty(15);
  video.currentTime = 20;
  flush(null, 90);
  expect(signalEnd).toHaveBeenCalledOnce();
  flushRefused("audio", "audio");
  expect(signalEnd).toHaveBeenCalledTimes(2);
  end.check();
  expect(signalEnd).toHaveBeenCalledTimes(3);
});

it("waits for a removal that follows one hls.js refused at once", () => {
  const { video, end, signalEnd, load, evict, empty, flush, flushed, flushRefused } = stream({
    listed: 34,
  });
  load(9, 14);
  video.currentTime = 28.5;
  // All in one turn, and hls.js takes only the second.
  flushRefused("audio", "audio");
  flush("audio", 29.5);
  flush("video", 90);
  empty(15);
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  evict(14, 14);
  flushed("audio", 29.5);
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("waits for one track of a removal that hls.js refused at once for the other", () => {
  const { video, end, signalEnd, load, empty, flushed, flushRefused } = stream({ listed: 34 });
  load(9, 14);
  empty(15);
  video.currentTime = 28.5;
  flushRefused(null, "video");
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  flushed("audio", 29.5);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("does not wait for what a removal leaves in the buffer", () => {
  const { video, end, signalEnd, load, empty, flush, flushed, flushFailed } = stream({
    listed: 34,
  });
  load(9, 12);
  load(13, 14, { elementaryStreams: { video: null, audio: {} } });
  empty(15);
  video.currentTime = 27;
  flush("video", 20.05);
  flushed("video", 20.05);
  expect(signalEnd).toHaveBeenCalledOnce();

  // hls.js keeps the segments after a removal that failed.
  flush("audio", 0);
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
  flushFailed("audio");
  expect(signalEnd).toHaveBeenCalledTimes(2);
});

it("has hls.js load a flushed gap at the end again", () => {
  const { video, end, signalEnd, load, evict, empty, flush, flushed, flushFailed, lastListed } =
    stream({ listed: 34, fmp4: true });
  video.currentTime = 20;
  load(10, 13);
  load(14, 14, ONE_TRACK_OF_FMP4);
  empty(15);
  flush(null, 0);
  flushFailed("audiovideo");
  expect(signalEnd).toHaveBeenCalledOnce();
  expect(lastListed()).toMatchObject({ sn: 14, gap: true });

  flush(null, 0);
  evict(10, 13);
  flushed("audiovideo", 0);
  expect(lastListed()).toMatchObject({ sn: 14, gap: false });
  load(10, 13);
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
  load(14, 14, ONE_TRACK_OF_FMP4);
  expect(signalEnd).toHaveBeenCalledTimes(2);

  end.mediaDetached();
  expect(lastListed()).toMatchObject({ sn: 14, gap: false });
});

it("has hls.js load every flushed gap again as if for the first time", () => {
  const { details, level, video, signalEnd, load, empty, flush, flushed } = stream({
    listed: 34,
    fmp4: true,
  });
  video.currentTime = 20;
  load(10, 12);
  for (const sn of [13, 14]) {
    level.fragmentError++;
    load(sn, sn, { ...ONE_TRACK_OF_FMP4, stats: { retry: 1 } });
    // After two errors hls.js no longer says that a segment is empty.
    expect(level.fragmentError).toBe(0);
  }
  empty(15);
  // The last gap stays, the one before it goes. After a second retry hls.js
  // would not load it any more.
  for (let round = 1; round <= 3; round++) {
    flush(null, 0, 27);
    flushed("audiovideo", 0, 27);
    expect(details.fragments[13]).toMatchObject({ gap: false, stats: null });
    expect(details.fragments[14]).toMatchObject({ gap: true });
    expect(signalEnd).toHaveBeenCalledTimes(round - 1);
    load(13, 13, { ...ONE_TRACK_OF_FMP4, stats: { retry: 1 } });
    expect(signalEnd).toHaveBeenCalledTimes(round);
  }
});

it("stops giving hls.js a gap that is removed again and again before all is loaded", () => {
  const { details, video, end, signalEnd, load, evict, empty, flush, flushed } = stream({
    listed: 34,
    fmp4: true,
  });
  video.currentTime = 24.5;
  load(12, 13);
  load(14, 14, ONE_TRACK_OF_FMP4);
  empty(15);
  const timesGivenAgain = (rounds: number, between = () => {}) => {
    let times = 0;
    for (let round = 0; round < rounds; round++) {
      flush(null, 26);
      evict(13, 13);
      flushed("audiovideo", 26);
      if (details.fragments[14]!.gap) continue;
      times++;
      load(14, 14, ONE_TRACK_OF_FMP4);
      between();
    }
    return times;
  };
  // All is back before the next removal, so there is no loop to stop.
  expect(timesGivenAgain(25, () => load(13, 13))).toBe(25);
  signalEnd.mockClear();
  expect(timesGivenAgain(25)).toBe(10);
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  // hls.js skips it from now on, so it is nothing to wait for.
  load(13, 13);
  expect(signalEnd).toHaveBeenCalledOnce();
  expect(timesGivenAgain(1)).toBe(0);
});

it("leaves the gaps of a stream with two source buffers to hls.js", () => {
  const { details, level, video, end, signalEnd, load, empty, flush, flushed } = stream({
    listed: 34,
  });
  video.currentTime = 20;
  empty(15);
  load(10, 12);
  // hls.js marks a segment without a keyframe, and goes back for one.
  level.fragmentError = 2;
  load(13, 14, { gap: true });
  expect(level.fragmentError).toBe(2);
  const marked = details.fragments.slice(13);
  flush(null, 26);
  flushed("video", 26);
  flushed("audio", 26);
  end.mediaDetached();
  expect(details.fragments[13]).toBe(marked[0]);
  expect(details.fragments[14]).toBe(marked[1]);
  expect(marked).toMatchObject([{ gap: true }, { gap: true }]);
  signalEnd.mockClear();
  load(10, 12);
  expect(signalEnd).toHaveBeenCalledOnce();
  // It loads one again by itself. What it holds can leave the buffer as well.
  end.segmentLoaded(response(marked[1]!, null));
  signalEnd.mockClear();
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("leaves a gap that was not loaded to hls.js", () => {
  const { details, video, load, empty, flush, flushed } = stream({ listed: 34, fmp4: true });
  video.currentTime = 20;
  load(10, 11);
  // One that the playlist lists as a gap, and one that hls.js is loading.
  const gaps = details.fragments.slice(12, 14);
  for (const gap of gaps) Object.assign(gap, { gap: true });
  load(14, 14, ONE_TRACK_OF_FMP4);
  empty(15);
  flush(null, 0);
  flushed("audiovideo", 0);
  expect(details.fragments[12]).toBe(gaps[0]);
  expect(details.fragments[13]).toBe(gaps[1]);
  expect(gaps).toMatchObject([{ gap: true }, { gap: true }]);
  expect(details.fragments[14]).toMatchObject({ gap: false });
});

describe("the time offset that hls.js takes from a segment", () => {
  /** hls.js reports `seconds` as taken from a segment, and goes on with what is returned. */
  const offsetFrom = (
    { details, end }: ReturnType<typeof stream>,
    sn: number,
    seconds: number,
    type = "main",
  ) => {
    const offset = { baseTime: seconds * 1000, timescale: 1000, trackId: 1 };
    const frag = { ...details.fragments[sn], type, cc: 0 };
    end.timeOffsetFound({ frag, timestampOffsets: [offset] } as unknown as InitPTSFoundData);
    return offset;
  };
  // hls.js puts a segment where the one before it ends.
  const moveUp = ({ details }: ReturnType<typeof stream>, sn: number, start: number) =>
    Object.assign(details.fragments[sn]!, { start });

  it("stays as it was if hls.js had moved the segment", () => {
    const player = stream({ listed: 34, fmp4: true });
    offsetFrom(player, 10, 0.028);
    moveUp(player, 15, 28.5);
    expect(offsetFrom(player, 15, 1.5)).toEqual({ baseTime: 28, timescale: 1000, trackId: 1 });
    expect(offsetFrom(player, 15, 1.5)).toMatchObject({ baseTime: 28 });
  });

  it("is a new one if the media's own times changed", () => {
    const player = stream({ listed: 34, fmp4: true });
    expect(offsetFrom(player, 10, 0)).toMatchObject({ baseTime: 0 });
    expect(offsetFrom(player, 11, 5)).toMatchObject({ baseTime: 5000 });
    moveUp(player, 15, 28.5);
    expect(offsetFrom(player, 15, 6.5)).toMatchObject({ baseTime: 5000 });
    // As off as this, it is not only the place that changed.
    expect(offsetFrom(player, 15, 9)).toMatchObject({ baseTime: 9000 });
    // Hardly moved, so hls.js had another reason.
    moveUp(player, 13, 25.5);
    expect(offsetFrom(player, 13, 9.4)).toMatchObject({ baseTime: 9400 });
  });

  it("is left alone for other tracks and live streams", () => {
    const player = stream({ listed: 34, fmp4: true });
    offsetFrom(player, 10, 0);
    moveUp(player, 15, 28.5);
    expect(offsetFrom(player, 15, 1.5, "audio")).toMatchObject({ baseTime: 1500 });
    const live = stream({ listed: 34, fmp4: true, live: true });
    offsetFrom(live, 10, 0);
    moveUp(live, 15, 28.5);
    expect(offsetFrom(live, 15, 1.5)).toMatchObject({ baseTime: 1500 });
  });
});

describe("a start where only one track of an fMP4 stream is left", () => {
  /** Loaded from 0:28 to the end, with nothing in `buffered`. */
  const tail = ({ started = false, playhead = 0, startPosition = 28.2, from = 14 } = {}) => {
    const player = stream({ listed: 34, fmp4: true });
    player.buffer();
    Object.assign(player.hls, { hasEnoughToStart: started, startPosition });
    player.video.currentTime = playhead;
    player.load(from, 14, ONE_TRACK_OF_FMP4);
    player.empty(15);
    player.end.check();
    return player;
  };

  it("loads what is before it, until there is some of both, and starts where it should", () => {
    const { hls, video, end, signalEnd, buffer, load } = tail();
    expect(hls.startLoad).toHaveBeenCalledExactlyOnceWith(26, true);
    // Once is enough while hls.js loads it.
    end.check();
    expect(hls.startLoad).toHaveBeenCalledOnce();
    hls.startPosition = 26;
    for (const [nth, sn] of [13, 12, 10, 6].entries()) {
      load(sn, sn, ONE_TRACK_OF_FMP4);
      expect(hls.startLoad).toHaveBeenLastCalledWith([24, 20, 12, 0][nth], true);
    }
    expect(video.currentTime).toBe(0);
    expect(signalEnd).not.toHaveBeenCalled();
    buffer([0, 2]);
    load(0, 0);
    expect(video.currentTime).toBe(28.2);
    expect(hls.startLoad).toHaveBeenCalledTimes(5);
    expect(signalEnd).toHaveBeenCalledOnce();
    // From then on the playhead is the viewer's.
    video.currentTime = 0.5;
    end.check();
    expect(video.currentTime).toBe(0.5);
  });

  it("steps over a gap", () => {
    const { hls, signalEnd, load, empty, buffer } = tail();
    empty(13, { header: null });
    load(14, 14, ONE_TRACK_OF_FMP4);
    expect(hls.startLoad).toHaveBeenLastCalledWith(24, true);
    buffer([24, 26]);
    load(12, 12);
    expect(signalEnd).toHaveBeenCalledOnce();
  });

  it("goes by the playhead once playback has started", () => {
    const { hls, video, signalEnd, buffer, load } = tail({
      started: true,
      playhead: 28.2,
      startPosition: 20,
    });
    expect(hls.startLoad).not.toHaveBeenCalled();
    expect(video.currentTime).toBe(26);
    load(13, 13, ONE_TRACK_OF_FMP4);
    expect(video.currentTime).toBe(24);
    buffer([24, 26]);
    // It may have played on a little already.
    video.currentTime = 24.1;
    load(12, 12);
    expect(video.currentTime).toBe(28.2);
    expect(signalEnd).toHaveBeenCalledOnce();
  });

  it("goes by the start position after hls.js recovered from a media error", () => {
    const { video, buffer, load } = tail({ started: true });
    expect(video.currentTime).toBe(26);
    buffer([26, 28]);
    load(13, 13);
    expect(video.currentTime).toBe(28.2);
  });

  it("does not take the viewer back", () => {
    const { video, buffer, load } = tail({ started: true, playhead: 28.2 });
    video.currentTime = 5;
    buffer([4, 6]);
    load(13, 13);
    expect(video.currentTime).toBe(5);
  });

  it("starts no later than the end", () => {
    const { video, buffer, load } = tail({ startPosition: 33 });
    buffer([26, 28]);
    load(13, 13);
    expect(video.currentTime).toBe(30);
  });

  it("gives up when there is nothing before it", () => {
    const { hls, signalEnd } = tail({ from: 0 });
    expect(hls.startLoad).not.toHaveBeenCalled();
    expect(signalEnd).not.toHaveBeenCalled();
  });
});

it("loads everything again after the buffer is gone", () => {
  const { end, signalEnd, load, empty, flush } = stream({ listed: 6 });
  load(0, 1);
  empty(2);
  // hls.js drops its queue here, and leaves the segments their streams.
  flush(null, 0);
  end.mediaDetached();
  end.check();
  load(0, 0);
  expect(signalEnd).not.toHaveBeenCalled();
  load(1, 1);
  expect(signalEnd).toHaveBeenCalledOnce();

  // Without source buffers it takes no removals either.
  end.mediaDetached();
  flush(null, 0);
  end.buffersCreated({ tracks: { audio: {}, video: {} } } as BufferCreatedData);
  load(0, 1);
  expect(signalEnd).toHaveBeenCalledTimes(2);
});

it("leaves the segment before an empty one to hls.js when it was not loaded", () => {
  const { level, video, end, signalEnd, load, empty, lastListed } = stream({ listed: 308 });
  load(0, 3);
  video.currentTime = 305;
  for (const sn of [152, 151]) {
    level.fragmentError++;
    empty(sn);
    end.check();
    expect(lastListed()).toMatchObject({ sn: sn - 1 });
    expect(level.fragmentError).toBe(0);
  }
  expect(signalEnd).not.toHaveBeenCalled();
});
it.each([
  // A seek into a tail of more than a minute finds it empty back to front.
  { what: "a segment past the end", empties: [{ sn: 35 }, { sn: 34 }] },
  { what: "a gap", empties: [{ sn: 34, header: null }, { sn: 35 }] },
])("does not end at $what that it had to keep", ({ empties }) => {
  const { details, video, end, signalEnd, load, empty } = stream({ listed: 130 });
  load(0, 3);
  video.currentTime = 80;
  const kept = details.fragments[34]!;
  for (const { sn, ...options } of empties) empty(sn, options);
  end.segmentBuffered(kept);
  expect(details.fragments.at(-1)).toBe(kept);
  end.mediaDetached();
  expect(details.fragments.at(-1)).toBe(kept);
  expect(signalEnd).not.toHaveBeenCalled();
});

it.each([
  { why: "more than a minute before the listed end", listed: 200, sn: 60 },
  { why: "in a stream that is still growing", listed: 34, live: true, sn: 15 },
  { why: "that the server did not mark as the end", listed: 34, sn: 15, header: null },
])("keeps the playlist for an empty segment $why", ({ listed, live, sn, header }) => {
  const { details, end, video, signalEnd, load, empty } = stream({ listed, live });
  load(0, sn - 1);
  empty(sn, { header });
  video.currentTime = sn * 2 - 1;
  end.check();
  expect(details.fragments).toHaveLength(listed / 2);
  expect(signalEnd).not.toHaveBeenCalled();
});

it("takes the server's mark only for the segment that it came with last", () => {
  const { details, end, empty } = stream({ listed: 34 });
  const [gap, last] = [details.fragments[13]!, details.fragments[15]!];
  // A seek loads another segment before hls.js reports the first one.
  end.segmentLoaded(response(gap, null));
  end.segmentLoaded(response(last, "1"));
  end.segmentEmpty(Object.assign(gap, { gap: true }));
  // Loaded again, it has no mark any more.
  empty(15, { header: null });
  expect(details.fragments).toHaveLength(17);
  end.segmentLoaded(response(last, "1"));
  end.segmentLoaded(response({ ...last, type: "audio" } as Fragment, null));
  end.segmentEmpty(last);
  expect(details.fragments).toHaveLength(15);
});

it("plays on past a gap, and ends at the segment the server marked", () => {
  const { hls, video, end, signalEnd, buffer, load, empty, lastListed } = stream({ listed: 34 });
  video.currentTime = 20;
  load(9, 11);
  empty(12, { header: null });
  load(13, 14);
  // hls.js marks no second gap so soon after the first.
  empty(15, { gap: false });
  expect(signalEnd).not.toHaveBeenCalled();
  end.segmentBuffered(lastListed()!);
  expect(lastListed()).toMatchObject({ sn: 14 });
  // The gap stays empty, so there is nothing to wait for.
  expect(signalEnd).toHaveBeenCalledOnce();

  hls.bufferedToEnd = true;
  buffer([18, 24.02], [26, 28.5]);
  const playheadAfter = (currentTime: number, seeking = false) => {
    Object.assign(video, { currentTime, seeking });
    end.check();
    return video.currentTime;
  };
  expect(playheadAfter(23.9)).toBe(23.9);
  expect(playheadAfter(24.01)).toBe(24.01);
  expect(playheadAfter(24.2, true)).toBe(24.2);
  expect(playheadAfter(24.2)).toBe(26);
  // hls.js loads what is missing in other places.
  buffer([18, 24.02], [27, 28.5]);
  expect(playheadAfter(26.5)).toBe(26.5);
  buffer([18, 24.02]);
  expect(playheadAfter(24.2)).toBe(24.2);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("waits for a gap that hls.js loads once more", () => {
  const { video, signalEnd, load, empty } = stream({ listed: 34, fmp4: true });
  video.currentTime = 20;
  load(9, 12);
  empty(13, { header: null });
  empty(14, { header: null });
  empty(15);
  load(14, 14, ONE_TRACK_OF_FMP4);
  expect(signalEnd).not.toHaveBeenCalled();
  empty(13, { header: null });
  load(14, 14, ONE_TRACK_OF_FMP4);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("has hls.js load the gaps before the end once more, and plays what they hold", () => {
  const { details, level, video, end, signalEnd, load, empty, lastListed } = stream({
    listed: 34,
  });
  video.currentTime = 24;
  load(11, 12);
  empty(13, { header: null });
  // hls.js marks no second gap so soon after the first.
  empty(14, { header: null, gap: false });
  Object.assign(details.fragments[14]!, { stats: { retry: 2 } });
  level.fragmentError = 2;
  empty(15);
  for (const sn of [13, 14])
    expect(details.fragments[sn]).toMatchObject({ sn, gap: false, elementaryStreams: null });
  expect(lastListed()).toMatchObject({ sn: 14, stats: null });
  expect(level.fragmentError).toBe(0);

  // The first is empty again. hls.js must still mark the second if that is too.
  empty(13, { header: null });
  level.fragmentError = 2;
  end.segmentBuffered(details.fragments[13]!);
  expect(level.fragmentError).toBe(0);
  video.currentTime = 28;
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  load(14, 14);
  expect(details.fragments).toHaveLength(15);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it.each([
  { why: "before the end is known", order: [13, 14, 15, 13, 14] },
  { why: "after a seek into the tail", order: [15, 14, 14, 13, 13] },
])("ends before gaps that stay empty, found $why", ({ order }) => {
  const { details, video, end, signalEnd, load, empty, lastListed } = stream({ listed: 34 });
  video.currentTime = 24;
  load(11, 12);
  for (const sn of order) {
    end.check();
    expect(signalEnd).not.toHaveBeenCalled();
    empty(sn, { header: sn === 15 ? "1" : null });
  }
  end.check();
  expect(lastListed()).toMatchObject({ sn: 12 });
  expect(details.endSN).toBe(12);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("ends after an empty segment that hls.js itself loaded again", () => {
  const { details, video, end, signalEnd, load, empty } = stream({ listed: 34 });
  video.currentTime = 26;
  load(12, 13);
  empty(14, { header: null, gap: false });
  const last = details.fragments[14]!;
  end.segmentLoaded(response(last, null));
  load(14, 14);
  empty(15);
  end.check();
  expect(details.fragments.at(-1)).toBe(last);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("never leaves hls.js without a segment", () => {
  const { details, end, signalEnd, empty } = stream({ listed: 4 });
  empty(0);
  expect(details.fragments).toHaveLength(2);
  empty(0, { header: null });
  empty(1);
  empty(0, { header: null });
  end.check();
  expect(details.fragments).toHaveLength(1);
  expect(signalEnd).not.toHaveBeenCalled();
});
