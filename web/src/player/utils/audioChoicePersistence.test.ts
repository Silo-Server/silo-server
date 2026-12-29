import { describe, expect, it } from "vitest";
import type { PlayerAudioTrack } from "../types";
import { audioPickIndexOn } from "./audioChoicePersistence";

describe("audioPickIndexOn", () => {
  const english = { language: "en", codec: "aac" };
  const spanish = { language: "es", codec: "aac" };
  const titled = (title: string) => ({ ...english, title });
  const untagged = { codec: "aac" };
  const untaggedSurround = { language: "und", codec: "ac3" };

  it.each<[string, PlayerAudioTrack[], PlayerAudioTrack[], number | null]>([
    ["keeps a pick between identical tracks", [english, english], [english, english], 1],
    [
      "ignores the case of a title, as the server does",
      [titled("English"), titled("English")],
      [titled("english"), titled("english")],
      1,
    ],
    [
      "matches two spellings of one language",
      [english, english],
      [
        { language: "eng", codec: "aac" },
        { language: "eng", codec: "aac" },
      ],
      1,
    ],
    [
      "follows a moved track marked und to one with no tag",
      [english, { language: "und", codec: "aac" }],
      [untagged, english],
      0,
    ],
    [
      "leaves a tagged track that moved to the server",
      [spanish, english],
      [english, spanish],
      null,
    ],
    [
      "follows an untagged track that moved",
      [untagged, untaggedSurround],
      [untaggedSurround, untagged],
      0,
    ],
    [
      "keeps the position of an untagged track",
      [untagged, untagged],
      [untagged, untaggedSurround],
      1,
    ],
    [
      "leaves an untagged pick on a tagged track to the server",
      [english, untagged],
      [english, spanish],
      null,
    ],
    [
      "leaves a track with only its codec unknown to the server",
      [english, {}],
      [english, {}],
      null,
    ],
    ["keeps a pick on a file with no codecs recorded", [{}, {}], [{}, {}], 1],
  ])("%s", (_name, picked, other, expected) => {
    const versions = [
      { file_id: 7, audio_tracks: picked },
      { file_id: 99, audio_tracks: other },
    ];
    expect(audioPickIndexOn(99, { fileId: 7, index: 1 }, versions)).toBe(expected);
  });
});
