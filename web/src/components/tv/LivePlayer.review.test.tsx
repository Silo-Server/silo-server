// @vitest-environment jsdom
import { Profiler } from "react";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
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
const bar = () => {
  const slider = screen.getByRole("slider", { name: "Rewind" });
  slider.getBoundingClientRect = () =>
    ({ left: 0, width: 1000, top: 0, height: 44, right: 1000, bottom: 44 }) as DOMRect;
  return slider;
};
const thumb = () => screen.getByTestId("live-timeline-thumb").style.left;
const liveButton = () => screen.getByTestId("live-button");
const behindLabel = () => screen.getByTestId("live-behind");
const atLive = () => liveButton().getAttribute("aria-disabled") === "true";
const gone = () =>
  hls.instances.at(-1)!.emit("error", {
    fatal: false,
    type: "networkError",
    details: "levelLoadError",
    response: { code: 410, text: "Gone" },
  });
/** The media element says it is paused, as it does after its pause event. */
function pause(video: HTMLVideoElement) {
  Object.defineProperty(video, "paused", { configurable: true, value: true });
  fireEvent.pause(video);
}
function resume(video: HTMLVideoElement) {
  Object.defineProperty(video, "paused", { configurable: true, value: false });
  fireEvent.play(video);
}

async function playing(over: Parameters<typeof show>[0] = {}) {
  vi.useFakeTimers();
  const view = show({ skipSeconds: SKIP, ...over });
  await tick(10);
  return view;
}

describe("a session that is over under a paused viewer", () => {
  it.each([
    ["a playlist", { responseType: "", responseText: '{"type":"…/problems/tv_session_ended"}' }],
    [
      "a segment",
      {
        responseType: "arraybuffer",
        response: new TextEncoder().encode('{"type":"…/problems/tv_session_ended"}').buffer,
      },
    ],
  ])(
    "leaves the picture, says so once, and loads nothing again, when %s says it",
    async (_, networkDetails) => {
      const onFailed = vi.fn();
      const { video } = await playing({ onFailed });
      stream(video, 300, 600, 594);
      await tick();
      pause(video);
      for (let times = 0; times < 2; times++)
        hls.instances.at(-1)!.emit("error", {
          fatal: false,
          type: "networkError",
          details: "levelLoadError",
          response: { code: 410, text: "Gone" },
          networkDetails,
        });
      expect(onFailed).toHaveBeenCalledTimes(1);
      expect(hls.instances.at(-1)!.loads).toBe(1);
      expect(video.currentTime).toBe(594);
    },
  );

  it("asks for the channel anew on Play, however it is pressed, and moves nowhere before", async () => {
    const onResume = vi.fn();
    const { video } = await playing({ windowSeconds: 1800, onResume });
    stream(video, 300, 600, 594);
    await tick();
    pause(video);
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    expect(video.currentTime).toBe(594);
    fireEvent.keyDown(document.body, { key: "k" });
    fireEvent.click(liveButton());
    // The browser's own Play: a media key, or the small window.
    resume(video);
    expect(onResume).toHaveBeenCalledTimes(3);
    expect(video.currentTime).toBe(594);
  });
});

describe("a stream set up anew under a viewer who is not at live", () => {
  it("goes to live with the notice when a paused viewer resumes, and not as a pause past the window", async () => {
    const { toast } = await import("sonner");
    const { video } = await playing({ windowSeconds: 1800 });
    stream(video, 300, 600, 594);
    await tick();
    pause(video);
    gone();
    expect(toast).not.toHaveBeenCalled();
    // Loading the master again starts the media element over.
    video.currentTime = 0;
    for (let second = 0; second <= 14; second += 2) {
      stream(video, 0, 6 + second);
      await tick(2_000);
    }
    expect(atLive()).toBe(false);
    resume(video);
    expect(video.currentTime).toBe(14);
    expect(atLive()).toBe(true);
    expect(toast).toHaveBeenCalledTimes(1);
    expect(toast).toHaveBeenCalledWith("The channel's stream restarted, so it picks up at live.");
  });

  it("can always be brought to live, though the picture's old time is past the new stream's end", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    pause(video);
    gone();
    // The element kept its old time; the new stream holds 0 to 6.
    stream(video, 0, 6);
    await tick();
    fireEvent.click(liveButton());
    expect(video.currentTime).toBe(0);
  });

  it("does not read the old stream's range as the new one's before the new playlist is in", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    await tick();
    const lit = Number.parseFloat(screen.getByTestId("live-timeline-available").style.left);
    fireEvent.pause(video);
    gone();
    // The media element still reports the old range, from 0 as MediaSource does.
    await tick();
    await tick();
    // Nothing more can be reached than before: the old range from 0 would light most of the bar.
    expect(
      Number.parseFloat(screen.getByTestId("live-timeline-available").style.left),
    ).toBeGreaterThanOrEqual(lit);
  });
});

describe("a paused viewer after the stream was set up anew", () => {
  it("keeps the second they then chose on the new stream when they press Play", async () => {
    const { toast } = await import("sonner");
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    pause(video);
    gone();
    video.currentTime = 0;
    stream(video, 0, 50);
    await tick();
    // About 20 s behind live on a 294 s bar.
    const slider = bar();
    fireEvent.pointerDown(slider, { button: 0, clientX: 932 });
    fireEvent.pointerUp(slider, { button: 0, clientX: 932 });
    const chosen = video.currentTime;
    expect(chosen).toBeGreaterThan(20);
    expect(chosen).toBeLessThan(30);
    resume(video);
    expect(video.currentTime).toBe(chosen);
    expect(atLive()).toBe(false);
    expect(toast).not.toHaveBeenCalled();
  });

  it("skips back from inside the new stream, though the picture's old time is past its end", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    pause(video);
    gone();
    stream(video, 0, 20);
    await tick();
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    // Ten seconds back from the live point of a stream that holds 0 to 20.
    expect(video.currentTime).toBe(4);
  });

  it("goes to live when asked before the new stream's playlist is in", async () => {
    const { toast } = await import("sonner");
    for (const ask of [
      () => fireEvent.click(liveButton()),
      () => fireEvent.keyDown(document.body, { key: "l" }),
    ]) {
      const { video } = await playing();
      stream(video, 300, 600, 594);
      await tick();
      pause(video);
      gone();
      const play = vi.mocked(HTMLMediaElement.prototype.play);
      play.mockClear();
      ask();
      expect(play).toHaveBeenCalledTimes(1);
      // The picture starts, and the new stream's playlist comes in.
      video.currentTime = 0;
      resume(video);
      stream(video, 0, 30);
      await tick();
      expect(video.currentTime).toBe(24);
      expect(atLive()).toBe(true);
      expect(toast).not.toHaveBeenCalled();
      cleanup();
      vi.useRealTimers();
    }
  });
});

describe("a pause that did not come from the player's own controls", () => {
  it("shows at once how much the channel holds now, though the controls were hidden", async () => {
    const { video } = await playing({ windowSeconds: 1800 });
    stream(video, 0, 100, 94);
    await tick();
    for (let i = 0; i < 4; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    const lit = () => Number.parseFloat(screen.getByTestId("live-timeline-available").style.left);
    // The controls hide, and the playlist goes on filling.
    for (let round = 1; round <= 30; round++) {
      stream(video, 0, 100 + round * 2, 54 + round * 2);
      await tick(2_000);
    }
    expect(screen.getByRole("button", { name: "Channels" }).closest("[inert]")).not.toBeNull();
    const hidden = lit();
    // A media key, say: no pointer or key reached the player.
    // The picture is as far behind live as the label last said (41 s), so
    // nothing else about the bar changes with the pause.
    expect(behindLabel()).toHaveTextContent("−0:41");
    video.currentTime = 115;
    pause(video);
    expect(behindLabel()).toHaveTextContent("−0:41");
    // 154 s of a 1794 s bar, as of this instant.
    expect(lit()).toBeLessThan(hidden - 1);
    expect(lit()).toBeCloseTo(91.42, 1);
  });
});

describe("a viewer paused while the channel moves on", () => {
  it("steps forward from the earliest second there is, not through seconds that are gone", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    pause(video);
    stream(video, 900, 1200);
    await tick();
    fireEvent.keyDown(document.body, { key: "ArrowRight" });
    expect(video.currentTime).toBe(932);
  });

  it("is never at live while paused, though a smaller window moved the picture to the live point", async () => {
    const view = await playing({ windowSeconds: 300 });
    stream(view.video, 300, 600, 594);
    await tick();
    for (let i = 0; i < 10; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    pause(view.video);
    view.rerender(playerWith({ windowSeconds: 60, skipSeconds: SKIP }));
    await tick();
    expect(view.video.currentTime).toBe(594);
    expect(atLive()).toBe(false);
    for (let second = 2; second <= 120; second += 2) {
      stream(view.video, 300 + second, 600 + second);
      await tick(2_000);
    }
    expect(atLive()).toBe(false);
    expect(thumb()).not.toBe("100%");
    expect(liveButton()).toHaveTextContent("Go to live");
  });

  it("says At live, and shows no clock, when paused with the picture at the live point", async () => {
    const { video } = await playing();
    // A first viewer, ahead of the live point.
    stream(video, 590, 600, 598.5);
    await tick();
    pause(video);
    expect(behindLabel()).toHaveClass("invisible");
    expect(bar()).toHaveAttribute("aria-valuetext", "At live");
    expect(liveButton()).toHaveTextContent("Go to live");
  });

  it("resumes at live with a window too short for a timeline", async () => {
    const { video } = await playing({ windowSeconds: 24 });
    stream(video, 560, 600, 596);
    await tick();
    pause(video);
    await tick(15_000);
    stream(video, 576, 616);
    resume(video);
    expect(video.currentTime).toBe(610);
    expect(atLive()).toBe(true);
  });
});

describe("the live player's skips and bar, in detail", () => {
  it("never moves forward on a skip back at live, wherever in its few seconds the picture is", async () => {
    const { video } = await playing({ skipSeconds: { back: 5, forward: 30 } });
    // Following live at the far side of the band the player leaves alone.
    stream(video, 300, 600, 588);
    await tick();
    fireEvent.click(screen.getByRole("button", { name: "Back 5 seconds" }));
    expect(video.currentTime).toBe(583);
  });

  it("runs time left to right in a right-to-left language, with live at the bar's live end", async () => {
    await playing();
    for (const control of [
      liveButton(),
      bar(),
      screen.getByRole("button", { name: "Back 10 seconds" }),
      screen.getByRole("button", { name: "Forward 30 seconds" }),
    ])
      expect(control.closest("[dir]")).toHaveAttribute("dir", "ltr");
  });

  it("is not thrown by the device's clock being set", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    for (let i = 0; i < 6; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    const labels = new Set<string>();
    for (let round = 1; round <= 20; round++) {
      if (round === 8) vi.setSystemTime(Date.now() + 30_000);
      if (round === 14) vi.setSystemTime(Date.now() - 3_600_000);
      stream(video, 300 + round * 2, 600 + round * 2, 534 + round * 2);
      await tick(2_000);
      labels.add(behindLabel().textContent ?? "");
    }
    expect(labels.size).toBe(1);
  });

  it("keeps the controls up while the bar is held, and lets them go after", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    const slider = bar();
    fireEvent.pointerDown(slider, { button: 0, clientX: 500, pointerId: 1 });
    await tick(8_000);
    expect(screen.getByRole("button", { name: "Channels" }).closest("[inert]")).toBeNull();
    fireEvent.pointerUp(slider, { button: 0, clientX: 500, pointerId: 1 });
    await tick(4_000);
    expect(screen.getByRole("button", { name: "Channels" }).closest("[inert]")).not.toBeNull();
  });

  it("shows no bubble for a finger passing over, and drops a drag that is cancelled", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    const slider = bar();
    fireEvent.pointerMove(slider, { clientX: 500, pointerType: "touch" });
    expect(document.querySelector(".hud-preview")).toBeNull();
    fireEvent.pointerDown(slider, { button: 0, clientX: 500, pointerId: 3 });
    expect(document.querySelector(".hud-preview")).not.toBeNull();
    fireEvent.pointerCancel(slider, { pointerId: 3 });
    expect(document.querySelector(".hud-preview")).toBeNull();
    expect(video.currentTime).toBe(594);
    fireEvent.keyDown(slider, { key: "Home", ctrlKey: true });
    expect(video.currentTime).toBe(594);
  });

  it("says Live once: the channel's bar has no chip of its own", async () => {
    const { video } = await playing();
    stream(video, 300, 600, 594);
    await tick();
    expect(screen.getAllByText("Live")).toHaveLength(1);
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    expect(screen.getAllByText("Go to live")).toHaveLength(1);
  });
});

describe("the live player at rest", () => {
  it("draws nothing again while the picture plays at live with the controls hidden", async () => {
    vi.useFakeTimers();
    let commits = 0;
    const view = render(
      <Profiler id="player" onRender={() => (commits += 1)}>
        {playerWith({ skipSeconds: SKIP })}
      </Profiler>,
    );
    await tick(10);
    const video = view.getByTestId("live-video") as HTMLVideoElement;
    stream(video, 300, 600, 594);
    await tick(6_000);
    commits = 0;
    for (let round = 1; round <= 10; round++) {
      stream(video, 300 + round * 2, 600 + round * 2, 594 + round * 2);
      await tick(2_000);
    }
    // React may run the player once more after its last real change before it
    // stops; it was once per tick, twenty in these ten rounds.
    expect(commits).toBeLessThanOrEqual(1);
  });
});
