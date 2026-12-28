import { expect, it } from "vitest";
import { watchingStyle } from "./wrappedStyle";

type Report = Parameters<typeof watchingStyle>[0];
const HOUR = 3600;

function style(habits: Partial<Report>) {
  const report = { watch_seconds: 100 * HOUR, movies: 10, episodes: 50, ...habits };
  return watchingStyle(report as Report);
}
const series = (hours: number) => [
  { title: "Series", kind: "series" as const, watch_seconds: hours * HOUR },
];
const run = (episodes: number) => ({ title: "Series", kind: "series" as const, episodes });
const rewatch = (watches: number) => ({ title: "Movie", kind: "movie" as const, watches });

it("picks the style from the habit that stands out most", () => {
  expect(style({ longest_streak: 9, episode_run: run(5), top_series: series(29) })).toBe(
    "explorer",
  );
  expect(style({ longest_streak: 10 })).toBe("ritual");
  expect(style({ longest_streak: 11, episode_run: run(9) })).toBe("binger");
  expect(style({ top_series: series(30) })).toBe("loyalist");
  expect(style({ movies: 30, episodes: 3 })).toBe("cinephile");
  expect(style({ decade: 1990 })).toBe("oldSoul");
  expect(style({ premiere_episodes: 15 })).toBe("premiere");
  expect(style({ season_title: run(8) })).toBe("season");
  expect(style({ series: 20, series_sampled: 9 })).toBe("sampler");
  expect(style({ series: 4, series_sampled: 4 })).toBe("explorer");
  // A daily viewer's long streak must not hide a rarer habit.
  expect(style({ longest_streak: 200, rewatch: rewatch(6) })).toBe("rewatcher");
});

it("gives no style or an emphatic one on very little viewing", () => {
  expect(style({ watch_seconds: 4 * HOUR, longest_streak: 20 })).toBeNull();
  expect(style({ watch_seconds: 6 * HOUR, top_series: series(6) })).toBe("explorer");
  expect(style({ movies: 2, episodes: 0, decade: 1980 })).toBe("explorer");
});
