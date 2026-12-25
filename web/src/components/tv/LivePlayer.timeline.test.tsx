// @vitest-environment jsdom
import { cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { hls, playerWith, resetPlayerFakes, show, stream, tick } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

beforeEach(async () => {
  resetPlayerFakes();
  vi.mocked((await import("sonner")).toast).mockClear();
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const SKIP = { back: 10, forward: 30 };
/** The timeline, laid out 1000 px wide from the left of the page. */
function bar() {
  const slider = screen.getByRole("slider", { name: "Rewind" });
  slider.getBoundingClientRect = () =>
    ({ left: 0, width: 1000, top: 0, height: 44, right: 1000, bottom: 44 }) as DOMRect;
  return slider;
}
/** A press and release at `x` of 1000. */
function press(x: number) {
  const slider = bar();
  fireEvent.pointerDown(slider, { button: 0, clientX: x });
  fireEvent.pointerUp(slider, { button: 0, clientX: x });
}
const thumb = () => screen.getByTestId("live-timeline-thumb").style.left;
const liveButton = () => screen.getByTestId("live-button");
const behindLabel = () => screen.getByTestId("live-behind");
const atLive = () => liveButton().getAttribute("aria-disabled") === "true";

async function playing(over: Parameters<typeof show>[0] = {}) {
  vi.useFakeTimers();
  const view = show({ skipSeconds: SKIP, ...over });
  await tick(10);
  return view;
}

describe("the live player's timeline at live", () => {
  it("keeps the thumb at the end while the viewer follows live, as the playlist grows and the picture drifts", async () => {
    const { video } = await playing();
    const seen = new Set<string>();
    // A segment every 2 s; the picture is nudged, so it drifts between 4 and 11 s from the end.
    for (let round = 0; round < 40; round++) {
      const drift = 4 + (round % 15) * 0.5;
      stream(video, 300 + round * 2, 600 + round * 2, 600 + round * 2 - drift);
      await tick(500);
      seen.add(thumb());
      stream(video, 300 + round * 2, 600 + round * 2, 601.5 + round * 2 - drift);
      await tick(1500);
      seen.add(thumb());
    }
    expect([...seen]).toEqual(["100%"]);
    expect(bar()).toHaveAttribute("aria-valuetext", "At live");
    expect(bar()).toHaveAttribute("aria-valuenow", "0");
    expect(atLive()).toBe(true);
    expect(liveButton()).toHaveTextContent("Live");
    expect(behindLabel()).toHaveClass("invisible");
  });

  it("is at the end before the playlist is in, and after the stream is set up anew", async () => {
    const { video } = await playing();
    expect(thumb()).toBe("100%");
    stream(video, 300, 600, 594);
    await tick();
    hls.instances.at(-1)!.emit("error", {
      fatal: false,
      type: "networkError",
      details: "levelLoadError",
      response: { code: 410, text: "Gone" },
    });
    await tick();
    expect(thumb()).toBe("100%");
    // The new stream's timeline starts over.
    stream(video, 0, 4, 1);
    await tick();
    expect(thumb()).toBe("100%");
    expect(atLive()).toBe(true);
  });

  it("does nothing on a forward skip at live, and never moves a viewer who is ahead of the live point back", async () => {
    const { video } = await playing();
    // A first viewer plays within a segment or two of the end.
    stream(video, 590, 600, 598.5);
    await tick();
    fireEvent.keyDown(document.body, { key: "ArrowRight" });
    fireEvent.click(liveButton());
    fireEvent.keyDown(document.body, { key: "l" });
    expect(video.currentTime).toBe(598.5);
    expect(screen.getByRole("button", { name: "Forward 30 seconds" })).toHaveAttribute(
      "aria-disabled",
      "true",
    );
    expect(bar()).toHaveAttribute("aria-valuetext", "At live");
  });
});

describe("the live player's timeline behind live", () => {
  it("holds one distance behind live while the picture plays and the playlist grows in steps", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    press(500);
    const start = video.currentTime;
    // Half of a 294 s window.
    expect(start).toBeGreaterThan(445);
    expect(start).toBeLessThan(449);
    const labels = new Set<string>();
    const thumbs = new Set<string>();
    for (let round = 1; round <= 30; round++) {
      // The playlist is read a moment after each segment; the picture moves on every instant.
      stream(video, 300 + round * 2, 600 + round * 2, start + round * 2);
      await tick(500);
      labels.add(behindLabel().textContent ?? "");
      thumbs.add(thumb());
      video.currentTime = start + round * 2 + 1.5;
      await tick(1500);
      labels.add(behindLabel().textContent ?? "");
      thumbs.add(thumb());
    }
    expect(labels.size).toBe(1);
    expect([...labels][0]).toMatch(/^−2:2\d$/);
    expect(thumbs.size).toBe(1);
    expect(atLive()).toBe(false);
    expect(liveButton()).toHaveTextContent("Go to live");
  });

  it("returns to live with one press of the button, of L or of End, and follows live again", async () => {
    for (const back of [
      () => fireEvent.click(liveButton()),
      () => fireEvent.keyDown(document.body, { key: "L" }),
      () => fireEvent.keyDown(document.body, { key: "End" }),
      () => fireEvent.keyDown(bar(), { key: "End" }),
    ]) {
      const { video } = await playing();
      stream(video, 300, 600, 594);
      await tick();
      fireEvent.keyDown(document.body, { key: "ArrowLeft" });
      fireEvent.keyDown(document.body, { key: "ArrowLeft" });
      expect(video.currentTime).toBe(574);
      expect(atLive()).toBe(false);
      back();
      // Live is a few seconds before the playlist's end, so the player has something to play.
      expect(video.currentTime).toBe(594);
      expect(atLive()).toBe(true);
      expect(thumb()).toBe("100%");
      cleanup();
      vi.useRealTimers();
    }
  });

  it("starts a paused picture when the viewer goes to live", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    fireEvent.pause(video);
    Object.defineProperty(video, "paused", { configurable: true, value: true });
    expect(atLive()).toBe(false);
    const play = vi.mocked(HTMLMediaElement.prototype.play);
    play.mockClear();
    fireEvent.click(liveButton());
    expect(play).toHaveBeenCalled();
  });

  it("rewinds inside the playlist and the window only: the bar's far end is a second that exists", async () => {
    const { video } = await playing({ windowSeconds: 120 });
    // The playlist holds 100 s to 600 s; the session may rewind 120 s.
    stream(video, 100, 600, 594);
    await tick();
    // From the live point (594) back to the window's start (480).
    expect(bar()).toHaveAttribute("aria-valuemin", "-114");
    fireEvent.keyDown(bar(), { key: "Home" });
    expect(video.currentTime).toBe(480);
    expect(screen.getByRole("button", { name: "Back 10 seconds" })).toHaveAttribute(
      "aria-disabled",
      "true",
    );
    fireEvent.click(screen.getByRole("button", { name: "Back 10 seconds" }));
    expect(video.currentTime).toBe(480);
    press(1000);
    expect(video.currentTime).toBe(594);
    fireEvent.click(screen.getByRole("button", { name: "Back 10 seconds" }));
    expect(video.currentTime).toBe(584);

    // A full window: the playlist's first segment is about to go, so the far end stays inside it.
    stream(video, 540, 660, 654);
    await tick();
    press(0);
    expect(video.currentTime).toBe(542);
  });

  it("reaches only what the channel holds while its playlist is still filling: the rest of the bar is dim", async () => {
    const { video } = await playing({ windowSeconds: 1800 });
    stream(video, 0, 40, 34);
    await tick();
    // 32 s of a 1794 s bar can be reached.
    const lit = screen.getByTestId("live-timeline-available").style.left;
    expect(Number.parseFloat(lit)).toBeGreaterThan(98);
    press(200);
    expect(video.currentTime).toBe(2);
    expect(bar().getAttribute("aria-valuetext")).toMatch(/3\d seconds behind live/);
  });

  it("skips by the profile's steps: back while there is window, forward only behind live, and never past live", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    const forward = screen.getByRole("button", { name: "Forward 30 seconds" });
    const back = screen.getByRole("button", { name: "Back 10 seconds" });
    expect(forward).toHaveAttribute("aria-disabled", "true");
    expect(back).toHaveAttribute("aria-disabled", "false");
    for (let i = 0; i < 6; i++) fireEvent.click(back);
    expect(video.currentTime).toBe(534);
    expect(forward).toHaveAttribute("aria-disabled", "false");
    fireEvent.click(forward);
    expect(video.currentTime).toBe(564);
    expect(atLive()).toBe(false);
    // 30 s on from here would pass live: it lands on live.
    fireEvent.keyDown(document.body, { key: "ArrowRight" });
    expect(video.currentTime).toBe(594);
    expect(atLive()).toBe(true);
    expect(forward).toHaveAttribute("aria-disabled", "true");
  });

  it("says how far behind in words, and shows it as a clock", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    for (let i = 0; i < 4; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    expect(bar()).toHaveAttribute(
      "aria-valuetext",
      expect.stringMatching(/^4[01] seconds behind live$/),
    );
    expect(behindLabel().textContent).toMatch(/^−0:4[01]$/);
    for (let i = 0; i < 5; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    expect(bar()).toHaveAttribute("aria-valuetext", "2 minutes behind live");
    expect(behindLabel().textContent).toMatch(/^−1:3[01]$/);
  });

  it("shows the time under the pointer, and moves the picture once, where a drag ends", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    const slider = bar();
    fireEvent.pointerMove(slider, { clientX: 500 });
    expect(screen.getByText("−2:27")).toBeVisible();
    fireEvent.pointerDown(slider, { button: 0, clientX: 500 });
    fireEvent.pointerMove(slider, { clientX: 750 });
    expect(video.currentTime).toBe(594);
    expect(thumb()).toBe("75%");
    fireEvent.pointerMove(slider, { clientX: 999 });
    expect(slider).toHaveAttribute("aria-valuetext", "At live");
    fireEvent.pointerMove(slider, { clientX: 750 });
    fireEvent.pointerUp(slider, { button: 0, clientX: 750 });
    expect(video.currentTime).toBeGreaterThan(519);
    expect(video.currentTime).toBeLessThan(523);
    fireEvent.pointerLeave(slider);
    expect(screen.queryByText(/^−1:1\d$/, { selector: ".hud-preview" })).toBeNull();
  });
});

describe("pausing a live channel", () => {
  it("is at live again after a pause of a few seconds", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    fireEvent.pause(video);
    expect(atLive()).toBe(false);
    await tick(4_000);
    stream(video, 304, 604);
    fireEvent.play(video);
    expect(video.currentTime).toBe(594);
    expect(atLive()).toBe(true);
    expect(thumb()).toBe("100%");
  });

  it("stays behind by the time it was paused, and the thumb moves back as the pause goes on", async () => {
    const { toast } = await import("sonner");
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    fireEvent.pause(video);
    const before = Number.parseFloat(thumb());
    for (let second = 2; second <= 120; second += 2) {
      stream(video, 300 + second, 600 + second);
      await tick(2_000);
    }
    expect(Number.parseFloat(thumb())).toBeLessThan(before - 30);
    expect(behindLabel().textContent).toMatch(/^−2:0\d$/);
    fireEvent.play(video);
    expect(video.currentTime).toBe(594);
    expect(atLive()).toBe(false);
    expect(toast).not.toHaveBeenCalled();
  });

  it("seeks while paused without starting the picture", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    fireEvent.pause(video);
    const play = vi.mocked(HTMLMediaElement.prototype.play);
    play.mockClear();
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    press(500);
    expect(video.currentTime).toBeLessThan(450);
    expect(play).not.toHaveBeenCalled();
  });

  it("has no rewind with a window of zero: a full bar that is no control, and a pause picks up at live", async () => {
    const { toast } = await import("sonner");
    const { video, onPausedChange } = await playing({ windowSeconds: 0 });
    stream(video, 560, 600, 596);
    await tick();
    expect(screen.queryByRole("slider", { name: "Rewind" })).toBeNull();
    expect(screen.getByTestId("live-timeline-fixed")).toBeInTheDocument();
    for (const name of ["Back 10 seconds", "Forward 30 seconds"])
      expect(screen.getByRole("button", { name })).toHaveAttribute("aria-disabled", "true");
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    expect(video.currentTime).toBe(596);

    fireEvent.pause(video);
    expect(onPausedChange).toHaveBeenLastCalledWith(true);
    stream(video, 600, 640);
    fireEvent.play(video);
    expect(onPausedChange).toHaveBeenLastCalledWith(false);
    expect(video.currentTime).toBe(634);
    expect(toast).toHaveBeenCalledWith("This channel has no rewind, so it picks up at live.");
    expect(atLive()).toBe(true);
  });

  it("shows a full bar for a window too short to drag", async () => {
    const { video } = await playing({ windowSeconds: 24 });
    stream(video, 560, 600, 596);
    await tick();
    expect(screen.queryByRole("slider", { name: "Rewind" })).toBeNull();
    expect(screen.getByTestId("live-timeline-fixed")).toBeInTheDocument();
  });

  it("resumes at the earliest second the playlist still has after a pause longer than the window, and says so", async () => {
    const { toast } = await import("sonner");
    const { video } = await playing({ windowSeconds: 60 });
    stream(video, 540, 600, 596);
    await tick();
    fireEvent.pause(video);
    await tick(90_000);
    stream(video, 630, 690);
    fireEvent.play(video);
    // Not second 1 of the stream, which is long gone: the playlist's own start, a segment in.
    expect(video.currentTime).toBe(632);
    expect(toast).toHaveBeenCalledWith(
      expect.stringContaining("paused for longer than this channel keeps"),
    );
    expect(atLive()).toBe(false);
  });
});

describe("a picture behind live that the channel stops holding", () => {
  it("recovers when the picture stops but the playlist keeps forcing it forward", async () => {
    const { video, onFailed } = await playing({ windowSeconds: 60 });
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.playing(video);
    stream(video, 540, 600, 594);
    await tick();
    fireEvent.keyDown(bar(), { key: "Home" });
    for (let step = 2; step <= 60; step += 2) {
      stream(video, 540 + step, 600 + step);
      await tick(2_000);
    }
    expect(onFailed).toHaveBeenCalledTimes(1);
  });

  it("resets recovery after a minute of playback, excluding seeks", async () => {
    const onSettled = vi.fn();
    const { video, onFailed } = await playing({ onSettled });
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.playing(video);
    stream(video, 300, 600, 594);
    fireEvent.seeked(video);
    for (let step = 1; step <= 125; step++) {
      stream(video, 300 + step / 2, 600 + step / 2, 594 + step / 2);
      if (step <= 4) fireEvent.seeked(video);
      await tick(500);
      if (step === 120) expect(onSettled).not.toHaveBeenCalled();
    }
    expect(onFailed).not.toHaveBeenCalled();
    expect(onSettled).toHaveBeenCalledTimes(1);
  });

  it("goes on from the earliest second there is, and says so, when the window moves past it", async () => {
    const { toast } = await import("sonner");
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    fireEvent.keyDown(bar(), { key: "Home" });
    expect(video.currentTime).toBe(302);
    // It plays along the window's start, a segment under it between loads: left alone.
    stream(video, 302, 602, 301);
    await tick();
    expect(video.currentTime).toBe(301);
    expect(toast).not.toHaveBeenCalled();
    // It stood waiting while the channel moved on.
    stream(video, 330, 630, 302);
    await tick();
    expect(video.currentTime).toBe(332);
    expect(toast).toHaveBeenCalledWith(expect.stringContaining("no longer keeps that moment"));
  });

  it("goes to live, and says so, when the stream is set up anew under a viewer who had gone back", async () => {
    const { toast } = await import("sonner");
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    hls.instances.at(-1)!.emit("error", {
      fatal: false,
      type: "networkError",
      details: "levelLoadError",
      response: { code: 410, text: "Gone" },
    });
    expect(toast).toHaveBeenCalledWith("The channel's stream restarted, so it picks up at live.");
    stream(video, 0, 6, 1);
    await tick();
    expect(atLive()).toBe(true);
    expect(thumb()).toBe("100%");
  });

  it("jumps to live when the server shrinks the window to less than the picture is behind", async () => {
    const view = await playing({ windowSeconds: 300 });
    stream(view.video, 300, 600, 594);
    await tick();
    for (let i = 0; i < 20; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    expect(view.video.currentTime).toBe(394);
    stream(view.video, 576, 600);
    view.rerender(playerWith({ windowSeconds: 0, skipSeconds: SKIP }));
    await tick();
    expect(view.video.currentTime).toBe(594);
    expect(atLive()).toBe(true);
  });

  it("moves a picture that a smaller window no longer covers, and leaves one it still covers", async () => {
    const view = await playing({ windowSeconds: 300 });
    stream(view.video, 300, 600, 594);
    await tick();
    for (let i = 0; i < 6; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    expect(view.video.currentTime).toBe(534);
    // 60 s of window from an end at 600 starts at 540: 534 is outside it.
    view.rerender(playerWith({ windowSeconds: 60, skipSeconds: SKIP }));
    await tick();
    expect(view.video.currentTime).toBe(594);

    for (let i = 0; i < 3; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    view.rerender(playerWith({ windowSeconds: 40, skipSeconds: SKIP }));
    await tick();
    expect(view.video.currentTime).toBe(564);
  });
});
