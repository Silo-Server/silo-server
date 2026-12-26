import type HlsType from "hls.js";
import type {
  BufferCreatedData,
  BufferFlushedData,
  BufferFlushingData,
  FragLoadedData,
  Fragment,
} from "hls.js";
import { expect, it, vi } from "vitest";
import { createHlsMediaEnd } from "./hlsMediaEnd";

const NO_STREAMS = { audio: null, video: null, audiovideo: null };
// hls.js marks an fMP4 segment as a gap when only one of its tracks has media.
const ONE_TRACK_OF_FMP4 = { gap: true, elementaryStreams: NO_STREAMS };

interface StreamOptions {
  listed: number;
  live?: boolean;
  fmp4?: boolean;
}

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
  const video = { currentTime: 0 };
  const signalEnd = vi.fn();
  const level = { details, fragmentError: 0 };
  const hls = { levels: [level], bufferedToEnd: false };
  const removeFrom = vi.fn();
  const end = createHlsMediaEnd(hls as unknown as HlsType, video, signalEnd, removeFrom);
  const tracks = fmp4 ? { audiovideo: {} } : { audio: {}, video: {} };
  end.buffersCreated({ tracks } as BufferCreatedData);
  return {
    details,
    level,
    hls,
    video,
    end,
    signalEnd,
    removeFrom,
    load: (from: number, to: number, media: object = {}) => {
      for (const frag of details.fragments.slice(from, to + 1)) {
        const elementaryStreams = { ...NO_STREAMS, video: {}, audio: {} };
        end.segmentBuffered(Object.assign(frag, { elementaryStreams }, media));
      }
    },
    flush: (type: BufferFlushingData["type"], startOffset: number, endOffset = Infinity) =>
      end.bufferFlushing({ type, startOffset, endOffset }),
    flushed: (type: BufferFlushedData["type"], start: number, to = Infinity) =>
      end.bufferFlushed({ type, start, end: to }),
    flushFailed: (type: BufferFlushedData["type"]) =>
      end.bufferFlushed({ type, start: 0, end: 0, error: new Error() }),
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
  const { video, signalEnd, load, evict, empty, flush, flushed, flushFailed } = stream({
    listed: 34,
  });
  load(0, 14);
  empty(15);
  video.currentTime = 22.5;
  flush("video", 0, 2);
  flush("video", 20.05);
  evict(0, 0);
  flushed("video", 0, 2);
  // Neither is one of those: the browser made room by itself, and the other track.
  flushed("video", 2, 4);
  flushFailed("audio");
  expect(signalEnd).not.toHaveBeenCalled();
  evict(10, 14);
  flushed("video", 20.05);
  load(10, 13);
  expect(signalEnd).not.toHaveBeenCalled();
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("does not wait for a removal that hls.js refused at once", async () => {
  const { video, end, signalEnd, load, empty, flush, flushed, flushFailed } = stream({
    listed: 34,
  });
  load(9, 14);
  empty(15);
  video.currentTime = 20;
  // hls.js is done with both before its event for the start gets here.
  flushed("video", 90);
  flush("video", 90);
  flushFailed("audio");
  flush("audio", 25, 24);
  signalEnd.mockClear();
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();

  // The browser made room by itself. hls.js removes more, and later the same.
  flushed("video", 0, 2);
  flush("video", 0, 4);
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
  flushed("video", 0, 4);
  expect(signalEnd).toHaveBeenCalledTimes(2);
  flushed("video", 0, 2);
  await Promise.resolve();
  flush("video", 0, 2);
  end.check();
  expect(signalEnd).toHaveBeenCalledTimes(2);
});

it("waits for a removal that follows one hls.js refused at once", () => {
  const { video, end, signalEnd, load, evict, empty, flush, flushed, flushFailed } = stream({
    listed: 34,
  });
  load(9, 14);
  empty(15);
  video.currentTime = 28.5;
  // All in one turn, and hls.js takes only the second.
  flushFailed("audio");
  flush("audio", 25, 24);
  flush("audio", 29.5);
  flushed("video", 90);
  flush("video", 90);
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  evict(14, 14);
  flushed("audio", 29.5);
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("waits for one track of a removal that hls.js refused at once for the other", () => {
  const { video, end, signalEnd, load, empty, flush, flushed, flushFailed } = stream({
    listed: 34,
  });
  load(9, 14);
  empty(15);
  video.currentTime = 28.5;
  flushFailed("video");
  flush(null, 29.5);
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

it("keeps no tail behind a hole ahead of the playhead", () => {
  const { video, removeFrom, load, empty, flush } = stream({ listed: 34 });
  video.currentTime = 20;
  load(0, 14);
  flush(null, 0, 27);
  expect(removeFrom).not.toHaveBeenCalled();
  empty(15);
  flush("video", 0, 18);
  flush("video", 25);
  expect(removeFrom).not.toHaveBeenCalled();
  flush("video", 0, 27);
  expect(removeFrom).toHaveBeenCalledExactlyOnceWith(27, "video");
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
  const { video, end, signalEnd, load, empty, lastListed } = stream({ listed: 34 });
  video.currentTime = 20;
  load(9, 11);
  empty(12, { header: null });
  load(13, 14);
  // hls.js marks no second gap so soon after the first.
  empty(15, { gap: false });
  end.segmentBuffered(lastListed()!);
  expect(lastListed()).toMatchObject({ sn: 14 });
  expect(signalEnd).not.toHaveBeenCalled();
  video.currentTime = 26.1;
  end.check();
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
