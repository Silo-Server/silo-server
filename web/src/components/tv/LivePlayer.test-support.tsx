import { act, render, screen, waitFor } from "@testing-library/react";
import { expect, vi } from "vitest";

import type { TVChannel } from "@/api/v2/tv";

import { LivePlayer } from "./LivePlayer";

/** A stand-in for hls.js that records what the player asked of it. */
export class FakeHls {
  static instances: FakeHls[] = [];
  static Events = {
    MANIFEST_PARSED: "manifestParsed",
    ERROR: "error",
    LEVEL_UPDATED: "levelUpdated",
    FRAG_PARSED: "fragParsed",
  };
  static ErrorTypes = { MEDIA_ERROR: "mediaError", NETWORK_ERROR: "networkError" };
  static ErrorDetails = {
    MANIFEST_LOAD_ERROR: "manifestLoadError",
    MANIFEST_INCOMPATIBLE_CODECS_ERROR: "manifestIncompatibleCodecsError",
    MEDIA_SOURCE_REQUIRES_RESET: "mediaSourceRequiresReset",
    BUFFER_APPENDING_ERROR: "bufferAppendingError",
  };
  static isSupported = () => true;
  handlers: Record<string, ((event: string, data: unknown) => void)[]> = {};
  config: Record<string, unknown>;
  source = "";
  destroyed = false;
  recovered = 0;
  loads = 0;
  startPosition = -1;
  /** The playlist as last read, for a player that asks where its segments begin. */
  latestLevelDetails: { fragments: { start: number; end: number }[] } | null = null;
  /** How long the playlist says its parts are; 0 for one without any. */
  partTarget = 0;
  /** What setting the decoder up anew does to the video element. */
  onReset = () => {};
  constructor(config: Record<string, unknown>) {
    this.config = config;
    FakeHls.instances.push(this);
  }
  get lowLatencyMode() {
    return this.config.lowLatencyMode as boolean;
  }
  set lowLatencyMode(on: boolean) {
    this.config.lowLatencyMode = on;
  }
  on(event: string, handler: (event: string, data: unknown) => void) {
    (this.handlers[event] ??= []).push(handler);
  }
  emit(event: string, data: unknown = {}) {
    for (const handler of this.handlers[event] ?? []) handler(event, data);
  }
  loadSource(source: string) {
    this.source = source;
    this.loads += 1;
  }
  attachMedia() {}
  /** Where loading was started anew, in order. */
  loadedFrom: number[] = [];
  /** Whether segments are loaded; the playlist is read on either way. */
  loading = true;
  startLoad(position: number) {
    this.loadedFrom.push(position);
    this.loading = true;
  }
  pauseBuffering() {
    this.loading = false;
  }
  recoverMediaError() {
    this.recovered += 1;
    this.onReset();
  }
  destroy() {
    this.destroyed = true;
  }
}
export const hls = { FakeHls, instances: FakeHls.instances };

export const channel: TVChannel = {
  id: "ch-a",
  name: "News One",
  mode: "live",
  tags: [],
  favorite: false,
  listed: true,
};
export const SRC = "https://tv.example.test/api/v2/tv/live/s/grant-1/master.m3u8";

/**
 * A playing stream: the playlist holds `start` to `end`, the picture is at
 * `at`. The media element reports its seekable range as starting at 0, as a
 * browser does for a stream played through MediaSource.
 */
export function stream(
  video: HTMLVideoElement,
  start: number,
  end: number,
  at?: number,
  segment = 2,
) {
  Object.defineProperty(video, "seekable", {
    configurable: true,
    value: { length: 1, start: () => 0, end: () => end },
  });
  const fragments = Array.from({ length: Math.ceil((end - start) / segment) }, (_, i) => ({
    start: start + i * segment,
    end: start + (i + 1) * segment,
    duration: segment,
  }));
  const player = hls.instances.at(-1)!;
  const details = {
    fragments,
    edge: end,
    targetduration: segment,
    partTarget: player.partTarget,
  };
  player.latestLevelDetails = details;
  player.emit("levelUpdated", { details });
  // The picture is loaded: a media element with nothing loaded is not moved about.
  Object.defineProperty(video, "readyState", { configurable: true, value: 4 });
  if (at !== undefined) video.currentTime = at;
}

export const handlers = { onFailed: vi.fn(), onPausedChange: vi.fn() };

export function playerWith(over: Partial<Parameters<typeof LivePlayer>[0]> = {}) {
  return (
    <LivePlayer
      src={SRC}
      windowSeconds={300}
      captions={false}
      reconnecting={false}
      header={<p>header</p>}
      channel={channel}
      listOpen={false}
      onListOpenChange={() => {}}
      onFailed={handlers.onFailed}
      onPausedChange={handlers.onPausedChange}
      onExit={() => {}}
      {...over}
    />
  );
}

export function show(over: Partial<Parameters<typeof LivePlayer>[0]> = {}) {
  handlers.onFailed = vi.fn();
  handlers.onPausedChange = vi.fn();
  const view = render(playerWith(over));
  const video = screen.getByTestId("live-video") as HTMLVideoElement;
  return { ...view, video, onFailed: handlers.onFailed, onPausedChange: handlers.onPausedChange };
}

export const loaded = () =>
  waitFor(() => expect(hls.instances.length).toBeGreaterThan(0)).then(() => hls.instances.at(-1)!);

/** Lets the player's timers run, under fake timers. */
export const tick = (ms = 600) =>
  act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });

export function resetPlayerFakes() {
  hls.instances.length = 0;
  // The volume is kept between players, so between tests too unless it is put back.
  localStorage.removeItem("player-volume");
  localStorage.removeItem("player-muted");
  HTMLMediaElement.prototype.play = vi.fn(async () => {});
  HTMLMediaElement.prototype.pause = vi.fn();
  HTMLMediaElement.prototype.load = vi.fn();
}
