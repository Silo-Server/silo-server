// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { AdminTvIngest, AdminTvLiveViewer } from "@/api/v2/adminTvLive";

import { LiveTvActivity } from "./LiveTvActivity";
import { useLiveTvEntries } from "./liveTvViewers";

const state = vi.hoisted(() => ({
  ingests: [] as unknown[],
  viewers: [] as unknown[],
}));

vi.mock("@/pages/admin-tv/live/liveQueries", () => ({
  useAdminTvStreams: () => ({
    data: { ingests: state.ingests, viewers: state.viewers },
    error: null,
  }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({ data: [{ id: 7, username: "jordan" }] }),
}));

const ingest: AdminTvIngest = {
  id: "i1",
  channel_id: "c1",
  source_id: "src",
  state: "ready",
  started_at: "2026-12-09T11:00:00Z",
  video_codec: "h264",
  audio_codec: "ac3",
  height: 1080,
  interlaced: true,
  transcoding: true,
  playback: {
    method: "transcode",
    source: {
      input: "ts",
      video_codec: "h264",
      video_profile: "high",
      width: 1920,
      height: 1080,
      frame_rate: 29.97,
      interlaced: true,
      bit_depth: 8,
      chroma: "4:2:0",
      audio_codec: "ac3",
      audio_channels: 6,
      audio_sample_rate: 48000,
      bitrate_kbps: 8000,
    },
    video: {
      action: "transcode",
      codec: "h264",
      width: 1920,
      height: 1080,
      deinterlaced: true,
      scaled: false,
    },
    audio: { action: "transcode", codec: "aac", channels: 2 },
    reasons: [
      { code: "copy_unsafe", value: "open_gop" },
      { code: "interlaced" },
      { code: "audio_codec", value: "ac3" },
      { code: "audio_channels", value: "6" },
    ],
    health: {
      epochs: 2,
      redials: 1,
      replans: 1,
      segments: 40,
      output_bitrate_kbps: 4500,
    },
    measured_at: "2026-12-09T11:05:00Z",
  },
} as AdminTvIngest;

function viewer(over: Partial<AdminTvLiveViewer> = {}): AdminTvLiveViewer {
  return {
    session_id: "live-s1",
    channel_id: "c1",
    ingest_id: "i1",
    user_id: "7",
    profile_id: "default",
    state: "ready",
    paused: false,
    timeshift_window_seconds: 0,
    started_at: "2026-12-09T11:00:00Z",
    profile_name: "Den",
    channel_name: "News One",
    channel_number: "101",
    channel_logo_url: "/api/v2/artwork/signed-logo",
    program_title: "Evening Bulletin",
    client_name: "Silo Web",
    client_version: "1.2",
    device_platform: "Linux",
    watched_seconds: 95,
    ...over,
  } as AdminTvLiveViewer;
}

beforeEach(() => {
  state.ingests = [ingest];
  state.viewers = [viewer()];
});
afterEach(cleanup);

function Activity() {
  const { entries } = useLiveTvEntries();
  return <LiveTvActivity entries={entries} />;
}

function ui() {
  return (
    <MemoryRouter>
      <Activity />
    </MemoryRouter>
  );
}

it("shows a live session as the library's cards do: the channel's logo, its program, and the facts in short rows", () => {
  render(ui());
  const card = screen.getByTestId("live-tv-activity-card");
  expect(within(card).getByText("101 News One")).toBeTruthy();
  expect(within(card).getByText("Evening Bulletin")).toBeTruthy();
  // The channel's tile carries its signed logo.
  expect(card.querySelector('img[src="/api/v2/artwork/signed-logo"]')).not.toBeNull();
  expect(within(card).getByText("jordan")).toBeTruthy();
  expect(within(card).getByText("Den")).toBeTruthy();
  // The method, the first reason as a label and its value, and a count of the rest.
  expect(within(card).getByLabelText("Playback method: Transcode")).toBeTruthy();
  expect(within(card).getByText("Stream copy failed: Open GOP")).toBeTruthy();
  expect(within(card).getByText("+3")).toBeTruthy();
  // Video and audio as source → delivered; the rate delivered against the source's.
  expect(within(card).getByText("1080i H.264 → 1080p H.264")).toBeTruthy();
  expect(within(card).getByText("AC-3 5.1 → AAC stereo")).toBeTruthy();
  expect(within(card).getByText("source 8.0 Mbps")).toBeTruthy();
  // No sentence-long reasons on the card.
  expect(card.textContent).not.toContain("which some players can’t begin on");
});

it("opens the session's details: every reason as a label and value, the streams as source and delivered", () => {
  render(ui());
  fireEvent.click(screen.getByRole("button", { name: "Details" }));
  const panel = screen.getByRole("dialog");
  expect(within(panel).getByText("101 News One")).toBeTruthy();
  const reasons: [string, string][] = [
    ["Stream copy failed", "Open GOP"],
    ["Interlaced", ""],
    ["Non-AAC or incompatible AAC audio", "AC-3"],
    ["More than 2 audio channels", "5.1"],
  ];
  for (const [label, value] of reasons) {
    const item = within(panel).getByText(label).closest("li");
    expect(item?.textContent).toBe(label + value);
  }
  const video = within(panel).getByRole("row", { name: /^Video/ });
  expect(video.textContent).toContain("1920×1080i H.264 High");
  expect(video.textContent).toContain("1920×1080 H.264");
  expect(within(panel).getByText("live-s1")).toBeTruthy();
  expect(within(panel).getByText("Silo Web 1.2")).toBeTruthy();
});

it("draws the channel's monogram when it has no logo, and leaves out a program the guide does not know", () => {
  state.viewers = [viewer({ channel_logo_url: undefined, program_title: undefined })];
  render(ui());
  const card = screen.getByTestId("live-tv-activity-card");
  expect(card.querySelector("img")).toBeNull();
  expect(within(card).getByText("NO")).toBeTruthy();
  expect(within(card).queryByText("No guide data")).toBeNull();
});

it("shows a stream given as it came by the viewer's own playback, with how it started", () => {
  const base = ingest.playback!;
  state.viewers = [
    viewer({
      delivery: "direct",
      startup_ms: 920,
      start_buffer_ms: 7300,
      stall_count: 2,
      stalled_ms: 1500,
      playback: {
        ...base,
        method: "copy",
        source: {
          ...base.source,
          video_codec: "hevc",
          interlaced: false,
          bit_depth: 10,
          dynamic_range: "hlg",
        },
        video: { ...base.video, action: "copy", codec: "hevc" },
        audio: { action: "copy", codec: "ac3", channels: 6 },
        reasons: [],
        health: { epochs: 0, redials: 0, replans: 0, segments: 0 },
      },
    }),
  ];
  render(ui());
  const card = screen.getByTestId("live-tv-activity-card");
  // The channel is converted for somebody else at the same time.
  expect(within(card).getByLabelText("Playback method: Direct Play")).toBeTruthy();
  expect(within(card).getByText("1080p HEVC")).toBeTruthy();
  expect(within(card).getByText("8.0 Mbps")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Details" }));
  const panel = screen.getByRole("dialog");
  const container = within(panel).getByRole("row", { name: /^Container/ });
  expect(container.textContent).not.toContain("HLS");
  expect(within(panel).getByRole("row", { name: /^Video/ }).textContent).toContain("HLG");
  for (const [label, value] of [
    ["Time to start", "0.9 s"],
    ["Buffer at start", "7.3 s"],
    ["Playback stalls", "2 times (1.5 s)"],
  ] as const) {
    expect(within(panel).getByText(label).nextElementSibling?.textContent).toBe(value);
  }
  expect(within(panel).queryByText("Stream setups")).toBeNull();
});

it("says HDR of the source alone when the picture was converted", () => {
  const base = ingest.playback!;
  state.viewers = [
    viewer({
      playback: {
        ...base,
        source: { ...base.source, video_codec: "hevc", bit_depth: 10, dynamic_range: "hdr10" },
      },
    }),
  ];
  render(ui());
  fireEvent.click(screen.getByRole("button", { name: "Details" }));
  const cells = within(screen.getByRole("dialog"))
    .getByRole("row", { name: /^Video/ })
    .querySelectorAll("td");
  expect(cells[0]?.textContent).toContain("HDR10");
  expect(cells[1]?.textContent).not.toContain("HDR10");
});
