import type { ComponentProps } from "react";
import { duration } from "@/components/wrapped/wrappedFormat";
import { TitleList, HighlightPair } from "@/components/wrapped/WrappedHighlights";
import type WrappedStory from "@/components/wrapped/WrappedStory";
import type { AdminInsightsActivity, AdminInsightsTitles } from "@/hooks/queries/admin/insights";
import { numberText, type Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatDate, formatTime } from "@/lib/datetime";

type ServerCopy = NonNullable<ComponentProps<typeof WrappedStory>["server"]>;

function rankedTitles(rows: AdminInsightsTitles["movies"] = []) {
  return rows
    .filter((row) => row.watch_seconds > 0 && row.title.trim())
    .slice(0, 3)
    .map(({ title, year, watch_seconds, episodes }) => ({
      title,
      year: year ?? undefined,
      watch_seconds,
      episodes,
    }));
}

export function serverWrappedScenes(
  activity: AdminInsightsActivity,
  titles: AdminInsightsTitles | undefined,
  activeProfiles: number,
  t: Translate,
) {
  const scenes: NonNullable<ServerCopy["scenes"]> = {};
  const { summary } = activity;
  const movies = summary.movies
    ? t("web.admin.insights.wrapped.moviePlays", { count: summary.movies })
    : "";
  const episodes = summary.episodes
    ? t("web.admin.insights.wrapped.episodePlays", { count: summary.episodes })
    : "";
  if (movies || episodes) {
    scenes.mix = (
      <HighlightPair
        heading={t("web.admin.insights.wrapped.mix")}
        first={movies}
        second={episodes}
        note={t("web.admin.insights.wrapped.mixNote")}
      />
    );
  }
  if (titles?.sort === "watch_time") {
    const films = rankedTitles(titles.movies);
    const shows = rankedTitles(titles.shows);
    if (films.length)
      scenes.topMovies = (
        <TitleList heading={t("web.admin.insights.wrapped.topMovies")} items={films} />
      );
    if (shows.length)
      scenes.topShows = (
        <TitleList heading={t("web.admin.insights.wrapped.topShows")} items={shows} />
      );
  }

  // Insights rolls up stream samples by UTC date, even on a local-time window.
  const days = activity.peak_streams?.length;
  const at = summary.peak_concurrent_at;
  if (days && summary.peak_concurrent_streams > 0) {
    scenes.peak = (
      <>
        <h2>{t("web.admin.insights.wrapped.peak")}</h2>
        <strong className="wr-stat">
          {t("web.admin.insights.wrapped.peakStreams", { count: summary.peak_concurrent_streams })}
        </strong>
        {at && (
          <p>
            {joinList([
              formatDate(at.slice(0, 10), "medium"),
              formatTime(at, { timeZone: "UTC", timeZoneName: "short" }),
            ])}
          </p>
        )}
        <small>{t("web.admin.insights.wrapped.peakCoverage", { count: days })}</small>
      </>
    );
  }

  const busiest = activity.heatmap
    ?.filter((cell) => cell.watch_seconds > 0)
    .sort(
      (a, b) =>
        b.watch_seconds - a.watch_seconds || a.day_of_week - b.day_of_week || a.hour - b.hour,
    )[0];
  if (busiest) {
    // The heatmap already uses the selected zone. Anchor Monday to a known
    // UTC Monday to format a weekday and clock hour without shifting either.
    const hour = Date.UTC(2024, 0, 1 + busiest.day_of_week, busiest.hour);
    scenes.busiest = (
      <>
        <h2>{t("web.admin.insights.wrapped.busiest")}</h2>
        <strong className="wr-stat">
          {formatTime(hour, { weekday: "long", timeZone: "UTC" })}
        </strong>
        <p>
          {t("web.admin.insights.wrapped.busiestNote", {
            duration: duration(busiest.watch_seconds),
          })}
        </p>
      </>
    );
  }
  return {
    scenes,
    stats: {
      movies: {
        value: numberText(summary.movies),
        label: t("web.admin.insights.wrapped.cardMoviePlays"),
      },
      episodes: {
        value: numberText(summary.episodes),
        label: t("web.admin.insights.wrapped.cardEpisodePlays"),
      },
      activity: {
        value: numberText(activeProfiles),
        label: t("web.admin.insights.people.kpi.activeProfiles"),
      },
      record: scenes.peak
        ? {
            value: numberText(summary.peak_concurrent_streams),
            label: t("web.admin.insights.wrapped.peak"),
          }
        : undefined,
    },
  };
}
