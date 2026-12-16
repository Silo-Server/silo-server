import { describe, expect, it } from "vitest";
import type { EpisodeListItem, Season } from "@/api/types";
import { episodeAirDateLabel } from "@/lib/episodeCardLabels";
import {
  episodePage,
  findEpisodes,
  rangeLabel,
  rowForEpisode,
  selectSeason,
} from "./seriesNavigation";

const season = (n: number): Season => ({
  content_id: "s" + n,
  season_number: n,
  is_specials: n === 0,
  title: "",
  overview: "",
  episode_count: 1,
  air_date: null,
  poster_url: "",
  poster_thumbhash: "",
});
const row = (n: number): EpisodeListItem => ({
  content_id: "e" + n,
  season_number: 1,
  episode_number: n,
  title: "",
  overview: "",
  air_date: null,
  runtime: 24,
  still_url: "",
  still_thumbhash: "",
  files: [],
});

describe("series navigation", () => {
  it("honors explicit specials and manual choices before the profile play target", () => {
    const seasons = [season(0), season(1), season(2)];
    expect(selectSeason(seasons, {}, undefined)?.season_number).toBe(1);
    expect(selectSeason(seasons, { play_season_number: 0 }, undefined)?.season_number).toBe(0);
    expect(selectSeason(seasons, { play_season_number: 2 }, 0)?.season_number).toBe(0);
    expect(selectSeason(seasons, { play_season_number: 2 }, 4)).toBeUndefined();
    expect(
      selectSeason(
        [{ ...season(0), play_content_id: "a" }, season(1)],
        { play_content_id: "a" },
        undefined,
      )?.season_number,
    ).toBe(0);
  });

  it("locates a folded episode by identity across a range boundary and gaps in numbering", () => {
    const rows = Array.from({ length: 51 }, (_, n) => row(n + 700));
    rows[50] = {
      ...row(810),
      episode_number_end: 811,
      spanned_episodes: [{ content_id: "second", episode_number: 811, title: "The Other Side" }],
    };
    expect(episodePage(rows, "e749")).toBe(0);
    expect(episodePage(rows, "second")).toBe(1);
    expect(rowForEpisode(rows, "second")).toBe(rows[50]);
    expect(rowForEpisode(rows, "removed")).toBeUndefined();
    for (const q of ["811", "S01E811", "other side"]) {
      expect(findEpisodes(rows, q).map((match) => match.content_id)).toEqual(["second"]);
    }
    expect(findEpisodes(rows, "750")).toHaveLength(0);
  });

  it("includes a missing stack at a page boundary without treating it as playable", () => {
    const rows = Array.from({ length: 49 }, (_, i) => row(i + 1));
    const stack = { key: "stack:e50", episode: row(50), last: row(74), node: null };
    const next = {
      ...row(75),
      episode_number_end: 76,
      spanned_episodes: [{ content_id: "second", episode_number: 76, title: "" }],
    };
    const slides = [...rows, stack, next];
    expect(episodePage(slides, "second")).toBe(1);
    expect(rangeLabel(slides, 0)).toBe("1–74");
    expect(rangeLabel(slides, 1)).toBe("75–76");
  });

  it("prefers the exact episode number while finding numbers in titles and displayed air dates", () => {
    const dated = { ...row(5), air_date: "1984-06-12" };
    const rows = [{ ...row(1), title: "1984" }, dated, row(1984)];
    const ids = (term: string) => findEpisodes(rows, term, "air_date").map((m) => m.content_id);
    expect(ids("1984")).toEqual(["e1984", "e1", "e5"]);
    expect(ids("E1984")).toEqual(["e1984"]);
    expect(ids(episodeAirDateLabel("air_date", dated.air_date)!)).toEqual(["e5"]);
  });
});
