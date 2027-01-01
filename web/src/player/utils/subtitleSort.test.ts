// @vitest-environment node

import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import type { PlayerSubtitleInfo, PlayerSubtitleTrackSignature, SubtitleMode } from "../types";
import { resolveSubtitleAutoSelect } from "./subtitleSort";

interface ConformanceTrack {
  index: number;
  language?: string;
  codec?: string;
  source?: "embedded" | "external" | "downloaded";
  title?: string;
  forced?: boolean;
  hearing_impaired?: boolean;
  burn_in?: boolean;
  unplayable?: boolean;
}

interface ConformanceCase {
  name: string;
  mode: SubtitleMode;
  preferred_language: string | null;
  fallback_language?: string | null;
  show_forced: boolean;
  audio_language: string | null;
  track_signature?: PlayerSubtitleTrackSignature;
  tracks: ConformanceTrack[];
  expected_index: number | null;
}

const fixturePath = resolve(__dirname, "./subtitleSelectionConformance.json");
const fixture = JSON.parse(readFileSync(fixturePath, "utf8")) as { cases: ConformanceCase[] };

describe("resolveSubtitleAutoSelect conformance", () => {
  for (const tc of fixture.cases) {
    it(tc.name, () => {
      const tracks: PlayerSubtitleInfo[] = tc.tracks.map((track) => ({
        index: track.index,
        language: track.language ?? "",
        codec: track.codec,
        label: track.title ?? track.language ?? `Track ${track.index}`,
        source: track.source,
        forced: track.forced,
        hearing_impaired: track.hearing_impaired,
        burn_in_only: track.burn_in,
        url: "",
      }));

      const got = resolveSubtitleAutoSelect({
        mode: tc.mode,
        tracks,
        preferredLanguage: tc.preferred_language,
        fallbackLanguage: tc.fallback_language,
        preferredTrackSignature: tc.track_signature ?? null,
        audioLanguage: tc.audio_language,
        showForcedSubtitles: tc.show_forced,
      });

      expect(got).toBe(tc.expected_index);
    });
  }
});

describe("resolveSubtitleAutoSelect untagged signatures", () => {
  // The item page and watch route spell a track with no language "unknown";
  // playback inventory and other clients leave it empty. A saved signature in
  // either spelling names the same untagged track.
  const untagged = (language: string): PlayerSubtitleInfo[] => [
    { index: 0, language: "fr", codec: "srt", label: "Movie.fr.srt", source: "external", url: "" },
    { index: 1, language, codec: "srt", label: "Movie.srt", source: "external", url: "" },
  ];
  it.each([
    ["", "unknown"],
    ["unknown", ""],
  ])("matches a %j track to a %j signature", (trackLanguage, signatureLanguage) => {
    const got = resolveSubtitleAutoSelect({
      mode: "always",
      tracks: untagged(trackLanguage),
      preferredLanguage: "fr",
      preferredTrackSignature: {
        source: "external",
        language: signatureLanguage,
        codec: "srt",
        label: "Movie.srt",
      },
      audioLanguage: null,
      showForcedSubtitles: true,
    });
    expect(got).toBe(1);
  });
});

// Without a language there is nothing to choose by, so only Show forced
// subtitles decides. A picked None arrives as "", a language never set as null.
// Not shared cases: the apps change at their own pace.
it.each(
  (["auto", "always"] as const).flatMap((mode) =>
    [null, ""].flatMap((language) => [
      { mode, language, showForced: true, expected: 1 },
      { mode, language, showForced: false, expected: null },
    ]),
  ),
)("starts at most the audio's forced track without a language: %o", (tc) => {
  const track = { codec: "srt", label: "", source: "embedded", url: "" } as const;
  const selected = resolveSubtitleAutoSelect({
    mode: tc.mode,
    tracks: [
      { ...track, index: 0, language: "fr", forced: true },
      { ...track, index: 1, language: "ko", forced: true },
      { ...track, index: 2, language: "ko" },
    ],
    preferredLanguage: tc.language,
    audioLanguage: "ko",
    showForcedSubtitles: tc.showForced,
  });
  expect(selected).toBe(tc.expected);
});
