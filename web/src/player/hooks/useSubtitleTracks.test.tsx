import { act, renderHook, waitFor } from "@testing-library/react";
import type { RefObject } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { PlayerSubtitleInfo } from "../types";
import { useSubtitleTracks } from "./useSubtitleTracks";

// jsdom implements neither addTextTrack nor VTTCue; provide minimal fakes
// that keep the shapes the hook relies on (cues list, add/removeCue,
// cuechange listeners).
class FakeVTTCue {
  constructor(
    public startTime: number,
    public endTime: number,
    public text: string,
  ) {}
}

class FakeTextTrack {
  mode = "hidden";
  cues: FakeVTTCue[] = [];
  activeCues: FakeVTTCue[] = [];
  addEventListener = vi.fn();
  removeEventListener = vi.fn();
  addCue(cue: FakeVTTCue) {
    this.cues.push(cue);
  }
  removeCue(cue: FakeVTTCue) {
    const i = this.cues.indexOf(cue);
    if (i >= 0) this.cues.splice(i, 1);
  }
}

const createdTracks: FakeTextTrack[] = [];

// jsdom media elements always report readyState 0 (nothing ever loads);
// default to HAVE_METADATA so tests exercise the normal "clock is
// trustworthy" path unless a test opts into the unloaded state.
function makeVideoRef(readyState = 1): RefObject<HTMLVideoElement | null> {
  const video = document.createElement("video");
  (video as unknown as { addTextTrack: () => FakeTextTrack }).addTextTrack = () => {
    const track = new FakeTextTrack();
    createdTracks.push(track);
    return track;
  };
  Object.defineProperty(video, "readyState", { value: readyState, configurable: true });
  return { current: video };
}

/** One-shot streamed response yielding the whole VTT body in a single chunk. */
function vttResponse(body: string) {
  const encoder = new TextEncoder();
  let sent = false;
  return {
    ok: true,
    body: {
      getReader: () => ({
        read: async () => {
          if (sent) return { done: true, value: undefined };
          sent = true;
          return { done: false, value: encoder.encode(body) };
        },
      }),
    },
  };
}

const srtTrack: PlayerSubtitleInfo = {
  index: 1,
  language: "eng",
  codec: "subrip",
  label: "English",
  source: "embedded",
  url: "/api/v1/stream/x/subtitles/1?token=abc",
};

const fetchMock = vi.fn();

beforeEach(() => {
  createdTracks.length = 0;
  fetchMock.mockReset();
  vi.stubGlobal("fetch", fetchMock);
  vi.stubGlobal("VTTCue", FakeVTTCue);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

function renderTracks(initial: {
  origin: number;
  durationRef: RefObject<number>;
  anchorRef?: RefObject<number>;
  readyState?: number;
}) {
  const videoRef = makeVideoRef(initial.readyState);
  const defaultAnchor = { current: 0 };
  const hook = renderHook(
    ({ origin, durationRef, anchorRef }) =>
      useSubtitleTracks(
        videoRef,
        [srtTrack],
        1,
        origin,
        0,
        durationRef,
        anchorRef ?? defaultAnchor,
      ),
    { initialProps: initial },
  );
  return { videoRef, ...hook };
}

describe("useSubtitleTracks", () => {
  // The server marks sidecar files itself. A track embedded in the media file
  // arrives unmarked, and the player lays each line out by its own direction.
  it.each([
    {
      name: "written for left-to-right players",
      lines: ["...لأنه كان هنا", "!هيا بنا", "ماذا حدث للتو؟ -", "نعم"],
      mark: "\u200e",
    },
    {
      name: "written in reading order",
      lines: ["لأنه كان هنا...", "- هيا بنا!", "...ماذا حدث.", "نعم"],
      mark: "",
    },
  ])("keeps the punctuation of an Arabic track $name in place", async ({ lines, mark }) => {
    const cues = lines.map((line, i) => `00:0${i}.000 --> 00:0${i}.900\n${line}\n\n`);
    fetchMock.mockResolvedValue(vttResponse(`WEBVTT\n\n${cues.join("")}`));
    const { result } = renderTracks({ origin: 0, durationRef: { current: 7200 } });
    await waitFor(() => expect(createdTracks[0]?.cues).toHaveLength(lines.length));

    const track = createdTracks[0]!;
    track.activeCues = [track.cues[0]!, new FakeVTTCue(0, 1, "Hello.")];
    act(() => track.addEventListener.mock.calls.find(([type]) => type === "cuechange")![1]());

    expect(result.current).toEqual([mark + lines[0], "Hello."]);
  });

  it("corrects a line already on screen once later cues show how the track was written", async () => {
    let send!: (text: string) => void;
    const nextChunk = () =>
      new Promise<ReadableStreamReadResult<Uint8Array>>((resolve) => {
        send = (text) => resolve({ done: false, value: new TextEncoder().encode(text) });
      });
    fetchMock.mockResolvedValue({
      ok: true,
      body: { getReader: () => ({ read: nextChunk, cancel: async () => {} }) },
    });
    const { result } = renderTracks({ origin: 0, durationRef: { current: 7200 } });

    await waitFor(() => expect(send).toBeDefined());
    send("WEBVTT\n\n00:00.000 --> 00:05.000\n...لأنه كان هنا\n\n");
    await waitFor(() => expect(createdTracks[0]?.cues).toHaveLength(1));
    const track = createdTracks[0]!;
    track.activeCues = [track.cues[0]!];
    act(() => track.addEventListener.mock.calls.find(([type]) => type === "cuechange")![1]());
    expect(result.current).toEqual(["...لأنه كان هنا"]);

    send("00:06.000 --> 00:07.000\n!هيا بنا\n\n00:08.000 --> 00:09.000\nماذا حدث للتو؟ -\n\n");
    await waitFor(() => expect(result.current).toEqual(["\u200e...لأنه كان هنا"]));
  });

  it("adds cues rebased by the stream origin", async () => {
    fetchMock.mockResolvedValue(vttResponse("WEBVTT\n\n00:01:40.000 --> 00:01:44.000\nhello\n\n"));

    renderTracks({ origin: 60, durationRef: { current: 7200 } });

    await waitFor(() => expect(createdTracks[0]?.cues).toHaveLength(1));
    const cue = createdTracks[0]!.cues[0]!;
    expect(cue.startTime).toBe(40);
    expect(cue.endTime).toBe(44);
    expect(cue.text).toBe("hello");
  });

  it("shows the characters a cue's references stand for", async () => {
    const line = "<i>\nSalt &amp; Pepper</i>&nbsp;&lt;b&gt; &#39;5 <b 6&#39;\nTom & Jerry";
    fetchMock.mockResolvedValue(vttResponse(`WEBVTT\n\n00:01.000 --> 00:02.000\n${line}\n\n`));
    const { result } = renderTracks({ origin: 0, durationRef: { current: 7200 } });
    await waitFor(() => expect(createdTracks[0]?.cues).toHaveLength(1));

    const track = createdTracks[0]!;
    track.activeCues = [track.cues[0]!];
    act(() => track.addEventListener.mock.calls.find(([type]) => type === "cuechange")![1]());

    expect(result.current).toEqual(["\nSalt & Pepper\u00a0<b> '5 <b 6'\nTom & Jerry"]);
  });

  it("shifts existing cues in place when the stream origin changes, without refetching", async () => {
    fetchMock.mockResolvedValue(vttResponse("WEBVTT\n\n00:01:40.000 --> 00:01:44.000\nhello\n\n"));

    const { rerender } = renderTracks({ origin: 0, durationRef: { current: 7200 } });

    await waitFor(() => expect(createdTracks[0]?.cues).toHaveLength(1));
    expect(createdTracks[0]!.cues[0]!.startTime).toBe(100);
    const fetchCount = fetchMock.mock.calls.length;

    // Copy-mode session restart at a later position: origin jumps forward.
    rerender({ origin: 60, durationRef: { current: 7200 } });

    await waitFor(() => expect(createdTracks[0]!.cues[0]!.startTime).toBe(40));
    expect(createdTracks[0]!.cues[0]!.endTime).toBe(44);
    // Same track, same cues, no extra network round trip.
    expect(createdTracks).toHaveLength(1);
    expect(fetchMock.mock.calls.length).toBe(fetchCount);
  });

  it("resets and refetches on a forward seek past the covered window", async () => {
    fetchMock
      .mockResolvedValueOnce(vttResponse("WEBVTT\n\n00:00:10.000 --> 00:00:12.000\nearly\n\n"))
      .mockResolvedValueOnce(vttResponse("WEBVTT\n\n23:20.000 --> 23:22.000\nlate\n\n"));

    const { videoRef } = renderTracks({ origin: 0, durationRef: { current: 7200 } });

    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(createdTracks[0]?.cues).toHaveLength(1));

    // Jump far past the first window ([0, 600]); the gap in between was
    // never fetched, so coverage must reset around the new position.
    videoRef.current!.currentTime = 1400;
    videoRef.current!.dispatchEvent(new Event("seeked"));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(String(fetchMock.mock.calls[1]![0])).toContain("position=1398");
    // Reset dropped the old window's cues and loaded the new window's.
    await waitFor(() => expect(createdTracks[0]!.cues.map((c) => c.text)).toEqual(["late"]));
  });

  it.each([false, true])(
    "rebuilds loaded cues after stream restart (HLS cleared track: %s)",
    async (hlsCleared) => {
      fetchMock.mockImplementation(() =>
        Promise.resolve(vttResponse("WEBVTT\n\n00:00:10.000 --> 00:00:12.000\nhi\n\n")),
      );

      const videoRef = makeVideoRef(1);
      const anchorRef = { current: 0 };
      const durationRef = { current: 7200 };
      const { rerender } = renderHook(
        ({ generation }) =>
          useSubtitleTracks(
            videoRef,
            [srtTrack],
            1,
            0,
            0,
            durationRef,
            anchorRef,
            undefined,
            null,
            generation,
          ),
        { initialProps: { generation: 0 } },
      );

      await waitFor(() => expect(createdTracks).toHaveLength(1));
      await waitFor(() => expect(createdTracks[0]!.cues).toHaveLength(1));

      // A transcode restart (seek, quality/audio switch, burn-in toggle)
      // reloads the <video> element and can orphan the track; a generation bump
      // must rebuild it against the new stream so the text subtitles still
      // render — carrying the loaded cues and coverage over instead of
      // refetching the window.
      if (hlsCleared) {
        // HLS TimelineController clears every native track before the hook's
        // cleanup runs. Coverage and decoded source cues must survive that.
        createdTracks[0]!.cues = [];
      }
      rerender({ generation: 1 });

      await waitFor(() => expect(createdTracks).toHaveLength(2));
      expect(createdTracks[1]!.cues).toHaveLength(1);
      expect(createdTracks[1]!.cues[0]!.text).toBe("hi");
      expect(fetchMock).toHaveBeenCalledTimes(1);
    },
  );

  it("backs off repeated failures, caps the delay, and resets after recovery", async () => {
    vi.useFakeTimers();
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    fetchMock.mockRejectedValue(new Error("extractor unavailable"));
    const { videoRef, unmount } = renderTracks({ origin: 0, durationRef: { current: 7200 } });
    try {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      let attempts = 1;
      for (const delay of [5000, 10000, 20000, 40000, 60000, 60000]) {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(delay - 1);
          videoRef.current!.dispatchEvent(new Event("timeupdate"));
        });
        expect(fetchMock).toHaveBeenCalledTimes(attempts);
        await act(async () => {
          await vi.advanceTimersByTimeAsync(1);
        });
        expect(fetchMock).toHaveBeenCalledTimes(++attempts);
      }
      fetchMock.mockResolvedValueOnce(
        vttResponse("WEBVTT\n\n00:00:10.000 --> 00:00:12.000\nrecovered\n\n"),
      );
      await act(async () => {
        await vi.advanceTimersByTimeAsync(60000);
      });
      expect(createdTracks[0]!.cues).toHaveLength(1);
      await act(async () => {
        videoRef.current!.currentTime = 580;
        videoRef.current!.dispatchEvent(new Event("timeupdate"));
      });
      const beforeRetry = fetchMock.mock.calls.length;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(5000);
      });
      expect(fetchMock).toHaveBeenCalledTimes(beforeRetry + 1);
    } finally {
      unmount();
      error.mockRestore();
      vi.useRealTimers();
    }
  });

  it("does not treat a failed window as covered when prefetching later", async () => {
    let now = 1_000_000;
    const nowSpy = vi.spyOn(Date, "now").mockImplementation(() => now);
    const errorSpy = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      fetchMock
        .mockResolvedValueOnce(vttResponse("WEBVTT\n\n00:00:10.000 --> 00:00:12.000\nfirst\n\n"))
        .mockRejectedValueOnce(new Error("prefetch died"))
        .mockResolvedValueOnce(vttResponse("WEBVTT\n\n10:05.000 --> 10:07.000\nsecond\n\n"));

      const { videoRef } = renderTracks({ origin: 0, durationRef: { current: 7200 } });
      await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
      await waitFor(() => expect(createdTracks[0]?.cues).toHaveLength(1));

      // Enter the prefetch lead of window [0, 600] — this prefetch fails.
      videoRef.current!.currentTime = 580;
      videoRef.current!.dispatchEvent(new Event("timeupdate"));
      await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));

      // After the backoff the same still-uncovered range is fetched again;
      // before the fix the failed window counted as covered and subtitles
      // silently stopped for its whole span.
      now += 6_000;
      videoRef.current!.dispatchEvent(new Event("timeupdate"));
      await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
      expect(String(fetchMock.mock.calls[2]![0])).toContain("position=595");
      await waitFor(() =>
        expect(createdTracks[0]!.cues.map((c) => c.text)).toEqual(["first", "second"]),
      );
    } finally {
      nowSpy.mockRestore();
      errorSpy.mockRestore();
    }
  });
});

describe("subtitle loading recovery", () => {
  it("aborts a pending window immediately on seek and ignores its late cues", async () => {
    let finishOld!: (value: { done: boolean; value: Uint8Array }) => void;
    fetchMock
      .mockResolvedValueOnce({
        ok: true,
        body: {
          getReader: () => ({
            read: () =>
              new Promise((resolve) => {
                finishOld = resolve;
              }),
          }),
        },
      })
      .mockResolvedValueOnce(vttResponse("WEBVTT\n\n23:20.000 --> 23:22.000\nnew\n\n"));
    const { videoRef } = renderTracks({ origin: 0, durationRef: { current: 7200 } });
    await waitFor(() => expect(finishOld).toBeDefined());
    act(() => {
      videoRef.current!.currentTime = 1400;
      videoRef.current!.dispatchEvent(new Event("seeking"));
    });
    expect(fetchMock.mock.calls[0]![1].signal.aborted).toBe(true);
    await waitFor(() => expect(createdTracks[0]!.cues.map((c) => c.text)).toEqual(["new"]));
    await act(async () => {
      finishOld({
        done: false,
        value: new TextEncoder().encode("WEBVTT\n\n00:00:10.000 --> 00:00:12.000\nold\n\n"),
      });
    });
    expect(createdTracks[0]!.cues.map((c) => c.text)).toEqual(["new"]);
  });
});
