import { describe, expect, it } from "vitest";
import type { EpisodeListItem } from "@/api/types";
import { groupMissingRuns, splitUnavailableEpisodes, unavailableArtwork } from "./upcomingEpisodes";

function episode(over: Partial<EpisodeListItem>): EpisodeListItem {
  return {
    content_id: "episode:x",
    season_number: 1,
    episode_number: 1,
    title: "",
    air_date: null,
    still_url: "",
    still_thumbhash: "",
    ...over,
  } as EpisodeListItem;
}

// 2026-12-08, 23:30 local time: late in the day still counts as that day.
const today = new Date(2026, 11, 8, 23, 30);

describe("splitUnavailableEpisodes", () => {
  it("files episodes airing today or later as upcoming and earlier ones as missing", () => {
    const { upcoming, missing } = splitUnavailableEpisodes(
      [
        episode({ content_id: "aired", air_date: "2026-11-29" }),
        episode({ content_id: "yesterday", air_date: "2026-12-07" }),
        episode({ content_id: "today", air_date: "2026-12-08" }),
        episode({ content_id: "later", air_date: "2027-01-03" }),
        episode({ content_id: "undated", air_date: null }),
      ],
      [],
      today,
    );
    expect(upcoming.map((e) => e.content_id)).toEqual(["today", "later"]);
    expect(missing.map((e) => e.content_id)).toEqual(["aired", "yesterday"]);
  });

  it("leaves out an episode the season already lists with a file", () => {
    const { upcoming, missing } = splitUnavailableEpisodes(
      [
        episode({ content_id: "early", air_date: "2026-12-20" }),
        episode({ content_id: "found", air_date: "2026-11-01" }),
        // A multi-episode file's row plays this one too.
        episode({ content_id: "spanned", air_date: "2026-11-08" }),
      ],
      [
        episode({ content_id: "early" }),
        episode({
          content_id: "found",
          spanned_episodes: [{ content_id: "spanned", episode_number: 2, title: "" }],
        }),
      ],
      today,
    );
    expect(upcoming).toEqual([]);
    expect(missing).toEqual([]);
  });
});

describe("unavailableArtwork", () => {
  it("uses the episode's own still first", () => {
    const ep = episode({ still_url: "/still.webp", still_is_episode_still: true });
    expect(unavailableArtwork(ep, "/season.webp", "/series.webp")).toMatchObject({
      kind: "still",
      url: "/still.webp",
    });
  });

  it("skips series artwork standing in for a still and falls back to the season poster", () => {
    const ep = episode({ still_url: "/backdrop.webp", still_is_episode_still: false });
    expect(unavailableArtwork(ep, "/season.webp", "/series.webp")).toMatchObject({
      kind: "season",
      url: "/season.webp",
    });
  });

  it("falls back to the show poster, then to a blank card", () => {
    expect(unavailableArtwork(episode({}), "", "/series.webp")).toMatchObject({
      kind: "series",
      url: "/series.webp",
    });
    expect(unavailableArtwork(episode({}), "", "")).toEqual({ kind: "blank" });
  });

  it("skips the episode's own still when the profile hides unwatched episode images", () => {
    const ep = episode({ still_url: "/still.webp", still_is_episode_still: true });
    expect(
      unavailableArtwork(ep, "/season.webp", "/series.webp", { hideStills: true }),
    ).toMatchObject({
      kind: "season",
      url: "/season.webp",
    });
    expect(unavailableArtwork(ep, "", "", { hideStills: true })).toEqual({ kind: "blank" });
  });
});

describe("groupMissingRuns", () => {
  const missingEp = (n: number) => episode({ content_id: `m${n}`, episode_number: n });
  const shape = (groups: ReturnType<typeof groupMissingRuns>) =>
    groups.map((g) =>
      g.kind === "stack"
        ? `stack ${g.episodes[0].episode_number}-${g.episodes[g.episodes.length - 1]?.episode_number}`
        : `single ${g.episode.episode_number}`,
    );

  it("stacks more than three missing episodes in a row and keeps shorter runs as single cards", () => {
    const missing = [2, 3, 4, 10, 11, 13, 14, 15, 16, 17].map(missingEp);
    const groups = groupMissingRuns(missing, [1, 5, 9, 12]);
    expect(shape(groups)).toEqual([
      "single 2",
      "single 3",
      "single 4",
      "single 10",
      "single 11",
      "stack 13-17",
    ]);
  });

  it("treats a run as broken only by an episode shown between them, not by numbering gaps", () => {
    const missing = [101, 102, 150, 199, 200].map(missingEp);
    expect(shape(groupMissingRuns(missing, [100, 201]))).toEqual(["stack 101-200"]);
  });
});
