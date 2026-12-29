import { describe, expect, it } from "vitest";
import { indexOfEpisodeRow } from "./episodeRange";

describe("indexOfEpisodeRow", () => {
  const rows = [
    { seasonNumber: 1, episodeNumber: 3 },
    { seasonNumber: 1, episodeNumber: 4, episodeNumberEnd: 5 },
    { seasonNumber: 1, episodeNumber: 6 },
  ];
  it.each([
    ["an episode's own row", 3, 0],
    ["a later episode a multi-episode row plays", 5, 1],
    ["an episode no row holds", 7, -1],
  ])("%s", (_name, episode, want) => {
    expect(indexOfEpisodeRow(rows, 1, episode)).toBe(want);
  });
});
