import { act, cleanup, renderHook } from "@testing-library/react";
import { createElement } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
import { PlayerFetchError } from "../player-fetch";
import { useWatchProgress } from "./useWatchProgress";

const mocks = vi.hoisted(() => ({ send: vi.fn() }));
vi.mock("../session-mutations", () => ({
  sendSessionProgress: mocks.send,
  observeSessionProgress: () => () => {},
  captureSessionProgress: () => {},
}));

const config: PlayerConfig = {
  apiBaseUrl: "https://silo.example.test/api/v1",
  getAccessToken: () => "token",
  getProfileId: () => "profile",
  getDeviceHeaders: () => ({}),
};
const wrapper = ({ children }: { children: React.ReactNode }) =>
  createElement(PlayerConfigProvider, { config, children });

// A video element with metadata loaded, at 42 s, whose pause state the test sets.
function loadedVideo() {
  const video = document.createElement("video");
  let paused = false;
  Object.defineProperty(video, "readyState", { value: HTMLMediaElement.HAVE_METADATA });
  Object.defineProperty(video, "currentTime", { value: 42 });
  Object.defineProperty(video, "paused", { get: () => paused });
  const fire = (event: "play" | "pause") => {
    paused = event === "pause";
    video.dispatchEvent(new Event(event));
  };
  return { video, fire };
}

const sentPauseStates = () =>
  mocks.send.mock.calls.map(([, , sample]) => (sample as { is_paused: boolean }).is_paused);

beforeEach(() => {
  vi.useFakeTimers();
  mocks.send.mockReset();
  mocks.send.mockResolvedValue(undefined);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

// The server's paused timeout must hear of a resume when it happens, not up
// to a report interval later.
it("reports a pause and a resume at once, once each, and keeps the interval", async () => {
  const { video, fire } = loadedVideo();
  renderHook(() => useWatchProgress("session", { current: video }), { wrapper });

  act(() => fire("pause"));
  expect(sentPauseStates()).toEqual([true]);
  act(() => fire("play"));
  expect(sentPauseStates()).toEqual([true, false]);

  await act(async () => {
    await vi.advanceTimersByTimeAsync(10_000);
  });
  expect(sentPauseStates()).toEqual([true, false, false]);
});

// A session that expired while the player could not reach the server answers
// 404 once sign-in is renewed. The player starts over instead of reporting
// into the dead session forever (#5570); it does not leave.
it("asks for a new session when a report learns the server no longer has it", async () => {
  const { video } = loadedVideo();
  mocks.send.mockRejectedValue(
    new PlayerFetchError(
      404,
      "Not found",
      undefined,
      '{"type":"https://siloserver.org/docs/api/v2/problems/not_found","status":404}',
    ),
  );
  const onSessionEnded = vi.fn();
  const onSessionLost = vi.fn();
  renderHook(
    () => useWatchProgress("session", { current: video }, undefined, onSessionEnded, onSessionLost),
    { wrapper },
  );

  await act(async () => {
    await vi.advanceTimersByTimeAsync(10_000);
  });
  expect(onSessionLost).toHaveBeenCalledExactlyOnceWith("session");
  expect(onSessionEnded).not.toHaveBeenCalled();
});

// A recap request names the playback attempt, and the server refuses it until
// it holds a sample for that attempt. The player learns the sample is held only
// when the report that carried it is accepted, not when it is sent.
it("tells the player a report was accepted only once the server has accepted it", async () => {
  const { video, fire } = loadedVideo();
  let accept: () => void = () => {};
  mocks.send.mockReturnValue(
    new Promise<void>((resolve) => {
      accept = resolve;
    }),
  );
  const accepted = vi.fn();
  renderHook(
    () =>
      useWatchProgress("session", { current: video }, undefined, undefined, undefined, accepted),
    { wrapper },
  );

  act(() => fire("play"));
  expect(mocks.send).toHaveBeenCalledTimes(1);
  expect(accepted.mock.calls, "while the report is still in flight").toEqual([]);

  await act(async () => {
    accept();
    await Promise.resolve();
  });
  expect(accepted.mock.calls, "once the server has accepted the report").toEqual([
    [{ sessionId: "session", position: 42, isPaused: false, pauseId: 0 }],
  ]);
});

// "So far" asks for the point of a pause once the server accepted the report of
// that pause. A quick pause, play and pause can have the first report accepted
// after the second pause began, so each pause is numbered when it begins, before
// its report is sent, and the report keeps the number.
it("numbers each pause when it begins, and its report keeps that number when it is accepted late", async () => {
  const { video, fire } = loadedVideo();
  const accepts: (() => void)[] = [];
  mocks.send.mockImplementation(
    () =>
      new Promise<void>((resolve) => {
        accepts.push(resolve);
      }),
  );
  const accepted = vi.fn();
  const began = vi.fn();
  renderHook(
    () =>
      useWatchProgress(
        "session",
        { current: video },
        undefined,
        undefined,
        undefined,
        accepted,
        began,
      ),
    { wrapper },
  );

  act(() => fire("pause"));
  act(() => fire("play"));
  act(() => fire("pause"));
  expect(began.mock.calls, "the pauses numbered before any report was accepted").toEqual([
    [1],
    [2],
  ]);
  await act(async () => {
    accepts.forEach((accept) => accept());
    await Promise.resolve();
  });

  expect(
    accepted.mock.calls.map(([report]) => [report.isPaused, report.pauseId]),
    "the pause number each report kept",
  ).toEqual([
    [true, 1],
    [false, 0],
    [true, 2],
  ]);
});

// Leaving flushes progress first; a flush the server refuses because it
// already ended the session must say so, or a minimized player keeps it.
it.each([
  ["an administrator ended it", "playback_session_ended", "ended"],
  ["it stayed paused too long", "playback_session_paused_timeout", "paused_timeout"],
])("ends the session when the leave's flush learns %s", async (_name, code, reason) => {
  const { video } = loadedVideo();
  mocks.send.mockRejectedValue(new PlayerFetchError(410, "Gone", code));
  const onSessionEnded = vi.fn();
  const { result } = renderHook(
    () => useWatchProgress("session", { current: video }, undefined, onSessionEnded),
    { wrapper },
  );

  await act(async () => {
    await result.current.flushProgress().catch(() => {});
  });
  expect(onSessionEnded).toHaveBeenCalledExactlyOnceWith(reason);
});

// Ask reports the position before it asks, and the server refuses a playhead
// ahead of the last report it accepted. A video that is playing must not be
// reported as paused for that.
it("reports the live position on demand without pausing", async () => {
  const { video } = loadedVideo();
  const { result } = renderHook(() => useWatchProgress("session", { current: video }), { wrapper });

  const report = await act(() => result.current.reportCurrentProgress());

  expect(sentPauseStates(), "the report on demand says the video is playing").toEqual([false]);
  expect(report).toEqual({ sessionId: "session", position: 42, isPaused: false, pauseId: 0 });
});

it("still sends the cleanup report after a report on demand", async () => {
  const { video } = loadedVideo();
  const { result, unmount } = renderHook(() => useWatchProgress("session", { current: video }), {
    wrapper,
  });

  await act(() => result.current.reportCurrentProgress());
  unmount();

  expect(sentPauseStates(), "the report on demand, then the cleanup report").toEqual([false, true]);
});
