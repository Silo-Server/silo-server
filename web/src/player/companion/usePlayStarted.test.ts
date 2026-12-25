import { act, renderHook } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { usePlayStarted } from "./usePlayStarted";

describe("usePlayStarted", () => {
  // The server counts a sample as the start of play only when the video is playing.
  it("takes an accepted report of play for the start of play", () => {
    const { result } = renderHook(() => usePlayStarted("session-1"));
    expect(result.current.playStarted, "before any report").toBe(false);

    act(() =>
      result.current.onReportAccepted({
        sessionId: "session-1",
        position: 3,
        isPaused: false,
        pauseId: 0,
      }),
    );

    expect(result.current.playStarted, "after an accepted report of play").toBe(true);
  });

  it("does not take an accepted report of a pause for the start of play", () => {
    const { result } = renderHook(() => usePlayStarted("session-1"));

    act(() =>
      result.current.onReportAccepted({
        sessionId: "session-1",
        position: 3,
        isPaused: true,
        pauseId: 1,
      }),
    );

    expect(result.current.playStarted, "after an accepted report of a pause").toBe(false);
  });

  // A restarted playback is a new attempt: it starts again from its own first report.
  it("does not carry the start of play over to another session", () => {
    const { result, rerender } = renderHook(({ sessionId }) => usePlayStarted(sessionId), {
      initialProps: { sessionId: "session-1" },
    });
    act(() =>
      result.current.onReportAccepted({
        sessionId: "session-1",
        position: 3,
        isPaused: false,
        pauseId: 0,
      }),
    );

    rerender({ sessionId: "session-2" });

    expect(result.current.playStarted, "for a session with no report of its own").toBe(false);
  });

  // "So far" asks for the point of the pause, so it waits for the pause's own report.
  it("tells a receipt's pause from the pause that began after it", () => {
    const { result } = renderHook(() => usePlayStarted("session-1"));
    expect(result.current.pauseReceipt, "before any report").toBeNull();
    expect(result.current.pauseId, "before any pause").toBe(0);

    act(() => result.current.onPauseBegan(1));
    act(() =>
      result.current.onReportAccepted({
        sessionId: "session-1",
        position: 1213,
        isPaused: true,
        pauseId: 1,
      }),
    );
    // The viewer plays on and pauses again before the server answers anything more.
    act(() => result.current.onPauseBegan(2));

    expect(result.current.pauseId, "the pause that began last").toBe(2);
    expect(result.current.pauseReceipt, "the receipt of the first pause").toEqual({
      pauseId: 1,
      position: 1213,
    });
  });

  it("takes the receipt back once an accepted report of play follows", () => {
    const { result } = renderHook(() => usePlayStarted("session-1"));
    act(() =>
      result.current.onReportAccepted({
        sessionId: "session-1",
        position: 1213,
        isPaused: true,
        pauseId: 1,
      }),
    );

    act(() =>
      result.current.onReportAccepted({
        sessionId: "session-1",
        position: 1213,
        isPaused: false,
        pauseId: 0,
      }),
    );

    expect(result.current.pauseReceipt, "the receipt after a report of play").toBeNull();
  });

  it("gives no receipt for a pause reported by another session", () => {
    const { result, rerender } = renderHook(({ sessionId }) => usePlayStarted(sessionId), {
      initialProps: { sessionId: "session-1" },
    });
    act(() =>
      result.current.onReportAccepted({
        sessionId: "session-1",
        position: 1213,
        isPaused: true,
        pauseId: 1,
      }),
    );

    rerender({ sessionId: "session-2" });

    expect(result.current.pauseReceipt, "the receipt of an earlier session").toBeNull();
  });
});
