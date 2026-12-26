// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { LivePlaybackInfo } from "./LivePlaybackInfo";
import { loaded, playerWith, resetPlayerFakes, show, stream } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

beforeEach(() => resetPlayerFakes());
afterEach(cleanup);

// The overlay's controls sit under the channel bar on screen, so the tab
// order reaches them after the way back and the channel bar, not before.
it("puts the overlay after the top controls in the tab order", () => {
  render(playerWith({ overlay: () => <button type="button">Overlay control</button> }));
  const overlay = screen.getByRole("button", { name: "Overlay control" });
  for (const before of [
    screen.getByRole("button", { name: "Exit" }),
    screen.getByRole("button", { name: /channels/i }),
  ]) {
    expect(before.compareDocumentPosition(overlay) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  }
});

it("lets the focused information panel scroll without going live or pausing", async () => {
  const { video } = show({
    overlay: (media) => <LivePlaybackInfo media={media} sessionId="live" playback={undefined} />,
  });
  await loaded();
  stream(video, 300, 600, 500);
  Object.defineProperty(video, "paused", { configurable: true, value: false });
  fireEvent.click(screen.getByRole("button", { name: "Playback info" }));
  const info = screen.getByRole("region", { name: "Playback info" });
  act(() => info.focus());
  for (const key of [" ", "End", "ArrowDown"]) {
    expect(fireEvent.keyDown(info, { key })).toBe(true);
  }
  expect(video.pause).not.toHaveBeenCalled();
  expect(video.currentTime).toBe(500);
  fireEvent.keyDown(document.body, { key: "End" });
  expect(video.currentTime).toBeGreaterThan(500);
});
