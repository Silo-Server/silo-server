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

it("ends the session when a pause report learns it stayed paused too long", async () => {
  const { video, fire } = loadedVideo();
  mocks.send.mockRejectedValue(
    new PlayerFetchError(410, "Gone", "playback_session_paused_timeout"),
  );
  const onSessionEnded = vi.fn();
  renderHook(() => useWatchProgress("session", { current: video }, undefined, onSessionEnded), {
    wrapper,
  });

  await act(async () => {
    fire("pause");
    await Promise.resolve();
  });
  expect(onSessionEnded).toHaveBeenCalledExactlyOnceWith("paused_timeout");
});

// The server ended a play that made no playback progress: playback_session_ended
// with reason no_progress, which the player names apart from an administrator.
it("ends the session when a report learns the play made no progress", async () => {
  const { video } = loadedVideo();
  mocks.send.mockRejectedValue(
    new PlayerFetchError(
      410,
      "Gone",
      "playback_session_ended",
      '{"type":"https://siloserver.org/docs/api/v2/problems/playback_session_ended","status":410,"reason":"no_progress"}',
    ),
  );
  const onSessionEnded = vi.fn();
  renderHook(() => useWatchProgress("session", { current: video }, undefined, onSessionEnded), {
    wrapper,
  });

  await act(async () => {
    await vi.advanceTimersByTimeAsync(10_000);
  });
  expect(onSessionEnded).toHaveBeenCalledExactlyOnceWith("no_progress");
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

// Leaving flushes progress first; a flush the server refuses because it
// already ended the session must say so, or a minimized player keeps it.
it("ends the session when the leave's flush learns an administrator ended it", async () => {
  const { video } = loadedVideo();
  mocks.send.mockRejectedValue(new PlayerFetchError(410, "Gone", "playback_session_ended"));
  const onSessionEnded = vi.fn();
  const { result } = renderHook(
    () => useWatchProgress("session", { current: video }, undefined, onSessionEnded),
    { wrapper },
  );

  await act(async () => {
    await result.current().catch(() => {});
  });
  expect(onSessionEnded).toHaveBeenCalledExactlyOnceWith("ended");
});
