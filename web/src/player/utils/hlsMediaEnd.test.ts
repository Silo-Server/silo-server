import type HlsType from "hls.js";
import type { Fragment } from "hls.js";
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
  const video = { currentTime: 0, ranges: [] as Array<[number, number]> };
  const signalEnd = vi.fn();
  const hls = { levels: [{ details }], bufferedToEnd: false };
  const end = createHlsMediaEnd(
    hls as unknown as HlsType,
    {
      get currentTime() {
        return video.currentTime;
      },
      get buffered() {
        return {
          length: video.ranges.length,
          start: (i: number) => video.ranges[i]![0],
          end: (i: number) => video.ranges[i]![1],
        };
      },
    },
    signalEnd,
  );
  return {
    details,
    hls,
    video,
    end,
    signalEnd,
    load: (from: number, to: number, media: object = {}) => {
      for (const frag of fragments.slice(from, to + 1))
        Object.assign(frag, { endPTS: frag.end, elementaryStreams: { video: {} } }, media);
    },
    empty: (sn: number, gap = true) => end.segmentEmpty(Object.assign(fragments[sn]!, { gap })),
    lastListed: () => details.fragments.at(-1),
  };
}

it("ends at the last segment with media, and again after a seek back", () => {
  const { details, hls, video, end, signalEnd, load, empty, lastListed } = stream({ listed: 34 });
  // The video ends at 29 s in segment 14, whose audio runs on to 33 s.
  load(6, 13);
  load(14, 14, { end: 33, endPTS: 33, minEndPTS: 29 });
  video.currentTime = 20;
  video.ranges = [[12, 29.02]];
  end.check();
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
  // while a segment before the end is missing or was flushed, which leaves the
  // segment its times.
  hls.bufferedToEnd = false;
  video.currentTime = 2;
  load(1, 2);
  video.ranges = [
    [2, 6],
    [12, 29.02],
  ];
  end.check();
  load(3, 6);
  const flushed = { elementaryStreams: { audio: null, video: null, audiovideo: null } };
  load(7, 14, flushed);
  video.ranges = [[2, 14.02]];
  end.check();
  load(7, 13);
  video.ranges = [[2, 28]];
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
  load(14, 14, { endPTS: 33, minEndPTS: 29 });
  video.ranges = [[2, 29.02]];
  end.check();
  expect(signalEnd).toHaveBeenCalledTimes(2);
});

it("ends once the playhead has passed a hole that was ahead of it", () => {
  const { video, end, signalEnd, load, empty } = stream({ listed: 34 });
  load(0, 14, { minEndPTS: 29 });
  video.ranges = [[0.22, 29.02]];
  empty(15);
  end.check();
  expect(signalEnd).not.toHaveBeenCalled();
  video.currentTime = 0.25;
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
});

it("ends after a seek past the video into sound alone, and after a seek back from there", () => {
  const { video, end, signalEnd, load, empty } = stream({ listed: 308 });
  // The video ends at 299 s. FFmpeg restarted at 302 s writes sound only,
  // which `buffered` never shows.
  load(0, 3);
  video.ranges = [[0, 8]];
  video.currentTime = 304;
  load(151, 151, { end: 307, endPTS: 307, elementaryStreams: { audio: {} } });
  empty(152);
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();

  video.currentTime = 290;
  load(145, 148);
  load(149, 149, { minEndPTS: 299 });
  video.ranges = [
    [0, 8],
    [290, 299],
  ];
  end.check();
  expect(signalEnd).toHaveBeenCalledOnce();
  load(150, 150, { elementaryStreams: { audio: {} } });
  end.check();
  expect(signalEnd).toHaveBeenCalledTimes(2);
});

it("leaves the segment before an empty one to hls.js when it was not loaded", () => {
  const { video, end, signalEnd, load, empty, lastListed } = stream({ listed: 308 });
  load(0, 3);
  video.ranges = [[0, 8]];
  video.currentTime = 305;
  empty(152);
  end.check();
  expect(lastListed()).toMatchObject({ sn: 151, endList: true });
  empty(151);
  end.check();
  expect(lastListed()).toMatchObject({ sn: 150, endList: true });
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
