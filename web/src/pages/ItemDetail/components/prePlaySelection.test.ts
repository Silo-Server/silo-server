import { describe, expect, it } from "vitest";
import { buildPrePlaySubtitleCandidates } from "./prePlaySelection";

describe("buildPrePlaySubtitleCandidates", () => {
  // The selection's language is saved as the series' subtitle language, which
  // the server only accepts as a language tag or empty (#6131).
  it("saves no language for a track that has none", () => {
    const sections = buildPrePlaySubtitleCandidates(
      [
        { index: 2, language: "fr", codec: "srt", external: true, file_name: "Movie.fr.srt" },
        { index: 3, codec: "srt", external: true, file_name: "Movie.srt" },
        { index: 0, language: " ", codec: "subrip" },
      ],
      [
        {
          id: 7,
          media_file_id: 1,
          provider: "opensubtitles",
          language: "",
          format: "srt",
          release_name: "Movie.2020",
          score: 1,
          hearing_impaired: false,
          created_at: "2026-01-01T00:00:00Z",
        },
      ],
    );

    const languageByLabel = Object.fromEntries(
      sections.all.map((candidate) => [candidate.selection.label, candidate.selection.language]),
    );
    expect(languageByLabel).toEqual({
      "Movie.fr.srt": "fr",
      "Movie.srt": "",
      "Subtitle 1": "",
      "Movie.2020 (opensubtitles)": "",
    });
  });
});
