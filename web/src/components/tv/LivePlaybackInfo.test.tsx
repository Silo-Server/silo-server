// @vitest-environment jsdom
import { createRef } from "react";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import type HlsType from "hls.js";

import { LivePlaybackInfo } from "./LivePlaybackInfo";
import type { LivePlayback } from "./livePlaybackText";

afterEach(cleanup);

// What a session's read says of a channel the server first copied, then
// transcoded once the copy met video with no clean start points, as on the
// owner's channel.
const transcoded: LivePlayback = {
  method: "transcode",
  source: {
    input: "hls",
    video_codec: "h264",
    video_profile: "high",
    video_level: 31,
    width: 1280,
    height: 720,
    frame_rate: 25,
    interlaced: false,
    bit_depth: 8,
    chroma: "4:2:0",
    audio_codec: "aac",
    audio_channels: 2,
    audio_sample_rate: 48000,
    bitrate_kbps: 3200,
  },
  video: {
    action: "transcode",
    codec: "h264",
    width: 1280,
    height: 720,
    deinterlaced: false,
    scaled: false,
  },
  audio: { action: "transcode", codec: "aac", channels: 2 },
  reasons: [
    { code: "copy_unsafe", value: "open_gop" },
    { code: "audio_profile", value: "unknown" },
    { code: "a_code_from_a_later_server" as LivePlayback["reasons"][number]["code"] },
  ],
  replanned: {
    from: "direct_stream",
    reason: "copy_unsafe",
    value: "open_gop",
    at: "2026-12-08T02:55:31Z",
  },
  health: { restarts: 3, reconnects: 2, speed: 1.02, encoder_fps: 25.5 },
  measured_at: "2026-12-08T03:00:00Z",
};

function media() {
  const videoRef = createRef<HTMLVideoElement>();
  const hlsRef = createRef<HlsType>();
  return { videoRef, hlsRef, shown: true };
}

it("says, in words, what the server does with the channel and why, and what this session saw", () => {
  render(<LivePlaybackInfo media={media()} sessionId="s-support-1" playback={transcoded} />);
  expect(screen.queryByRole("region", { name: "Playback info" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Playback info" }));
  const panel = screen.getByRole("region", { name: "Playback info" });
  const text = within(panel);
  expect(text.getByText("Transcode")).toBeVisible();
  expect(
    text.getByText(
      "Passing this stream through failed in the last hour: its video has no clean start points, which some players can’t begin on",
    ),
  ).toBeVisible();
  expect(text.getByText("The stream doesn’t say which kind of AAC its audio is")).toBeVisible();
  // A reason this build does not know is shown by its code, never dropped.
  expect(text.getByText("Another reason (a_code_from_a_later_server)")).toBeVisible();
  expect(text.getByText("Was Direct Streaming")).toBeVisible();
  expect(text.getByText("HLS segments")).toBeVisible();
  expect(text.getByText("s-support-1")).toBeVisible();
  // Counted from when this session joined, as the server answers them.
  expect(within(text.getByText("Stream restarts").parentElement!).getByText("3")).toBeVisible();
  expect(within(text.getByText("Source reconnects").parentElement!).getByText("2")).toBeVisible();

  fireEvent.click(text.getByRole("button", { name: "Close playback info" }));
  expect(screen.queryByRole("region", { name: "Playback info" })).toBeNull();
});

it("says a stream played as it came, and before the server says anything, that it is not known yet", () => {
  const copied: LivePlayback = {
    ...transcoded,
    method: "copy",
    reasons: [],
    replanned: undefined,
    video: { ...transcoded.video, action: "copy" },
    audio: { ...transcoded.audio, action: "copy" },
  };
  const { rerender } = render(
    <LivePlaybackInfo media={media()} sessionId="s-1" playback={undefined} />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Playback info" }));
  expect(screen.getByText("Not known yet")).toBeVisible();
  rerender(<LivePlaybackInfo media={media()} sessionId="s-1" playback={copied} />);
  expect(screen.getByText("Direct Play")).toBeVisible();
  expect(screen.getByText("Nothing to change: the stream plays as it comes")).toBeVisible();
  expect(screen.queryByText("Was Direct Streaming")).toBeNull();
});
