import type { V2Result } from "@/api/v2/request";
import { numberText, useT, type Translate } from "@/i18n";
import { Poster } from "./WrappedHighlights";
import { dayCount, duration } from "./wrappedFormat";
import { wallTitles } from "./wrappedArt";
import type { WatchingStyle } from "./wrappedStyle";
import "./watchingStyleScene.css";

type Personal = V2Result<"GET /api/v2/history/wrapped">;

function proof(style: WatchingStyle, report: Personal, t: Translate) {
  const { rewatch, episode_run: run, top_series } = report;
  const series = top_series?.[0];
  switch (style) {
    case "rewatcher":
      return t("web.wrapped.style.rewatcher.proof", {
        title: rewatch?.title ?? "",
        count: rewatch?.watches ?? 0,
      });
    case "binger":
      return t("web.wrapped.style.binger.proof", {
        title: run?.title ?? "",
        count: run?.episodes ?? 0,
      });
    case "premiere":
      return t("web.wrapped.style.premiere.proof", { count: report.premiere_episodes ?? 0 });
    case "season":
      return t("web.wrapped.style.season.proof", {
        title: report.season_title?.title ?? "",
        count: report.season_title?.episodes ?? 0,
        days: dayCount(report.season_days ?? 0),
      });
    case "sampler":
      return t("web.wrapped.style.sampler.proof", {
        count: report.series_sampled ?? 0,
        total: numberText(report.series ?? 0),
      });
    case "ritual":
      return t("web.wrapped.style.ritual.proof", { count: report.longest_streak ?? 0 });
    case "loyalist":
      return t("web.wrapped.style.loyalist.proof", {
        title: series?.title ?? "",
        duration: duration(series?.watch_seconds ?? 0),
      });
    case "cinephile":
      return t("web.wrapped.style.cinephile.proof", { count: report.movies });
    case "oldSoul":
      return t("web.wrapped.style.oldSoul.proof", {
        decade: t("web.wrapped.decade", { year: numberText(report.decade ?? 0) }),
      });
    case "explorer":
      return t("web.wrapped.style.explorer.proof", { count: report.movies + report.episodes });
  }
}

export function WatchingStyleScene({ style, report }: { style: WatchingStyle; report: Personal }) {
  const t = useT();
  const posters = wallTitles(report);
  return (
    <div className="wr-style">
      <div>
        <h2>{t("web.wrapped.style.heading")}</h2>
        <strong className="wr-stat">{t(`web.wrapped.style.${style}.name`)}</strong>
        <p className="wr-proof">{proof(style, report, t)}</p>
        <p>{t(`web.wrapped.style.${style}.tease`)}</p>
      </div>
      {posters.length >= 3 && (
        <div className="wr-wall">
          {posters.map((item) => (
            <Poster key={item.poster_url} item={item} optional />
          ))}
        </div>
      )}
    </div>
  );
}
