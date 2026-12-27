import { useRef, useEffect, useState, type ReactNode, type KeyboardEvent } from "react";
import { ArrowLeft, ArrowRight, ArrowUpRight, ChevronDown, RotateCcw, X } from "lucide-react";

import type { V2Result } from "@/api/v2/request";
import { numberText, useT, type Translate } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { formatDate } from "@/lib/datetime";
import { duration } from "./wrappedFormat";
import { WrappedFinale } from "./WrappedFinale";
import type { CardStats } from "./wrappedCard";
import { TitleList, HighlightPair, TitleFeature, Streak, Rhythm } from "./WrappedHighlights";
import { Reel } from "./WrappedReel";
import { WatchingSignScene } from "./WatchingSign";
import { watchingSign } from "./wrappedSign";
import "./wrappedBrand.css";
import "./wrapped.css";

type Personal = V2Result<"GET /api/v2/history/wrapped"> & { kind: "personal" };
type Server = Pick<Personal, "watch_seconds" | "months" | "estimated"> & {
  kind: "server";
  profiles: { profile_name: string; username: string; watch_seconds: number }[];
  peopleHref: string;
};
export type WrappedReport = Personal | Server;

const serverSceneIds = ["mix", "topMovies", "topShows", "peak", "busiest"] as const;

export interface ServerStory {
  title: string;
  coverage: string;
  time: string;
  rhythm: string;
  profiles: string;
  audience: string;
  people: string;
  stats?: CardStats;
  scenes?: Partial<Record<(typeof serverSceneIds)[number], ReactNode>>;
}

export interface WrappedControls {
  year: number;
  currentYear: number;
  tz: string;
  onYearChange: (year: number) => void;
  onClose: () => void;
}

interface StoryProps extends WrappedControls {
  server?: ServerStory;
  report?: WrappedReport;
  error: boolean;
  onRetry: () => void;
}

function Origins({ report }: { report: Personal }) {
  const t = useT();
  const events = report.imports.map(({ source, completed_at }) => ({
    date: completed_at,
    label: t("web.wrapped.imported", {
      provider:
        ({ plex: "Plex", jellyfin: "Jellyfin", emby: "Emby" } as Record<string, string>)[source] ??
        source,
    }),
  }));
  if (report.first_watched_at)
    events.push({ date: report.first_watched_at, label: t("web.wrapped.first") });
  return (
    <>
      <div className="wr-sun" aria-hidden="true" />
      <h2>{t("web.wrapped.origins")}</h2>
      <ol className="wr-events">
        {events
          .sort((a, b) => a.date.localeCompare(b.date))
          .map(({ date, label }) => (
            <li key={label}>
              <span>{label}</span>
              <strong>{formatDate(date, "medium")}</strong>
            </li>
          ))}
      </ol>
    </>
  );
}

function Time({ report, server }: { report: WrappedReport; server?: ServerStory }) {
  const t = useT();
  return (
    <>
      <Reel />
      <div className="wr-lead">
        {report.watch_seconds > 0 ? (
          <>
            <h2>{server?.time ?? t("web.wrapped.time")}</h2>
            <strong className="wr-runtime">{duration(report.watch_seconds)}</strong>
            <p>
              {report.kind === "personal"
                ? t("web.wrapped.days", { count: report.active_days })
                : server?.profiles}
            </p>
            <small>{server?.coverage ?? t("web.wrapped.coverage")}</small>
            {report.estimated && <small>{t("web.wrapped.estimated")}</small>}
          </>
        ) : (
          <h2>{t("web.wrapped.empty")}</h2>
        )}
      </div>
    </>
  );
}

function Audience({
  report,
  server,
  onClose,
}: {
  report: Server;
  server: ServerStory;
  onClose: () => void;
}) {
  return (
    <>
      <h2>{server.audience}</h2>
      <ol className="wr-people">
        {report.profiles.map((profile, i) => (
          <li key={i}>
            <bdi>{profile.profile_name}</bdi>
            <bdi>{profile.username}</bdi>
            <strong>{duration(profile.watch_seconds)}</strong>
          </li>
        ))}
      </ol>
      <a href={report.peopleHref} onClick={onClose}>
        {server.people} <ArrowUpRight aria-hidden="true" />
      </a>
    </>
  );
}

type AddScene = (id: string, body: ReactNode) => void;

function personalStats(report: Personal, t: Translate): CardStats {
  return {
    movies: { value: numberText(report.movies), label: t("web.catalog.mediaType.movies") },
    episodes: { value: numberText(report.episodes), label: t("web.catalog.mediaType.episodes") },
    activity: { value: numberText(report.active_days), label: t("web.wrapped.cardDays") },
    record: report.longest_streak
      ? {
          value: new Intl.NumberFormat(formatLocale(), {
            style: "unit",
            unit: "day",
            unitDisplay: "long",
          }).format(report.longest_streak),
          label: t("web.wrapped.streak"),
        }
      : undefined,
  };
}

function addPersonalScenes(add: AddScene, report: Personal, t: Translate) {
  const movies = report.movies ? t("web.wrapped.movies", { count: report.movies }) : "";
  const episodes = report.episodes ? t("web.wrapped.episodes", { count: report.episodes }) : "";
  const { first_title: first, latest_title: latest, episode_run: run, rewatch } = report;
  if (first)
    add(
      "firstTitle",
      <TitleFeature heading={t("web.wrapped.firstTitle")} item={first}>
        {first.day && <p>{formatDate(first.day, "medium")}</p>}
      </TitleFeature>,
    );
  if (movies || episodes)
    add(
      "mix",
      <HighlightPair
        heading={t("web.wrapped.mix")}
        first={movies}
        second={episodes}
        note={t("web.wrapped.mixNote")}
      />,
    );
  if (report.top_series?.length)
    add("topShows", <TitleList heading={t("web.wrapped.topShows")} items={report.top_series} />);
  if (report.top_movies?.length)
    add("topMovies", <TitleList heading={t("web.wrapped.topMovies")} items={report.top_movies} />);
  if (run?.episodes)
    add(
      "episodeRun",
      <TitleFeature heading={t("web.wrapped.episodeRun")} item={run}>
        <p>{t("web.wrapped.episodes", { count: run.episodes })}</p>
        {run.day && <p>{formatDate(run.day, "medium")}</p>}
      </TitleFeature>,
    );
  if (rewatch?.watches)
    add(
      "rewatch",
      <TitleFeature heading={t("web.wrapped.rewatch")} item={rewatch}>
        <p>{t("web.wrapped.watches", { count: rewatch.watches })}</p>
      </TitleFeature>,
    );
  if (report.actor && report.actor_titles)
    add(
      "actor",
      <>
        <div className="wr-spotlight" aria-hidden="true" />
        <h2>{t("web.wrapped.actor")}</h2>
        <strong className="wr-stat">
          <bdi>{report.actor}</bdi>
        </strong>
        <p>{t("web.wrapped.actorTitles", { count: report.actor_titles })}</p>
      </>,
    );
  if (report.genre || report.decade)
    add(
      "taste",
      <HighlightPair
        heading={t("web.wrapped.taste")}
        first={report.genre ?? ""}
        second={report.decade ? t("web.wrapped.decade", { year: numberText(report.decade) }) : ""}
      />,
    );
  if ((report.longest_streak ?? 0) > 1) add("streak", <Streak report={report} />);
  add(
    "rhythm",
    <Rhythm
      months={report.months}
      winners={report.monthly_winners}
      heading={t("web.wrapped.rhythm")}
      busiestDay={report.busiest_day}
      busiestSeconds={report.busiest_day_seconds}
    />,
  );
  if (
    latest &&
    (!first ||
      latest.day !== first.day ||
      latest.title !== first.title ||
      latest.year !== first.year ||
      latest.kind !== first.kind)
  )
    add(
      "latestTitle",
      <TitleFeature heading={t("web.wrapped.latestTitle")} item={latest}>
        {latest.day && <p>{formatDate(latest.day, "medium")}</p>}
      </TitleFeature>,
    );
}

function addServerScenes(add: AddScene, report: Server, server: ServerStory, onClose: () => void) {
  if (report.profiles.length)
    add("audience", <Audience report={report} server={server} onClose={onClose} />);
  for (const id of serverSceneIds) add(id, server.scenes?.[id]);
  add("rhythm", <Rhythm months={report.months} heading={server.rhythm} />);
}

function scenesFor(
  { report, server, year, onClose }: Pick<StoryProps, "report" | "server" | "year" | "onClose">,
  t: Translate,
) {
  const scenes: { id: string; body: ReactNode }[] = [];
  if (!report) return scenes;
  const add: AddScene = (id, body) => {
    if (body) scenes.push({ id, body });
  };
  add("time", <Time report={report} server={server} />);
  if (report.kind === "personal" && (report.first_watched_at || report.imports.length))
    add("origins", <Origins report={report} />);
  if (report.watch_seconds <= 0) return scenes;

  if (report.kind === "personal") addPersonalScenes(add, report, t);
  else if (server) addServerScenes(add, report, server, onClose);

  const sign = report.kind === "personal" ? watchingSign(report) : null;
  if (report.kind === "personal" && sign)
    add("sign", <WatchingSignScene sign={sign} report={report} />);
  const stats = report.kind === "personal" ? personalStats(report, t) : server?.stats;
  add(
    "finale",
    stats && (
      <WrappedFinale
        year={year}
        heading={server?.time ?? t("web.wrapped.time")}
        runtime={duration(report.watch_seconds)}
        stats={stats}
        months={report.months}
        sign={sign ? t(`web.wrapped.signs.${sign}.name`) : undefined}
        estimate={report.estimated ? t("web.wrapped.estimated") : undefined}
      />
    ),
  );
  return scenes;
}

export default function WrappedStory({
  server,
  year,
  currentYear,
  tz,
  onYearChange,
  onClose,
  report,
  error,
  onRetry,
}: StoryProps) {
  const t = useT();
  const [index, setIndex] = useState(0);
  const root = useRef<HTMLDivElement>(null);
  // Radix initially focuses the dialog while the story chunk loads.
  useEffect(() => {
    root.current?.focus({ preventScroll: true });
  }, []);
  const scenes = scenesFor({ report, server, year, onClose }, t);
  const current = Math.min(index, Math.max(0, scenes.length - 1));
  const last = current === scenes.length - 1;
  const scene = scenes[current];
  function navigate(to: number) {
    // Moving off a focused link or disabling Previous can send focus outside the dialog.
    if (to === 0 || root.current?.querySelector(".wr-stage :focus")) {
      root.current?.focus({ preventScroll: true });
    }
    const dialog = root.current?.closest('[role="dialog"]');
    if (dialog && to !== current) dialog.scrollTop = 0;
    setIndex(to);
  }
  function keys(e: KeyboardEvent<HTMLDivElement>) {
    if (e.target instanceof HTMLSelectElement || e.metaKey || e.ctrlKey || e.altKey) return;
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    e.stopPropagation();
    const next = (e.key === "ArrowRight") !== e.currentTarget.matches(":dir(rtl)");
    navigate(Math.max(0, Math.min(scenes.length - 1, current + (next ? 1 : -1))));
  }
  return (
    <div
      className="wr-story"
      ref={root}
      tabIndex={-1}
      data-scene={scene?.id ?? "time"}
      onKeyDown={keys}
    >
      <header>
        <strong>
          <img src="/silo-mark-flat.svg" width="10" height="32" alt="" />
          {server?.title ?? t("web.wrapped.title")}
        </strong>
        <label>
          <select
            aria-label={t("web.wrapped.year")}
            value={year}
            onChange={(e) => {
              setIndex(0);
              onYearChange(Number(e.target.value));
            }}
          >
            {[currentYear, currentYear - 1].map((y) => (
              <option key={y} value={y}>
                {numberText(y)}
              </option>
            ))}
          </select>
          <ChevronDown aria-hidden="true" />
        </label>
        <button type="button" onClick={onClose} aria-label={t("web.ui.close")}>
          <X />
        </button>
      </header>
      <div className="wr-stage" aria-live="polite" aria-atomic="true">
        <div className="wr-frame" key={scene?.id}>
          {error ? (
            <>
              <h2>{t("web.wrapped.error")}</h2>
              <button
                type="button"
                onClick={() => {
                  root.current?.focus({ preventScroll: true });
                  onRetry();
                }}
              >
                {t("common.retry")}
              </button>
            </>
          ) : report ? (
            scene?.body
          ) : (
            <p>{t("web.ui.loading")}</p>
          )}
        </div>
      </div>
      <footer>
        <bdi dir="ltr">
          {tz.split(/(\/)/).map((part, i) => (
            <span key={i}>
              {part}
              {part === "/" && <wbr />}
            </span>
          ))}
        </bdi>
        {scenes.length > 1 && (
          <>
            <div className="wr-progress">
              <span className="sr-only">
                {t("web.wrapped.step", { current: current + 1, total: scenes.length })}
              </span>
              {scenes.map((s, i) => (
                <i key={s.id} data-active={i <= current} />
              ))}
            </div>
            <button
              type="button"
              disabled={current === 0}
              onClick={() => navigate(current - 1)}
              aria-label={t("web.wrapped.previous")}
            >
              <ArrowLeft />
            </button>
            <button
              type="button"
              className="wr-next"
              onClick={() => navigate(last ? 0 : current + 1)}
              aria-label={last ? t("web.wrapped.replay") : t("web.wrapped.next")}
            >
              {last ? <RotateCcw /> : <ArrowRight />}
            </button>
          </>
        )}
      </footer>
    </div>
  );
}
