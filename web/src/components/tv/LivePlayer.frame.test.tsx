// @vitest-environment jsdom
import { cleanup, render, renderHook, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { keepLastFrame, recentFrame, useLastFrameScope } from "@/lib/tv/lastFrame";
import { LiveTuneCover } from "./LiveTuneCover";
import { loaded, playerWith, resetPlayerFakes } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

// jsdom has no 2D canvas: drawing is recorded, which is all these tests read.
const drawn: unknown[] = [];
beforeEach(() => {
  resetPlayerFakes();
  drawn.length = 0;
  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue({
    drawImage: (source: unknown) => drawn.push(source),
  } as never);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

/** A video with a picture in it, as far as the copy can tell. */
function withPicture(video: HTMLVideoElement) {
  Object.defineProperty(video, "readyState", { configurable: true, value: 4 });
  Object.defineProperty(video, "videoWidth", { configurable: true, value: 1280 });
  Object.defineProperty(video, "videoHeight", { configurable: true, value: 720 });
}

const cover = <LiveTuneCover channel={{ name: "Next One" }} timeZone="UTC" status="Tuning…" />;

describe("the last picture of a live channel", () => {
  it("is behind the very first cover of a zap, drawn as the player goes", async () => {
    const view = render(playerWith());
    await loaded();
    const video = screen.getByTestId("live-video") as HTMLVideoElement;
    withPicture(video);
    // The zap: the player goes and the next channel's cover comes, in one step.
    view.rerender(cover);
    expect(screen.getByTestId("live-cover-frame")).toBeVisible();
    expect(drawn).toContain(video);
  });

  it("is let go when the watching ends or the profile changes", () => {
    const video = document.createElement("video");
    withPicture(video);
    const scope = renderHook(({ profile }) => useLastFrameScope(profile), {
      initialProps: { profile: "adult" },
    });
    keepLastFrame(video);
    expect(recentFrame()).not.toBeNull();
    scope.rerender({ profile: "kid" });
    expect(recentFrame()).toBeNull();
    keepLastFrame(video);
    scope.unmount();
    expect(recentFrame()).toBeNull();
  });
});
