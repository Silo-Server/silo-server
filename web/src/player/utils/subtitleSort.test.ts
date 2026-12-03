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
  show_forced: boolean;
  audio_language: string | null;
  track_signature?: PlayerSubtitleTrackSignature;
  tracks: ConformanceTrack[];
  expected_index: number | null;
}

const fixturePath = resolve(
  __dirname,
  "../../../../contracts/playback/subtitle-selection-conformance.json",
);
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
        preferredTrackSignature: tc.track_signature ?? null,
        audioLanguage: tc.audio_language,
        showForcedSubtitles: tc.show_forced,
      });

      expect(got).toBe(tc.expected_index);
    });
  }
});
