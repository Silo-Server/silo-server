// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { keepLastFrame } from "@/lib/tv/lastFrame";
import { loaded, resetPlayerFakes, show, tick } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));
// Copying a picture needs a real canvas; what matters here is that the player hands over its video.
vi.mock("@/lib/tv/lastFrame", () => ({ keepLastFrame: vi.fn(), recentFrame: () => null }));

beforeEach(resetPlayerFakes);
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const cover = <p data-testid="cover">Loading the picture</p>;

describe("the live player before its first frame", () => {
  it("reports a missing first frame once even when no media error fires", async () => {
    vi.useFakeTimers();
    const { onFailed } = show({ cover });
    await tick(60_000);
    expect(onFailed).toHaveBeenCalledTimes(1);
  });

  it("recovers from an external pause before the controls become available", async () => {
    vi.useFakeTimers();
    const { video, onFailed } = show({ cover });
    fireEvent.pause(video);
    await tick(60_000);
    expect(onFailed).toHaveBeenCalledTimes(1);
  });

  it("allows an intentional pause and recovers if the picture stalls on resume", async () => {
    vi.useFakeTimers();
    const { video, onFailed } = show({ cover });
    fireEvent.playing(video);
    fireEvent.pause(video);
    await tick(90_000);
    expect(onFailed).not.toHaveBeenCalled();
    fireEvent.play(video);
    fireEvent.waiting(video);
    await tick(60_000);
    expect(onFailed).toHaveBeenCalledTimes(1);
  });

  it("keeps the cover up and the controls out of reach until the picture plays, then gives way to them", async () => {
    const { video } = show({ cover });
    await loaded();
    vi.useFakeTimers();
    const bottom = screen.getByTestId("live-bottom");
    expect(screen.getByTestId("cover")).toBeInTheDocument();
    expect(bottom).toHaveAttribute("inert");
    // Waiting for the first segment is the cover's to say: no spinner over it.
    await tick(1_000);
    expect(screen.queryByTestId("live-stall")).toBeNull();

    act(() => {
      fireEvent(video, new Event("playing"));
    });
    expect(bottom).not.toHaveAttribute("inert");
    expect(screen.getByText("header")).toBeInTheDocument();
    await tick(500);
    expect(screen.queryByTestId("cover")).toBeNull();
  });

  it("shows a stall's spinner only once the stall has lasted, and never for a short one", async () => {
    const { video } = show({ cover });
    await loaded();
    vi.useFakeTimers();
    act(() => {
      fireEvent(video, new Event("playing"));
    });
    act(() => {
      fireEvent(video, new Event("waiting"));
    });
    await tick(250);
    act(() => {
      fireEvent(video, new Event("playing"));
    });
    await tick(500);
    expect(screen.queryByTestId("live-stall")).toBeNull();

    act(() => {
      fireEvent(video, new Event("waiting"));
    });
    await tick(299);
    expect(screen.queryByTestId("live-stall")).toBeNull();
    await tick(1);
    expect(screen.getByTestId("live-stall")).toBeInTheDocument();
  });

  it("leaves its last picture behind when it goes, for the channel tuned next", async () => {
    const { video, unmount } = show({ cover });
    await loaded();
    unmount();
    expect(keepLastFrame).toHaveBeenCalledWith(video);
  });

  it("allows pause in the dock only after the first frame", async () => {
    const dockToggleTarget = document.createElement("div");
    const { video } = show({ cover, dockToggleTarget });
    const player = await loaded();
    player.emit("manifestParsed");
    // Playing as far as the browser is concerned, with no frame yet.
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    expect(dockToggleTarget.querySelector("button")).toBeNull();
    fireEvent.click(video);
    fireEvent.keyDown(document.body, { key: " " });
    fireEvent.keyDown(document.body, { key: "k" });
    expect(HTMLMediaElement.prototype.pause).not.toHaveBeenCalled();

    act(() => {
      fireEvent(video, new Event("playing"));
    });
    fireEvent.click(within(dockToggleTarget).getByRole("button", { name: "Pause" }));
    expect(HTMLMediaElement.prototype.pause).toHaveBeenCalledTimes(1);
    fireEvent.pause(video);
    expect(within(dockToggleTarget).getByRole("button", { name: "Play" })).toBeTruthy();
  });

  it("keeps the ways out up however long the picture takes, and hides them only once it has played a while", async () => {
    const { video } = show({ cover });
    await loaded();
    vi.useFakeTimers();
    const root = screen.getByTestId("live-video").parentElement!;
    const hidden = () => root.classList.contains("cursor-none");
    await tick(8_000);
    fireEvent.pointerLeave(root, { pointerType: "mouse" });
    expect(hidden()).toBe(false);
    expect(screen.getByRole("button", { name: "Exit" })).toBeVisible();

    act(() => {
      fireEvent(video, new Event("playing"));
    });
    await tick(2_900);
    expect(hidden()).toBe(false);
    await tick(200);
    expect(hidden()).toBe(true);
  });

  it("hands the picture to the Play prompt when the browser will not start it, instead of loading forever", async () => {
    HTMLMediaElement.prototype.play = vi.fn(() =>
      Promise.reject(Object.assign(new Error("blocked"), { name: "NotAllowedError" })),
    );
    show({ cover });
    const player = await loaded();
    player.emit("manifestParsed");
    expect(await screen.findByRole("button", { name: "Play" })).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByTestId("cover")).toBeNull());
  });

  it("leaves saying the source is reconnecting to the cover until there is a picture", async () => {
    const { video } = show({ cover, reconnecting: true });
    await loaded();
    expect(screen.queryByText("Reconnecting to the channel")).toBeNull();
    act(() => {
      fireEvent(video, new Event("playing"));
    });
    expect(screen.getByText("Reconnecting to the channel")).toBeInTheDocument();
  });
});

describe("the live player's controls", () => {
  const root = () => screen.getByTestId("live-video").parentElement!;
  // The pointer goes with the controls.
  const hidden = () => root().classList.contains("cursor-none");
  const playing = async (over: Parameters<typeof show>[0] = {}) => {
    const { video } = show(over);
    await loaded();
    vi.useFakeTimers();
    act(() => {
      fireEvent(video, new Event("playing"));
    });
  };

  it("hide when the pointer leaves the player, as the library player's do", async () => {
    await playing();
    fireEvent.pointerLeave(root(), { pointerType: "mouse" });
    expect(hidden()).toBe(true);
  });

  it("stay while the channel list is open, whatever the pointer and the clock do", async () => {
    await playing({ listOpen: true });
    fireEvent.pointerLeave(root(), { pointerType: "mouse" });
    await tick(10_000);
    expect(hidden()).toBe(false);
  });

  it("stay while a panel over the picture is open", async () => {
    await playing({ overlay: () => <div data-holds-controls="" /> });
    fireEvent.pointerLeave(root(), { pointerType: "mouse" });
    await tick(10_000);
    expect(hidden()).toBe(false);
  });

  it("stay while keyboard focus is on one of them", async () => {
    await playing();
    fireEvent.keyDown(document.body, { key: "Tab" });
    act(() => screen.getByRole("button", { name: "Channels" }).focus());
    fireEvent.pointerLeave(root(), { pointerType: "mouse" });
    expect(hidden()).toBe(false);
  });
});
