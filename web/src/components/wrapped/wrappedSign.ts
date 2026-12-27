import type { V2Result } from "@/api/v2/request";

type Personal = V2Result<"GET /api/v2/history/wrapped">;

const HOUR = 60 * 60;

// Each habit scores 1 when it is strong enough to earn its sign. Scores stop
// at 2, so one extreme habit doesn't win every year for heavy viewers. On a
// tie the earlier, less common habit wins.
function habits(report: Personal) {
  const { watch_seconds, movies, episodes, rewatch, decade, episode_run, top_series } = report;
  const topSeries = top_series?.[0]?.watch_seconds ?? 0;
  return [
    ["rewatcher", (rewatch?.watches ?? 0) / 3],
    ["oldSoul", decade && decade < 2000 && movies + episodes >= 10 ? 1.5 : 0],
    ["cinephile", movies > episodes ? movies / 25 : 0],
    ["loyalist", topSeries >= 10 * HOUR ? topSeries / watch_seconds / 0.3 : 0],
    ["binger", (episode_run?.episodes ?? 0) / 6],
    ["ritual", (report.longest_streak ?? 0) / 10],
  ] as const;
}

export type WatchingSign = ReturnType<typeof habits>[number][0] | "explorer";
export type WatchingMoon = "dawn" | "day" | "evening" | "night";

export function watchingSign(report: Personal): WatchingSign | null {
  if (report.watch_seconds < 5 * HOUR) return null;
  let sign: WatchingSign = "explorer";
  let best = 0;
  for (const [habit, score] of habits(report)) {
    const capped = Math.min(score, 2);
    if (capped >= 1 && capped > best) {
      sign = habit;
      best = capped;
    }
  }
  return sign;
}

export function watchingMoon(hour: number): WatchingMoon {
  if (hour < 5 || hour >= 22) return "night";
  if (hour < 12) return "dawn";
  return hour < 17 ? "day" : "evening";
}
