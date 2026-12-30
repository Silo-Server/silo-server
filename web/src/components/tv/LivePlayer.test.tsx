// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { fakeTrack, fakeTracks } from "./liveCaptions.test-support";
import { SRC, hls, loaded, resetPlayerFakes, show, stream, tick } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
// The profile's subtitle appearance, as its settings give it: yellow text here, to tell it from a default.
vi.mock("@/hooks/queries/subtitleAppearance", async () => {
  const { DEFAULT_SUBTITLE_APPEARANCE } = await import("@/lib/subtitleAppearance");
  return {
    useSubtitleAppearanceSetting: () => ({
      appearance: { ...DEFAULT_SUBTITLE_APPEARANCE, fontColor: "#ffff00" },
    }),
  };
});
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

beforeEach(resetPlayerFakes);
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("the live player", () => {
  it("loads the address it is given, leaves the start to the playlist, and plays when it is in", async () => {
    show();
    const player = await loaded();
    expect(player.source).toBe(SRC);
    // Either setting would stand over the playlist's hold-back.
    expect(player.config).not.toHaveProperty("liveSyncDuration");
    expect(player.config).not.toHaveProperty("liveSyncDurationCount");
    player.emit("manifestParsed");
    expect(HTMLMediaElement.prototype.play).toHaveBeenCalled();
  });

  it("never puts the address in the page", async () => {
    const { container } = show();
    await loaded();
    expect(container.innerHTML).not.toContain("grant-1");
  });

  it("tries a decode error once in place, and hands anything else to the session", async () => {
    const { onFailed } = show();
    const player = await loaded();
    player.emit("error", { fatal: false, type: "networkError" });
    expect(onFailed).not.toHaveBeenCalled();
    player.emit("error", { fatal: true, type: "mediaError" });
    expect(player.recovered).toBe(1);
    expect(onFailed).not.toHaveBeenCalled();
    player.emit("error", { fatal: true, type: "mediaError" });
    expect(onFailed).toHaveBeenCalledTimes(1);
    // Said once: the session decides what happens next.
    player.emit("error", { fatal: true, type: "networkError" });
    expect(onFailed).toHaveBeenCalledTimes(1);
  });

  const gone = (details: string, fatal = false) => ({
    fatal,
    type: "networkError",
    details,
    response: { code: 410, text: "Gone" },
  });

  it("loads the master playlist again at once when a media playlist or a segment is gone", async () => {
    const { video, onFailed } = show();
    const player = await loaded();
    stream(video, 560, 600, 594);
    expect(player.loads).toBe(1);
    player.emit("error", gone("levelLoadError"));
    expect(player.loads).toBe(2);
    expect(player.source).toBe(SRC);
    player.emit("error", gone("fragLoadError"));
    expect(player.loads).toBe(3);
    // The same player and the same session: nothing is handed on.
    expect(player.destroyed).toBe(false);
    expect(hls.instances).toHaveLength(1);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("never asks again for an address that is gone, and asks again for one that failed in passing", async () => {
    show();
    const player = await loaded();
    for (const policy of ["manifestLoadPolicy", "playlistLoadPolicy", "fragLoadPolicy"]) {
      const { errorRetry } = (
        player.config[policy] as {
          default: { errorRetry: { shouldRetry: (...args: unknown[]) => boolean } };
        }
      ).default;
      expect(errorRetry.shouldRetry(errorRetry, 0, false, { code: 410 }, true)).toBe(false);
      expect(errorRetry.shouldRetry(errorRetry, 0, false, { code: 503 }, true)).toBe(true);
      expect(errorRetry.shouldRetry(errorRetry, 4, false, { code: 503 }, false)).toBe(false);
    }
  });

  it("hands a master playlist that keeps naming a gone stream to the session, and does not go round", async () => {
    const { onFailed } = show();
    const player = await loaded();
    for (let i = 0; i < 3; i++) player.emit("error", gone("levelLoadError"));
    expect(player.loads).toBe(4);
    expect(onFailed).not.toHaveBeenCalled();
    player.emit("error", gone("levelLoadError"));
    expect(player.loads).toBe(4);
    expect(onFailed).toHaveBeenCalledTimes(1);
    player.emit("error", gone("levelLoadError"));
    expect(player.loads).toBe(4);
  });

  it("allows the master playlist to be loaded again for a stream set up anew much later", async () => {
    vi.useFakeTimers();
    const { onFailed } = show();
    await tick(10);
    const player = hls.instances.at(-1)!;
    for (let i = 0; i < 3; i++) player.emit("error", gone("levelLoadError"));
    vi.setSystemTime(Date.now() + 61_000);
    player.emit("error", gone("levelLoadError"));
    expect(player.loads).toBe(5);
    expect(onFailed).not.toHaveBeenCalled();
  });

  it("hands a master playlist that is itself gone to the session: the session ended", async () => {
    const { onFailed } = show();
    const player = await loaded();
    player.emit("error", gone("manifestLoadError", true));
    expect(player.loads).toBe(1);
    expect(onFailed).toHaveBeenCalledTimes(1);
  });

  it("leaves a paused picture paused when the stream is set up anew, and starts a playing one", async () => {
    const { video } = show();
    const player = await loaded();
    stream(video, 560, 600, 594);
    player.emit("manifestParsed");
    const play = vi.mocked(HTMLMediaElement.prototype.play);
    play.mockClear();
    player.emit("error", gone("levelLoadError"));
    player.emit("manifestParsed");
    expect(play).toHaveBeenCalledTimes(1);
    fireEvent.pause(video);
    play.mockClear();
    player.emit("error", gone("levelLoadError"));
    player.emit("manifestParsed");
    expect(play).not.toHaveBeenCalled();
  });

  it("asks for a press when the browser will not start the picture by itself", async () => {
    HTMLMediaElement.prototype.play = vi.fn(async () => {
      throw Object.assign(new Error("blocked"), { name: "NotAllowedError" });
    });
    show();
    (await loaded()).emit("manifestParsed");
    expect(await screen.findByRole("button", { name: "Play" })).toBeVisible();
  });

  it("releases the player when it goes away", async () => {
    const { unmount } = show();
    const player = await loaded();
    unmount();
    expect(player.destroyed).toBe(true);
  });

  it("starts at live when the viewer presses Play after the browser refused to start the picture", async () => {
    vi.useFakeTimers();
    HTMLMediaElement.prototype.play = vi.fn(async () => {
      throw Object.assign(new Error("blocked"), { name: "NotAllowedError" });
    });
    const { video } = show();
    await tick(10);
    hls.instances.at(-1)!.emit("manifestParsed");
    await tick(10);
    // The player kept loading while it waited: the picture is where loading began.
    stream(video, 300, 630, 600);
    HTMLMediaElement.prototype.play = vi.fn(async () => {});
    fireEvent.click(screen.getByRole("button", { name: "Play" }));
    expect(video.currentTime).toBe(624);
  });

  it("keeps a viewer who follows live a few seconds from the end: slower when too close, faster when behind, a jump when far", async () => {
    vi.useFakeTimers();
    const { video } = show();
    await tick(10);
    stream(video, 300, 600, 599);
    await tick();
    expect(video.playbackRate).toBeLessThan(1);
    stream(video, 300, 600, 593);
    await tick();
    expect(video.playbackRate).toBe(1);
    stream(video, 300, 600, 586);
    await tick();
    expect(video.playbackRate).toBeGreaterThan(1);
    expect(video.playbackRate).toBeLessThanOrEqual(1.05);
    stream(video, 300, 600, 570);
    await tick();
    expect(video.currentTime).toBe(594);
    expect(video.playbackRate).toBe(1);
  });

  it("skips nothing of a source that sent a lot at once: with enough loaded it catches up faster, unless it is much too far", async () => {
    vi.useFakeTimers();
    const { video } = show();
    await tick(10);
    const loadedTo = (end: number) =>
      Object.defineProperty(video, "buffered", {
        configurable: true,
        value: { length: 1, start: () => 300, end: () => end },
      });
    loadedTo(580);
    stream(video, 300, 600, 550);
    await tick();
    expect(video.currentTime).toBe(550);
    expect(video.playbackRate).toBeGreaterThan(1);
    // It runs out, and the rest is too far off to come in time.
    loadedTo(551);
    await tick();
    expect(video.currentTime).toBe(594);
    loadedTo(530);
    stream(video, 300, 600, 500);
    await tick();
    expect(video.currentTime).toBe(594);
  });

  it("does not flip the speed as each new segment moves the playlist's end", async () => {
    vi.useFakeTimers();
    const { video } = show();
    await tick(10);
    let changes = 0;
    let last = video.playbackRate;
    const sample = async (start: number, end: number, at: number) => {
      stream(video, start, end, at);
      await tick();
      if (video.playbackRate !== last) changes += 1;
      last = video.playbackRate;
    };
    // A first viewer: the end jumps 2 s every 2 s, so the distance saws between 2 and 4 s
    // while the slow rate lets it grow by a tenth of a second each round.
    for (let round = 0; round < 60; round++) {
      const drift = round * 0.1;
      await sample(300, 600 + round * 2, 598 + round * 2 - drift);
      await sample(300, 602 + round * 2, 599 + round * 2 - drift);
    }
    // Slow once at the start, back to normal once when there is enough slack.
    expect(changes).toBeLessThanOrEqual(2);
    expect(video.playbackRate).toBe(1);

    // Mid-run, sawing around the far edge of the band: fast once, normal once.
    changes = 0;
    for (let round = 0; round < 40; round++) {
      const gain = round * 0.1;
      await sample(300, 800 + round * 2, 787 + round * 2 + gain);
      await sample(300, 802 + round * 2, 788 + round * 2 + gain);
    }
    expect(changes).toBeLessThanOrEqual(2);
  });

  it("does not move a picture that has nothing loaded yet", async () => {
    vi.useFakeTimers();
    const { video } = show();
    await tick(10);
    stream(video, 300, 600, 0);
    Object.defineProperty(video, "readyState", { configurable: true, value: 0 });
    await tick();
    expect(video.currentTime).toBe(0);
  });

  it("keeps the controls up, and the channel bar usable, while focus is on one of them", async () => {
    vi.useFakeTimers();
    show();
    await tick(10);
    const channels = screen.getByRole("button", { name: "Channels" });
    // Reached by keyboard.
    fireEvent.keyDown(document.body, { key: "Tab" });
    act(() => channels.focus());
    await tick(8_000);
    expect(channels).toHaveFocus();
    expect(channels.closest("[inert]")).toBeNull();
    // Once focus leaves, they hide again after the usual moment.
    act(() => channels.blur());
    await tick(4_000);
    expect(channels.closest("[inert]")).not.toBeNull();
  });

  it("lets the controls hide after a click with the mouse, though the click leaves the button focused", async () => {
    vi.useFakeTimers();
    show();
    await tick(10);
    const mute = screen.getByRole("button", { name: "Mute" });
    fireEvent.pointerDown(mute);
    act(() => mute.focus());
    fireEvent.click(mute);
    await tick(5_000);
    expect(mute).toHaveFocus();
    expect(screen.getByRole("button", { name: "Channels" }).closest("[inert]")).not.toBeNull();
  });

  it("lets the controls hide after a shortcut key that follows a click with the mouse", async () => {
    vi.useFakeTimers();
    show();
    await tick(10);
    const mute = screen.getByRole("button", { name: "Mute" });
    fireEvent.pointerDown(mute);
    act(() => mute.focus());
    fireEvent.keyDown(mute, { key: "m" });
    await tick(5_000);
    expect(mute).toHaveFocus();
    expect(screen.getByRole("button", { name: "Channels" }).closest("[inert]")).not.toBeNull();
  });

  it("pauses on Space and K after a click on a control, and leaves Space to one reached by keyboard", async () => {
    vi.useFakeTimers();
    const { video } = show();
    await tick(10);
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    const pause = vi.mocked(HTMLMediaElement.prototype.pause);
    const back = screen.getByRole("button", { name: "Mute" });
    fireEvent.pointerDown(back);
    act(() => back.focus());
    fireEvent.click(back);
    // The key is taken, so the browser does not press the button with it.
    expect(fireEvent.keyDown(back, { key: " " })).toBe(false);
    fireEvent.keyDown(back, { key: "k" });
    expect(pause).toHaveBeenCalledTimes(2);

    fireEvent.keyDown(back, { key: "Tab" });
    expect(fireEvent.keyDown(back, { key: " " })).toBe(true);
    expect(pause).toHaveBeenCalledTimes(2);
    fireEvent.keyDown(back, { key: "k" });
    expect(pause).toHaveBeenCalledTimes(3);
  });

  it("brings hidden controls back when a key is pressed on the one that has focus", async () => {
    vi.useFakeTimers();
    show();
    await tick(10);
    const mute = screen.getByRole("button", { name: "Mute" });
    fireEvent.pointerDown(mute);
    act(() => mute.focus());
    await tick(5_000);
    expect(screen.getByRole("button", { name: "Channels" }).closest("[inert]")).not.toBeNull();
    fireEvent.keyDown(mute, { key: "Enter" });
    expect(screen.getByRole("button", { name: "Channels" }).closest("[inert]")).toBeNull();
  });

  it("leaves a viewer who rewound where they are", async () => {
    vi.useFakeTimers();
    const { video } = show();
    await tick(10);
    stream(video, 300, 600, 594);
    await tick();
    fireEvent.click(screen.getByRole("button", { name: "Back 10 seconds" }));
    fireEvent.click(screen.getByRole("button", { name: "Back 10 seconds" }));
    fireEvent.click(screen.getByRole("button", { name: "Back 10 seconds" }));
    await tick();
    expect(video.currentTime).toBe(564);
    expect(video.playbackRate).toBe(1);
  });

  it("keeps its controls reachable by keyboard when they are hidden", async () => {
    vi.useFakeTimers();
    show();
    await tick(10);
    await tick(5_000);
    const pause = screen.getByRole("button", { name: "Pause" });
    expect(pause.closest("[inert]")).toBeNull();
    act(() => pause.focus());
    expect(pause).toHaveFocus();
    // Arrow keys still seek while a button has focus.
    stream(screen.getByTestId("live-video") as HTMLVideoElement, 300, 600, 594);
    fireEvent.keyDown(pause, { key: "ArrowLeft" });
    expect((screen.getByTestId("live-video") as HTMLVideoElement).currentTime).toBe(584);
  });

  it("shows a captions control only when the stream has captions and a track for them, and draws them itself", async () => {
    const track = fakeTrack("captions", "Broadcast");
    const tracks = fakeTracks(track);
    // The captions are sized by the player's own size, which jsdom has no observer for.
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        disconnect() {}
      },
    );
    const original = Object.getOwnPropertyDescriptor(HTMLMediaElement.prototype, "textTracks");
    Object.defineProperty(HTMLMediaElement.prototype, "textTracks", {
      configurable: true,
      get: () => tracks,
    });
    try {
      const without = show({ captions: false });
      await loaded();
      expect(screen.queryByRole("button", { name: "Turn captions on" })).toBeNull();
      without.unmount();

      show({ captions: true });
      await loaded();
      act(() => track.show(["AND NOW THE WEATHER.", 15], [">> GOOD EVENING.", 14]));
      expect(screen.queryByTestId("live-captions")).toBeNull();
      fireEvent.click(screen.getByRole("button", { name: "Turn captions on" }));
      // The browser's own drawing stays off: the page draws them, in the profile's look.
      expect(track.mode).toBe("hidden");
      const rows = [...screen.getByTestId("live-captions").querySelectorAll("span")];
      expect(rows.map((row) => row.textContent)).toEqual([
        ">> GOOD EVENING.",
        "AND NOW THE WEATHER.",
      ]);
      expect(rows[0]!.style.color).toBe("rgb(255, 255, 0)");
      // Another service can arrive after the viewer has turned captions on.
      const other = fakeTrack("subtitles");
      other.show(["ALTERNATE FORECAST.", 15]);
      act(() => tracks.add(other));
      fireEvent.click(screen.getByRole("button", { name: "Subtitles, Broadcast" }));
      expect(screen.getByRole("menuitemradio", { name: "Broadcast", checked: true })).toHaveFocus();
      fireEvent.keyDown(document.activeElement!, { key: "ArrowDown" });
      const option = screen.getByRole("menuitemradio", { name: "Track 2" });
      expect(option).toHaveFocus();
      fireEvent.click(option);
      expect(screen.getByTestId("live-captions")).toHaveTextContent("ALTERNATE FORECAST.");
      expect(screen.getByText("ALTERNATE FORECAST.").style.color).toBe("rgb(255, 255, 0)");
      act(() => track.show(["PRIMARY FORECAST.", 15]));
      expect(screen.queryByText("PRIMARY FORECAST.")).toBeNull();
      act(() => tracks.remove(other));
      expect(other.listeners).toBe(0);
      expect(screen.getByTestId("live-captions")).toHaveTextContent("PRIMARY FORECAST.");
      fireEvent.click(screen.getByRole("button", { name: "Turn captions off" }));
      expect(track.mode).toBe("hidden");
      expect(screen.queryByTestId("live-captions")).toBeNull();
      // C does the same, as in the library player.
      fireEvent.keyDown(document.body, { key: "c" });
      expect(screen.getByTestId("live-captions")).toHaveTextContent("PRIMARY FORECAST.");
    } finally {
      vi.unstubAllGlobals();
      if (original) Object.defineProperty(HTMLMediaElement.prototype, "textTracks", original);
    }
  });

  it("uses the video's own fullscreen where the page cannot go fullscreen (an iPhone)", async () => {
    const { video } = show();
    await loaded();
    const enter = vi.fn();
    Object.assign(video, { webkitEnterFullscreen: enter });
    fireEvent.click(screen.getByRole("button", { name: /fullscreen/i }));
    await waitFor(() => expect(enter).toHaveBeenCalled());
  });

  it("says the channel is reconnecting", async () => {
    show({ reconnecting: true });
    await loaded();
    expect(screen.getByText("Reconnecting to the channel")).toBeVisible();
  });

  it("says a picture that stopped is being reconnected, and that it is the viewer's connection when it is", async () => {
    vi.useFakeTimers();
    const { video } = show();
    await tick(10);
    fireEvent.playing(video);
    fireEvent.waiting(video);
    await tick(1_000);
    // A hiccup: the spinner says enough.
    expect(screen.getByTestId("live-stall")).toBeInTheDocument();
    expect(screen.queryByText("Reconnecting to the channel")).toBeNull();
    await tick(3_000);
    expect(screen.getByText("Reconnecting to the channel")).toBeVisible();

    const onLine = vi.spyOn(navigator, "onLine", "get").mockReturnValue(false);
    act(() => void window.dispatchEvent(new Event("offline")));
    expect(screen.getByRole("status")).toHaveTextContent(/^You’re offline/);
    onLine.mockRestore();
    act(() => void window.dispatchEvent(new Event("online")));
    fireEvent.playing(video);
    expect(screen.getByRole("status")).toBeEmptyDOMElement();
  });

  it("tells the page that something is running once it is, not when it is only asked to play", async () => {
    vi.useFakeTimers();
    const onRunning = vi.fn();
    const { video } = show({ onRunning });
    await tick(10);
    fireEvent.play(video);
    expect(onRunning).not.toHaveBeenCalled();
    fireEvent.playing(video);
    expect(onRunning).toHaveBeenCalledOnce();
  });

  it("says nothing of reconnecting over a picture the viewer paused, though it had stopped before", async () => {
    vi.useFakeTimers();
    const { video } = show();
    await tick(10);
    fireEvent.playing(video);
    fireEvent.waiting(video);
    await tick(4_000);
    expect(screen.getByText("Reconnecting to the channel")).toBeVisible();
    fireEvent.pause(video);
    expect(screen.getByRole("status")).toBeEmptyDOMElement();
    expect(screen.queryByTestId("live-stall")).toBeNull();
  });
});
