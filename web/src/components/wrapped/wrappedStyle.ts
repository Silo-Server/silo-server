import type { V2Result } from "@/api/v2/request";

type Personal = V2Result<"GET /api/v2/history/wrapped">;

const HOUR = 60 * 60;

// Each habit scores 1 when it is strong enough to count. Scores stop
// at 2, so one extreme habit doesn't win every year for heavy viewers. On a
// tie the earlier, less common habit wins.
function habits(report: Personal) {
  const { watch_seconds, movies, episodes, rewatch, decade, episode_run, top_series } = report;
  const { series = 0, series_sampled: sampled = 0 } = report;
  const topSeries = top_series?.[0]?.watch_seconds ?? 0;
  return [
    ["rewatcher", (rewatch?.watches ?? 0) / 3],
    ["premiere", (report.premiere_episodes ?? 0) / 15],
    ["season", (report.season_title?.episodes ?? 0) / 8],
    ["oldSoul", decade && decade < 2000 && movies + episodes >= 10 ? 1.5 : 0],
    ["cinephile", movies > episodes ? movies / 25 : 0],
    ["loyalist", topSeries >= 10 * HOUR ? topSeries / watch_seconds / 0.3 : 0],
    ["sampler", series >= 10 ? sampled / series / 0.4 : 0],
    ["binger", (episode_run?.episodes ?? 0) / 6],
    ["ritual", (report.longest_streak ?? 0) / 10],
  ] as const;
}

export type WatchingStyle = ReturnType<typeof habits>[number][0] | "explorer";

export function watchingStyle(report: Personal): WatchingStyle | null {
  if (report.watch_seconds < 5 * HOUR) return null;
  let style: WatchingStyle = "explorer";
  let best = 0;
  for (const [habit, score] of habits(report)) {
    const capped = Math.min(score, 2);
    if (capped >= 1 && capped > best) {
      style = habit;
      best = capped;
    }
  }
  return style;
}

/** The title a style is about. The others describe the whole poster wall. */
export function styleTitle(style: WatchingStyle, report: Personal) {
  switch (style) {
    case "rewatcher":
      return report.rewatch;
    case "premiere":
      return report.premiere_title;
    case "season":
      return report.season_title;
    case "binger":
      return report.episode_run;
    case "loyalist":
      return report.top_series?.[0];
    case "oldSoul":
      return report.decade_title;
    default:
      return undefined;
  }
}
