import type { BufferCreatedData } from "hls.js";
import { describe, expect, it } from "vitest";
import { ONE_TRACK_OF_FMP4, tail } from "./hlsMediaEnd.test-support";

// Playback is to start at 28.2, and hls.js was told to load 0:26 for that.
describe("what happens while an earlier segment is loaded for a start in the tail", () => {
  it.each([
    {
      what: "the buffer is gone",
      happen: ({ end }: ReturnType<typeof tail>) => end.mediaDetached(),
    },
    {
      what: "there are new source buffers",
      happen: ({ end }: ReturnType<typeof tail>) =>
        end.buffersCreated({ tracks: { audiovideo: {} } } as unknown as BufferCreatedData),
    },
  ])("asks for the segment again after $what", ({ happen }) => {
    const player = tail();
    const { hls, video, signalEnd, buffer, load } = player;
    expect(hls.startLoad).toHaveBeenCalledOnce();
    happen(player);
    load(14, 14, ONE_TRACK_OF_FMP4);
    expect(hls.startLoad).toHaveBeenCalledTimes(2);
    expect(hls.startLoad).toHaveBeenLastCalledWith(26, true);
    buffer([26, 28]);
    load(13, 13);
    expect(video.currentTime).toBe(28.2);
    expect(signalEnd).toHaveBeenCalledOnce();
  });

  it("starts where it should as soon as it can when the last segment is removed", () => {
    const { video, end, signalEnd, buffer, load, flush, flushed } = tail();
    flush(null, 0);
    flushed("audiovideo", 0);
    buffer([26, 28]);
    load(13, 13);
    // hls.js would load the title from the playhead, which was still at 0.
    expect(video.currentTime).toBe(28.2);
    // Only once.
    video.currentTime = 0;
    end.check();
    expect(video.currentTime).toBe(0);
    video.currentTime = 28.2;
    expect(signalEnd).not.toHaveBeenCalled();
    load(14, 14, ONE_TRACK_OF_FMP4);
    expect(signalEnd).toHaveBeenCalledOnce();
  });

  it.each([{ removed: true }, { removed: false }])(
    "stays at 0 if the viewer goes there (last segment removed: $removed)",
    ({ removed }) => {
      const { hls, video, end, signalEnd, buffer, load, flush, flushed } = tail();
      if (removed) flush(null, 0);
      // The playhead was at 0 already, so only the event tells.
      hls.startPosition = 0;
      end.seeking();
      if (removed) flushed("audiovideo", 0);
      buffer([0, 2]);
      load(0, 0);
      expect(video.currentTime).toBe(0);
      expect(signalEnd).not.toHaveBeenCalled();
      load(1, 13);
      if (removed) load(14, 14, ONE_TRACK_OF_FMP4);
      expect(video.currentTime).toBe(0);
      expect(signalEnd).toHaveBeenCalledOnce();
    },
  );

  it.each([
    { who: "nobody", viewer: null, at: 28.2 },
    { who: "the viewer", viewer: 0, at: 0 },
  ])("is at $at after $who went to 0 while the first segment loads", ({ viewer, at }) => {
    const { video, end, buffer, load } = tail({ started: true, playhead: 28.2 });
    for (const sn of [13, 12, 10, 6]) {
      // The helper's own seek.
      end.seeking();
      load(sn, sn, ONE_TRACK_OF_FMP4);
    }
    expect(video.currentTime).toBeCloseTo(1, 1);
    end.seeking();
    if (viewer !== null) {
      video.currentTime = viewer;
      end.seeking();
    }
    buffer([0, 0.5]);
    load(0, 0);
    expect(video.currentTime).toBe(at);
  });

  // The helper has put the playhead into 0:26, near the middle, while that loads.
  describe("with the playhead moved there", () => {
    it.each([26.55, 26.8, 27, 27.2, 27.45])("leaves a seek of the viewer to %d alone", (to) => {
      const { video, end, signalEnd, buffer, load } = tail({ started: true, playhead: 28.2 });
      video.seeking = true;
      end.seeking();
      video.currentTime = to;
      end.seeking();
      // The seek can be over before the next check, so its event has to tell.
      video.seeking = false;
      buffer([26, 28]);
      load(13, 13);
      expect(video.currentTime).toBe(to);
      expect(signalEnd).toHaveBeenCalledOnce();
    });

    it("leaves it alone before the browser reports it", () => {
      const { video, end, buffer, load } = tail({ started: true, playhead: 28.2 });
      end.seeking();
      Object.assign(video, { currentTime: 26.8, seeking: true });
      buffer([26, 28]);
      load(13, 13);
      expect(video.currentTime).toBe(26.8);
    });

    it("goes back to where the viewer went if 0:26 has only one track", () => {
      const { video, end, buffer, load } = tail({ started: true, playhead: 28.2 });
      end.seeking();
      Object.assign(video, { currentTime: 26.8, seeking: true });
      end.seeking();
      load(13, 13, ONE_TRACK_OF_FMP4);
      expect(video.currentTime).toBeCloseTo(25, 1);
      end.seeking();
      buffer([24, 26]);
      load(12, 12);
      expect(video.currentTime).toBe(26.8);
    });

    it("tells its own seek from the one before it, which the browser may report later", () => {
      const { video, end, buffer, load } = tail({ started: true, playhead: 28.2 });
      video.seeking = true;
      // One for the viewer's seek to 28.2, one for its own. Both come when the
      // playhead is where the second put it.
      end.seeking();
      end.seeking();
      buffer([26, 28]);
      load(13, 13);
      expect(video.currentTime).toBe(28.2);
    });
  });

  it("asks again after a seek in the tail, for which hls.js drops what it was loading", () => {
    const { hls, video, end, signalEnd, buffer, load } = tail();
    Object.assign(video, { currentTime: 28.4, seeking: true });
    hls.startPosition = 28.4;
    end.seeking();
    end.check();
    expect(hls.startLoad).toHaveBeenCalledTimes(2);
    buffer([26, 28]);
    load(13, 13);
    expect(video.currentTime).toBe(28.4);
    expect(signalEnd).toHaveBeenCalledOnce();
  });

  it.each([
    { holds: "both tracks", media: {}, covered: [[26, 28]] as [number, number][], at: 28.2 },
    { holds: "one track", media: ONE_TRACK_OF_FMP4, covered: [], at: 0 },
  ])("asks again if the segment with $holds is removed as it arrives", (segment) => {
    const { hls, video, signalEnd, buffer, load, evict, flush, flushed } = tail();
    flush(null, 26, 28);
    buffer(...segment.covered);
    load(13, 13, segment.media);
    expect(video.currentTime).toBe(segment.at);
    expect(hls.startLoad).toHaveBeenCalledOnce();
    evict(13, 13);
    buffer();
    flushed("audiovideo", 26, 28);
    expect(hls.startLoad).toHaveBeenCalledTimes(2);
    expect(hls.startLoad).toHaveBeenLastCalledWith(26, true);
    buffer([26, 28]);
    load(13, 13);
    expect(video.currentTime).toBe(28.2);
    expect(signalEnd).toHaveBeenCalledOnce();
  });
});
