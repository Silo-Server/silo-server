// @vitest-environment jsdom

import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";

import type { IntroSkipMode } from "../types";
import { useIntroSkipPrompt } from "./useIntroSkipPrompt";

type SeekHandler = (seconds: number) => boolean | Promise<boolean>;

interface Props {
  mode: IntroSkipMode;
  currentTime: number;
  playing: boolean;
  enabled: boolean;
  controlsVisible?: boolean;
  covered?: boolean;
  holdAutoSkipFor?: number;
}

describe("useIntroSkipPrompt", () => {
  const intro = { start: 10, end: 20 };
  let onSeek: Mock<SeekHandler>;

  beforeEach(() => {
    vi.useFakeTimers();
    // The default player accepts every seek; the refusal cases opt out.
    onSeek = vi.fn<SeekHandler>(() => true);
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  function renderPrompt(initial: Partial<Props> = {}) {
    const props: Props = {
      mode: "ask",
      currentTime: 0,
      playing: true,
      enabled: true,
      ...initial,
    };
    return renderHook(
      (current: Props) =>
        useIntroSkipPrompt({
          ...current,
          controlsVisible: current.controlsVisible ?? false,
          holdAutoSkipFor: current.holdAutoSkipFor,
          intro,
          introKey: "session:file:intro",
          onSeek,
          onAutoSkip: onSeek,
        }),
      { initialProps: props },
    );
  }

  it("skips immediately in always mode and makes the pill an undo", () => {
    const { result, rerender } = renderPrompt({ mode: "always" });

    rerender({ mode: "always", currentTime: 12, playing: true, enabled: true });
    expect(onSeek).toHaveBeenCalledWith(20);
    expect(result.current.prompt?.label).toBe("Watch Intro");
    expect(result.current.prompt?.caption).toBe("Intro skipped");

    act(() => expect(result.current.select()).toBe(true));
    expect(onSeek).toHaveBeenLastCalledWith(10);

    rerender({ mode: "always", currentTime: 21, playing: true, enabled: true });
    rerender({ mode: "always", currentTime: 12, playing: true, enabled: true });
    expect(onSeek).toHaveBeenCalledTimes(2);
    expect(result.current.prompt).toBeNull();
  });

  it("does not skip the intro a jump's line is in, though playback runs into it", () => {
    // The jump started at 8 s for a line at 10.5 s: playback enters the intro
    // and stays in it.
    const { result, rerender } = renderPrompt({ mode: "always", holdAutoSkipFor: 10.5 });
    rerender({
      mode: "always",
      currentTime: 11,
      playing: true,
      enabled: true,
      holdAutoSkipFor: 10.5,
    });

    expect(onSeek).not.toHaveBeenCalled();
    expect(result.current.prompt).toBeNull();
  });

  it("still skips an intro that a jump's line is not in", () => {
    const { rerender } = renderPrompt({ mode: "always", holdAutoSkipFor: 40 });
    rerender({
      mode: "always",
      currentTime: 12,
      playing: true,
      enabled: true,
      holdAutoSkipFor: 40,
    });

    expect(onSeek).toHaveBeenCalledExactlyOnceWith(20);
  });

  it("does not skip again when the stream reloads before the undo expires", async () => {
    // A reanchor replan answers asynchronously, once the new plan is adopted.
    let landReanchor: ((accepted: boolean) => void) | null = null;
    onSeek.mockImplementation(
      () =>
        new Promise<boolean>((resolve) => {
          landReanchor = resolve;
        }),
    );
    const { result, rerender } = renderPrompt({ mode: "always" });
    rerender({ mode: "always", currentTime: 12, playing: true, enabled: true });
    expect(onSeek).toHaveBeenCalledTimes(1);
    expect(result.current.prompt?.label).toBe("Watch Intro");

    // The reload disables the prompt before the replan reports back, then
    // lands a little before the intro end.
    rerender({ mode: "always", currentTime: 20, playing: false, enabled: false });
    expect(result.current.prompt).toBeNull();
    await act(async () => landReanchor?.(true));
    rerender({ mode: "always", currentTime: 18, playing: true, enabled: true });
    rerender({ mode: "always", currentTime: 19, playing: true, enabled: true });

    expect(onSeek).toHaveBeenCalledTimes(1);
    expect(result.current.prompt).toBeNull();
  });

  // A reanchor moves the position to the range's end before its replan answers.
  // A room seek leaves it inside, where the clock can run out first. Either way
  // the prompt has gone when the skip is accepted.
  it.each([
    ["playback has left the range", 20],
    ["the prompt has timed out", 12],
  ])("does not offer a skipped range again when its seek lands after %s", async (_, pendingAt) => {
    let landReanchor: ((accepted: boolean) => void) | null = null;
    onSeek.mockImplementation(
      () =>
        new Promise<boolean>((resolve) => {
          landReanchor = resolve;
        }),
    );
    const { result, rerender } = renderPrompt();
    rerender({ mode: "ask", currentTime: 12, playing: true, enabled: true });
    act(() => expect(result.current.select()).toBe(true));
    rerender({ mode: "ask", currentTime: pendingAt, playing: true, enabled: true });
    act(() => vi.advanceTimersByTime(10_000));
    await act(async () => landReanchor?.(true));

    rerender({
      mode: "ask",
      currentTime: 12,
      playing: true,
      enabled: true,
      controlsVisible: true,
    });
    expect(result.current.prompt).toBeNull();
  });

  it("holds the clock at once while another pill covers the prompt", () => {
    const { result, rerender } = renderPrompt();
    rerender({ mode: "ask", currentTime: 12, playing: true, enabled: true });
    act(() => vi.advanceTimersByTime(9_000));
    rerender({ mode: "ask", currentTime: 12, playing: false, covered: true, enabled: true });
    act(() => vi.advanceTimersByTime(1_200));
    rerender({ mode: "ask", currentTime: 12, playing: true, enabled: true });

    act(() => vi.advanceTimersByTime(999));
    expect(result.current.prompt).not.toBeNull();
  });

  // A prompt with less left than the grace window used to expire mid-pause,
  // because the countdown stayed armed while the picture was frozen.
  it("keeps a prompt with less than the grace window left alive across a pause", () => {
    const { result, rerender } = renderPrompt();
    rerender({ mode: "ask", currentTime: 12, playing: true, enabled: true });

    act(() => vi.advanceTimersByTime(9_000));
    rerender({ mode: "ask", currentTime: 12, playing: false, enabled: true });
    act(() => vi.advanceTimersByTime(10_000));

    expect(result.current.prompt?.label).toBe("Skip Intro");
    expect(result.current.prompt?.timer?.remainingMs).toBe(1_000);

    rerender({ mode: "ask", currentTime: 12, playing: true, enabled: true });
    act(() => vi.advanceTimersByTime(999));
    expect(result.current.prompt).not.toBeNull();
    act(() => vi.advanceTimersByTime(1));
    expect(result.current.prompt).toBeNull();
  });
});
