import { expect, it } from "vitest";
import { watchingMoon, watchingSign } from "./wrappedSign";

type Report = Parameters<typeof watchingSign>[0];
const HOUR = 3600;

function sign(habits: Partial<Report>) {
  const report = { watch_seconds: 100 * HOUR, movies: 10, episodes: 50, ...habits };
  return watchingSign(report as Report);
}
const series = (hours: number) => [
  { title: "Series", kind: "series" as const, watch_seconds: hours * HOUR },
];
const run = (episodes: number) => ({ title: "Series", kind: "series" as const, episodes });
const rewatch = (watches: number) => ({ title: "Movie", kind: "movie" as const, watches });

it("reads the sign from the habit that stands out most", () => {
  expect(sign({ longest_streak: 9, episode_run: run(5), top_series: series(29) })).toBe("explorer");
  expect(sign({ longest_streak: 10 })).toBe("ritual");
  expect(sign({ longest_streak: 11, episode_run: run(9) })).toBe("binger");
  expect(sign({ top_series: series(30) })).toBe("loyalist");
  expect(sign({ movies: 30, episodes: 3 })).toBe("cinephile");
  expect(sign({ decade: 1990 })).toBe("oldSoul");
  // A daily viewer's long streak must not hide a rarer habit.
  expect(sign({ longest_streak: 200, rewatch: rewatch(6) })).toBe("rewatcher");
});

it("gives no sign or an emphatic one on very little viewing", () => {
  expect(sign({ watch_seconds: 4 * HOUR, longest_streak: 20 })).toBeNull();
  expect(sign({ watch_seconds: 6 * HOUR, top_series: series(6) })).toBe("explorer");
  expect(sign({ movies: 2, episodes: 0, decade: 1980 })).toBe("explorer");
});

it("keeps late starts in the night across midnight", () => {
  expect([21, 22, 0, 4, 5, 12, 17].map(watchingMoon)).toEqual([
    "evening",
    "night",
    "night",
    "night",
    "dawn",
    "day",
    "evening",
  ]);
});
