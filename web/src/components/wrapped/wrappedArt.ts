import type { V2Result } from "@/api/v2/request";

type Personal = V2Result<"GET /api/v2/history/wrapped">;
export type WrappedTitle = NonNullable<Personal["first_title"]>;

/** Every title in the report once, most watched first. */
export function reportTitles(report: Personal) {
  const titles = [
    ...(report.top_series ?? []),
    ...(report.top_movies ?? []),
    ...(report.monthly_winners ?? []),
    report.episode_run,
    report.rewatch,
    report.first_title,
    report.latest_title,
  ]
    .filter((item): item is WrappedTitle => !!item)
    .sort((a, b) => (b.watch_seconds ?? 0) - (a.watch_seconds ?? 0));
  // The same title can also appear with its time for a month or a single day.
  const seen = new Set<string>();
  return titles.filter((item) => {
    const key = [item.kind, item.title, item.year].join("|");
    return !seen.has(key) && !!seen.add(key);
  });
}

/** The posters beside the watching style. */
export function wallTitles(report: Personal) {
  return reportTitles(report)
    .filter((item) => item.poster_url)
    .slice(0, 6);
}
