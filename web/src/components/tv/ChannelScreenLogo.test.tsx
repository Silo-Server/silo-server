import { act, render } from "@testing-library/react";
import type { ComponentProps } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { DEFAULT_ON_SCREEN_LOGO } from "@/lib/tv/onScreenLogo";
import { ChannelScreenLogo, type TuneShowing } from "./ChannelScreenLogo";

type Props = ComponentProps<typeof ChannelScreenLogo>;

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.useRealTimers());

/** A picture between two of its regular showings, so only tuning in can bring the logo up. */
function harness(first: Partial<Props> = {}) {
  const tuneShowing: { current: TuneShowing } = {
    current: { channelId: "ch-1", endsAtMs: null },
  };
  const props = (change: Partial<Props>): Props => ({
    logo: { ...DEFAULT_ON_SCREEN_LOGO, every_seconds: 900, show_seconds: 20, show_on_tune: true },
    url: "/logo.webp",
    position: 100,
    quiet: [],
    controlsVisible: false,
    playing: true,
    tuneShowing,
    channelId: "ch-1",
    pictureAspect: 16 / 9,
    fills: false,
    ...change,
  });
  const view = render(<ChannelScreenLogo {...props(first)} />);
  return {
    up: () =>
      view.container.querySelector("[data-on-screen-logo]")?.getAttribute("data-on-screen-logo") ===
      "up",
    set: (change: Partial<Props>) => view.rerender(<ChannelScreenLogo {...props(change)} />),
    /** A new player on the same visit: the next program, or a retry. */
    newPlayer: () => view.rerender(<ChannelScreenLogo key="next" {...props({})} />),
    wait: (seconds: number) => act(() => void vi.advanceTimersByTime(seconds * 1000)),
  };
}

it("gives the whole showing once the controls that open with a channel are away", () => {
  const logo = harness({ controlsVisible: true });
  logo.wait(30);
  expect(logo.up()).toBe(false);
  logo.set({ controlsVisible: false });
  logo.wait(19);
  expect(logo.up()).toBe(true);
  logo.wait(2);
  expect(logo.up()).toBe(false);
});

it("waits for an intro to end, and for a picture that is not playing yet", () => {
  const quiet = [{ start: 90, end: 120 }];
  const logo = harness({ quiet, playing: false });
  logo.set({ quiet });
  logo.wait(30);
  expect(logo.up()).toBe(false);
  logo.set({ quiet, position: 120 });
  expect(logo.up()).toBe(true);
});

it("carries a showing over to a new player, and does not begin another", () => {
  const logo = harness();
  logo.wait(15);
  logo.newPlayer();
  expect(logo.up()).toBe(true);
  logo.wait(6);
  expect(logo.up()).toBe(false);
  logo.newPlayer();
  logo.set({ position: 200 });
  expect(logo.up()).toBe(false);
});

it("follows only the regular timing when it is off", () => {
  const logo = harness({ logo: { ...DEFAULT_ON_SCREEN_LOGO, show_on_tune: false } });
  expect(logo.up()).toBe(false);
});

it("moves the logo every few minutes on a channel whose programs each start the position over", () => {
  vi.setSystemTime(0);
  const place = () => document.querySelector("img")!.style.transform;
  const logo = harness({ logo: { ...DEFAULT_ON_SCREEN_LOGO, every_seconds: 0 }, position: 5 });
  const first = place();
  logo.wait(180);
  expect(place()).not.toBe(first);
  // The next clip has a player of its own, and keeps the place.
  const moved = place();
  logo.newPlayer();
  expect(place()).toBe(moved);
});
