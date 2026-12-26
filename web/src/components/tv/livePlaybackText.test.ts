import { expect, it } from "vitest";

import { t as format, type Translate } from "@/i18n";

import { liveReasonText } from "./livePlaybackText";

// The plain formatter, as the hook's translator for text with no markup.
const t = format as unknown as Translate;

it("says when a copy stopped because the keyframes are too far apart", () => {
  expect(liveReasonText(t, { code: "copy_unsafe", value: "keyframes_too_far" })).toBe(
    "Passing this stream through failed in the last hour: its keyframes are too far apart for live segments",
  );
});

it("names an AAC profile as people write it", () => {
  expect(liveReasonText(t, { code: "audio_profile", value: "main" })).toBe(
    "The audio is AAC Main, not AAC-LC",
  );
  expect(liveReasonText(t, { code: "audio_profile", value: "he_v2" })).toBe(
    "The audio is AAC HE v2, not AAC-LC",
  );
});

it.each([
  [
    "hevc_not_given",
    "not_declared",
    "The channel is HEVC, and this player didn’t say it can play HEVC",
  ],
  [
    "hevc_not_given",
    "not_hdr",
    "The channel is in HDR, and this player didn’t say it can show HDR on this screen",
  ],
  [
    "hevc_not_given",
    "too_large",
    "The channel is HEVC, and its picture is larger than this player supports",
  ],
  [
    "hevc_not_given",
    "too_fast",
    "The channel is HEVC, and its bitrate is above the limit set for this player",
  ],
  ["hdr", "hdr10", "The video is HDR (HDR10), so its colors are converted to SDR"],
  ["hdr", "hlg", "The video is HDR (HLG), so its colors are converted to SDR"],
  [
    "reduced",
    undefined,
    "Converting 4K puts a heavy load on the server, so the picture is 720p at up to 30 frames a second",
  ],
  [
    "copy_unsafe",
    "parameter_sets",
    "Passing this stream through failed in the last hour: its video settings keep changing",
  ],
] as const)("says why an HEVC channel is changed for this player: %s %s", (code, value, text) => {
  expect(liveReasonText(t, { code, value })).toBe(text);
});

it("says of the sound of a channel that is made anew that this is routine", () => {
  expect(liveReasonText(t, { code: "audio_gaps" })).toBe(
    "The audio is converted so playback keeps going if live audio briefly drops out",
  );
});

it("shows a reason it does not know as itself", () => {
  expect(liveReasonText(t, { code: "hevc_not_given", value: "of_tomorrow" })).toBe(
    "Another reason (hevc_not_given)",
  );
});
