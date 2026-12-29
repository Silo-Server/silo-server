// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { describe, expect, it } from "vitest";

import { fakeTrack, fakeTracks } from "./liveCaptions.test-support";
import { CaptionWishContext, useCaptionWish, useLiveCaptions } from "./useLiveCaptions";

function open(tracks: ReturnType<typeof fakeTracks>, native = false) {
  const videoRef = { current: { textTracks: tracks } as unknown as HTMLVideoElement };
  const nativeHls = { current: native };
  return renderHook(() => useLiveCaptions(videoRef, nativeHls, true));
}
const texts = (result: { current: ReturnType<typeof useLiveCaptions> }) =>
  result.current.screen.rows.map((row) => row.text);

describe("a live channel's captions", () => {
  it("are there when the stream has a caption track, which can come after the picture", () => {
    const tracks = fakeTracks();
    const { result } = open(tracks);
    expect(result.current.available).toBe(false);
    act(() => tracks.add(fakeTrack("metadata")));
    expect(result.current.available).toBe(false);
    act(() => tracks.add(fakeTrack()));
    expect(result.current.available).toBe(true);
    expect(result.current.on).toBe(false);
  });

  it("are drawn by the page: the browser's own drawing stays off, on or not", () => {
    const track = fakeTrack();
    const { result } = open(fakeTracks(track));
    act(() => track.show(["HIDDEN WHILE OFF.", 15]));
    // Off: nothing to draw, and the browser draws nothing either.
    expect(texts(result)).toEqual([]);
    expect(track.mode).toBe("hidden");

    act(() => result.current.toggle());
    expect(result.current.on).toBe(true);
    // The track is not "showing": the browser would draw it in its own look, over the page's.
    expect(track.mode).toBe("hidden");
    expect(texts(result)).toEqual(["HIDDEN WHILE OFF."]);
  });

  it("follow the cues as they change, roll-up rows in the order they are read", () => {
    const track = fakeTrack();
    const { result } = open(fakeTracks(track));
    act(() => result.current.toggle());
    act(() => track.show([">> GOOD EVENING.", 15]));
    expect(texts(result)).toEqual([">> GOOD EVENING."]);
    // The line rolls up and a new one comes in under it; the library lists the lower rows foot first.
    act(() => track.show(["THE FERRY IS LATE AGAIN.", 15], [">> GOOD EVENING.", 14]));
    expect(texts(result)).toEqual([">> GOOD EVENING.", "THE FERRY IS LATE AGAIN."]);
    act(() => track.show());
    expect(texts(result)).toEqual([]);
  });

  it("draw nothing once turned off, and stop listening when the player goes", () => {
    const track = fakeTrack();
    const { result, unmount } = open(fakeTracks(track));
    act(() => result.current.toggle());
    act(() => track.show(["ON SCREEN.", 15]));
    act(() => result.current.toggle());
    expect(texts(result)).toEqual([]);
    expect(track.mode).toBe("hidden");
    unmount();
    expect(track.listeners).toBe(0);
  });

  it("take the first caption track, and keep any other from being drawn", () => {
    const first = fakeTrack();
    const second = fakeTrack("subtitles");
    second.mode = "showing";
    const { result } = open(fakeTracks(first, second));
    act(() => result.current.toggle());
    act(() => second.show(["FROM THE SECOND.", 15]));
    act(() => first.show(["FROM THE FIRST.", 15]));
    expect(texts(result)).toEqual(["FROM THE FIRST."]);
    expect(second.mode).toBe("hidden");
  });

  it("stay on in the player that takes over, on the track of the same name", () => {
    // The page around the players, which stays as they come and go.
    const { result: page } = renderHook(() => useCaptionWish());
    const player = (tracks: ReturnType<typeof fakeTracks>, offered = true) => {
      const videoRef = { current: { textTracks: tracks } as unknown as HTMLVideoElement };
      return renderHook(() => useLiveCaptions(videoRef, { current: false }, offered), {
        wrapper: ({ children }: { children: ReactNode }) =>
          createElement(CaptionWishContext.Provider, { value: page.current }, children),
      });
    };
    const spanish = fakeTrack("captions", "Spanish");
    const before = player(fakeTracks(fakeTrack("captions", "English"), spanish));
    act(() => before.result.current.select(spanish as unknown as TextTrack));
    before.unmount();

    const first = fakeTrack("captions", "English");
    const tracks = fakeTracks(first);
    const after = player(tracks);
    // Until a track of that name is there, the first one.
    expect(after.result.current.selected).toBe(first);
    const same = fakeTrack("captions", "Spanish");
    act(() => tracks.add(same));
    expect(after.result.current.selected).toBe(same);
    after.unmount();

    // A stream that says it has no captions draws none: there is no button to turn them off.
    expect(player(fakeTracks(fakeTrack()), false).result.current.on).toBe(false);
  });

  it("are left to the browser where it plays the stream itself", () => {
    const track = fakeTrack();
    const { result } = open(fakeTracks(track), true);
    act(() => track.show(["THE BROWSER'S TO DRAW.", 15]));
    act(() => result.current.toggle());
    expect(track.mode).toBe("showing");
    expect(texts(result)).toEqual([]);
    act(() => result.current.toggle());
    expect(track.mode).toBe("hidden");
  });
});
