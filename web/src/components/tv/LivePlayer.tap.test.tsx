// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { ChannelBar } from "./ChannelBar";
import { playerWith, resetPlayerFakes, show, stream, tick } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

let coarse = false;
beforeEach(() => {
  resetPlayerFakes();
  vi.useFakeTimers();
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: coarse && query.includes("coarse"),
    media: query,
    addEventListener() {},
    removeEventListener() {},
  }));
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const pause = () => HTMLMediaElement.prototype.pause;
const controlsShown = () =>
  screen.getByRole("button", { name: "Channels" }).closest("[inert]") === null;

/** A picture that plays, with something to rewind to. */
async function playing(open = () => show().video) {
  const video = open();
  await tick(10);
  stream(video, 300, 600, 594);
  Object.defineProperty(video, "paused", { configurable: true, value: false });
  act(() => void fireEvent.playing(video));
  return video;
}

/** A press of a finger; jsdom's own pointer events carry no pointerType. */
function touch(element: HTMLElement) {
  const down = new MouseEvent("pointerdown", { bubbles: true });
  Object.assign(down, { pointerType: "touch" });
  fireEvent(element, down);
}

describe("a press on the live picture", () => {
  it("pauses for the click of a mouse on a touch screen", async () => {
    coarse = true;
    const video = await playing();
    const click = new MouseEvent("click", { bubbles: true, detail: 1 });
    Object.assign(click, { pointerType: "mouse" });
    fireEvent(video, click);
    await tick(300);
    expect(pause()).toHaveBeenCalledOnce();
  });

  it("shows and hides the controls on a touch screen, and never pauses", async () => {
    coarse = true;
    const video = await playing();
    await tick(5_000);
    expect(controlsShown()).toBe(false);
    const tap = async () => {
      touch(video);
      fireEvent.click(video, { detail: 1 });
      await tick(300);
    };
    await tap();
    expect(controlsShown()).toBe(true);
    await tap();
    expect(controlsShown()).toBe(false);
    expect(pause()).not.toHaveBeenCalled();
    // A double tap on the left third skips back, as in the library player.
    video.getBoundingClientRect = () => ({ left: 0, width: 300 }) as DOMRect;
    fireEvent.click(video, { detail: 1, clientX: 20 });
    fireEvent.click(video, { detail: 2, clientX: 20 });
    expect(video.currentTime).toBe(584);
  });

  it("brings the controls back when the tap takes focus from the button pressed before", async () => {
    coarse = true;
    const video = await playing();
    const mute = screen.getByRole("button", { name: "Mute" });
    touch(mute);
    act(() => mute.focus());
    await tick(5_000);
    expect(controlsShown()).toBe(false);
    // As Chrome on Android does it: the button loses focus between the press and the click.
    touch(video);
    act(() => mute.blur());
    fireEvent.click(video, { detail: 1 });
    await tick(300);
    expect(controlsShown()).toBe(true);
  });

  it("plays or pauses on a click, and goes fullscreen on a double click without pausing", async () => {
    coarse = false;
    const fullscreen = vi.fn(async () => {});
    HTMLElement.prototype.requestFullscreen = fullscreen;
    const video = await playing();
    fireEvent.click(video, { detail: 1 });
    fireEvent.click(video, { detail: 2 });
    await tick(1_000);
    expect(fullscreen).toHaveBeenCalledTimes(1);
    expect(pause()).not.toHaveBeenCalled();
    fireEvent.click(video, { detail: 1 });
    await tick(300);
    expect(pause()).toHaveBeenCalledTimes(1);
  });
});

it("hides its controls and pauses on Space after a click in the last channel's bar and a key to change channel", async () => {
  coarse = false;
  const view = render(<ChannelBar onUp={() => {}} onExit={() => {}} />);
  const next = screen.getByRole("button", { name: "Next channel" });
  fireEvent.pointerDown(next);
  act(() => next.focus());
  // From here on the browser shows the clicked button's focus ring.
  fireEvent.keyDown(next, { key: "PageUp" });
  await playing(() => {
    view.rerender(playerWith({ onChannelUp: () => {} }));
    return screen.getByTestId("live-video") as HTMLVideoElement;
  });
  await tick(5_000);
  expect(controlsShown()).toBe(false);
  fireEvent.keyDown(document.activeElement!, { key: " " });
  expect(pause()).toHaveBeenCalledTimes(1);
});
