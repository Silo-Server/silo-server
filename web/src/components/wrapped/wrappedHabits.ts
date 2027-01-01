import type { V2Result } from "@/api/v2/request";
import { numberText, type Translate } from "@/i18n";
import type { WrappedTitle } from "./wrappedArt";
import { dayCount, duration, weekdayName } from "./wrappedFormat";

type Personal = V2Result<"GET /api/v2/history/wrapped">;
export interface Habit {
  id: string;
  label: string;
  line: string;
  /** Large text for a habit without a poster. */
  figure?: string;
  item?: WrappedTitle;
}

export function viewingHabits(report: Personal, t: Translate) {
  const { premiere_title: premiere, season_title: season } = report;
  const habits: Habit[] = [];
  if (premiere && (premiere.episodes ?? 0) >= 2)
    habits.push({
      id: "premiere",
      label: t("web.wrapped.habits.premiere.label"),
      line: t("web.wrapped.habits.premiere.line", {
        title: premiere.title,
        count: premiere.episodes ?? 0,
      }),
      item: premiere,
    });
  if (season)
    habits.push({
      id: "season",
      label: t("web.wrapped.habits.season.label"),
      line: t("web.wrapped.habits.season.line", {
        title: season.title,
        season: numberText(report.season_number ?? 0),
        count: season.episodes ?? 0,
        days: dayCount(report.season_days ?? 0),
      }),
      item: season,
    });
  if (report.weekday)
    habits.push({
      id: "weekday",
      label: t("web.wrapped.habits.weekday.label"),
      line: t("web.wrapped.habits.weekday.line", {
        day: weekdayName(report.weekday),
        duration: duration(report.weekday_seconds ?? 0),
      }),
      figure: weekdayName(report.weekday),
    });
  if ((report.series_sampled ?? 0) >= 5)
    habits.push({
      id: "sampler",
      label: t("web.wrapped.habits.sampler.label"),
      line: t("web.wrapped.habits.sampler.line", {
        count: report.series_sampled ?? 0,
        total: numberText(report.series ?? 0),
      }),
      figure: numberText(report.series_sampled ?? 0),
    });
  return habits;
}
