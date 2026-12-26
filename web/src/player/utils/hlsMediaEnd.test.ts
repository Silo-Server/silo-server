import type HlsType from "hls.js";
import type { BufferFlushedData, BufferFlushingData, Fragment } from "hls.js";
import { expect, it, vi } from "vitest";
import { createHlsMediaEnd } from "./hlsMediaEnd";

/** A stream of two-second segments, listed up to `listed` seconds. */
function stream({ listed, live = false }: { listed: number; live?: boolean }) {
  const fragments = Array.from(
    { length: listed / 2 },
    (_, sn) =>
      ({
        sn,
        level: 0,
        type: "main",
        start: sn * 2,
        end: sn * 2 + 2,
        elementaryStreams: {},
      }) as unknown as Fragment,
  );
  const details = { fragments, live, edge: listed, endSN: fragments.length - 1 };
  const video = { currentTime: 0 };
  const signalEnd = vi.fn();
  const hls = { levels: [{ details }], bufferedToEnd: false };
  const end = createHlsMediaEnd(hls as unknown as HlsType, video, signalEnd);
  return {
    details,
    hls,
    video,
    end,
    signalEnd,
    load: (from: number, to: number, media: object = {}, track = "video") => {
      for (const frag of fragments.slice(from, to + 1)) {
        const elementaryStreams = { [track]: { startPTS: frag.start, endPTS: frag.end } };
        end.segmentBuffered(Object.assign(frag, { elementaryStreams }, media));
      }
    },
    flush: (type: BufferFlushingData["type"], startOffset: number) =>
      end.bufferFlushing({ type, startOffset, endOffset: Infinity }),
    flushed: (type: BufferFlushedData["type"]) =>
      end.bufferFlushed({ type, start: 0, end: Infinity }),
    // hls.js forgets what a segment held when that leaves the buffer.
    evict: (from: number, to: number) => {
      for (const frag of fragments.slice(from, to + 1))
        Object.assign(frag, { elementaryStreams: { audio: null, video: null, audiovideo: null } });
    },
    empty: (sn: number, gap = true) => end.segmentEmpty(Object.assign(fragments[sn]!, { gap })),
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
  expect(lastListed()).toMatchObject({ sn: 14, endList: true });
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
  // hls.js marks an fMP4 segment as a gap when only one of its tracks has media.
  {
    why: "one track of an fMP4 stream",
    media: { gap: true, elementaryStreams: { audiovideo: null } },
  },
])("ends when the last segment holds $why", ({ media }) => {
  const { video, end, signalEnd, load, empty } = stream({ listed: 34 });
  video.currentTime = 25;
  load(12, 13);
  load(14, 14, media);
  empty(15);
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("waits for a tail that is being flushed, until it has loaded again", () => {
  const { video, end, signalEnd, load, evict, empty, flush, flushed } = stream({ listed: 34 });
  load(9, 14);
  empty(15);
  // hls.js removes the picture from the buffer only after this event.
  flush("video", 20.05);
  video.currentTime = 22.5;
  end.check();
  evict(10, 14);
  flushed("video");
  load(11, 13);
  expect(signalEnd).not.toHaveBeenCalled();
  load(14, 14);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("does not wait for what a flush leaves in the buffer", () => {
  const { video, end, signalEnd, load, empty, flush, flushed } = stream({ listed: 34 });
  load(9, 12);
  load(13, 14, {}, "audio");
  empty(15);
  video.currentTime = 27;
  flush("video", 20.05);
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();

  // A flush can fail. hls.js then keeps the segments and doesn't load them again.
  flush("audio", 0);
  end.check();
  flushed("video");
  expect(signalEnd).toHaveBeenCalledOnce();
  flushed("audio");
  expect(signalEnd).toHaveBeenCalledTimes(2);
});

it("has hls.js load a flushed gap at the end again", () => {
  const { video, end, signalEnd, load, evict, empty, flush, flushed, lastListed } = stream({
    listed: 34,
  });
  const gap = { gap: true, elementaryStreams: { audiovideo: null } };
  video.currentTime = 20;
  load(10, 13, {}, "audiovideo");
  load(14, 14, gap);
  empty(15);
  flush(null, 0);
  evict(10, 13);
  flushed("audiovideo");
  expect(lastListed()).toMatchObject({ sn: 14, gap: false, endList: true });
  load(10, 13, {}, "audiovideo");
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  load(14, 14, gap);
  expect(signalEnd).toHaveBeenCalledOnce();

  end.mediaDetached();
  expect(lastListed()).toMatchObject({ sn: 14, gap: false });
});

it("loads everything again after the buffer is gone", () => {
  const { end, signalEnd, load, empty } = stream({ listed: 6 });
  load(0, 1);
  empty(2);
  // hls.js leaves the segments their streams here.
  end.mediaDetached();
  end.check();
  load(0, 0);
  expect(signalEnd).not.toHaveBeenCalled();
  load(1, 1);
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("leaves the segment before an empty one to hls.js when it was not loaded", () => {
  const { video, end, signalEnd, load, empty, lastListed } = stream({ listed: 308 });
  load(0, 3);
  video.currentTime = 305;
  empty(152);
  end.check();
  expect(lastListed()).toMatchObject({ sn: 151, endList: true });
  empty(151);
  end.check();
  expect(lastListed()).toMatchObject({ sn: 150, endList: true });
  expect(signalEnd).not.toHaveBeenCalled();
});

it("does not end at an empty segment that it had to keep", () => {
  const { details, video, end, signalEnd, load, empty } = stream({ listed: 130 });
  load(0, 3);
  // A seek into a tail of more than a minute finds it empty back to front.
  video.currentTime = 80;
  empty(35);
  const kept = details.fragments[34]!;
  empty(34);
  end.segmentBuffered(kept);
  expect(details.fragments.at(-1)).toBe(kept);
  end.mediaDetached();
  expect(details.fragments.at(-1)).toBe(kept);
  expect(signalEnd).not.toHaveBeenCalled();
});

it.each([
  { why: "more than a minute before the listed end", listed: 200, sn: 60 },
  { why: "in a stream that is still growing", listed: 34, live: true, sn: 15 },
  { why: "that hls.js will load again", listed: 34, sn: 15, gap: false },
])("keeps the playlist for an empty segment $why", ({ listed, live, sn, gap }) => {
  const { details, empty } = stream({ listed, live });
  empty(sn, gap);
  expect(details.fragments).toHaveLength(listed / 2);
});
