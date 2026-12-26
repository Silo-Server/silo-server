import { useRef, useEffect, useState, type KeyboardEvent } from "react";
import {
  ArrowLeft,
  ArrowRight,
  ArrowUpRight,
  ChevronDown,
  Clapperboard,
  RotateCcw,
  X,
} from "lucide-react";

import type { V2Result } from "@/api/v2/request";
import { numberText, useT } from "@/i18n";
import { formatLocale, joinList } from "@/lib/appLocale";
import { formatDate } from "@/lib/datetime";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";
import "./wrapped.css";

type Personal = V2Result<"GET /api/v2/history/wrapped"> & { kind: "personal" };
type Server = Pick<Personal, "watch_seconds" | "months" | "estimated"> & {
  kind: "server";
  active_profiles: number;
  profiles: { profile_name: string; username: string; watch_seconds: number }[];
  peopleHref: string;
};
export type WrappedReport = Personal | Server;

interface StoryProps {
  server?: {
    title: string;
    coverage: string;
    time: string;
    rhythm: string;
    profiles: string;
    audience: string;
    people: string;
  };
  year: number;
  currentYear: number;
  tz: string;
  onYearChange: (year: number) => void;
  onClose: () => void;
  report?: WrappedReport;
  error: boolean;
  onRetry: () => void;
}

type Scene = "time" | "origins" | "rhythm" | "mix" | "audience" | "finale";

function scenesFor(report?: WrappedReport) {
  const scenes: Scene[] = ["time"];
  if (!report) return scenes;
  if (report.kind === "personal" && (report.first_watched_at || report.imports.length))
    scenes.push("origins");
  if (report.watch_seconds > 0) {
    scenes.push("rhythm");
    if (report.kind === "personal" && (report.movies || report.episodes)) scenes.push("mix");
    if (report.kind === "server" && report.profiles.length) scenes.push("audience");
    scenes.push("finale");
  }
  return scenes;
}

function duration(seconds: number) {
  if (seconds < 60) {
    return new Intl.NumberFormat(formatLocale(), {
      style: "unit",
      unit: "second",
      unitDisplay: "narrow",
    }).format(Math.ceil(seconds));
  }
  return formatRuntimeMinutes(Math.round(seconds / 60));
}

// A film reel with a leader that runs off the edge of the screen.
function Reel() {
  return (
    <svg className="wr-reel" aria-hidden="true" viewBox="0 0 600 600" fill="none">
      <path d="M300 560 Q440 560 520 395 T910 250" stroke="var(--hot)" strokeWidth="53" />
      <path
        d="M300 560 Q440 560 520 395 T910 250"
        stroke="var(--paper)"
        strokeDasharray="11 12"
        strokeWidth="10"
      />
      <g className="wr-spool">
        <circle cx="300" cy="300" r="275" fill="var(--hot)" />
        <circle
          cx="300"
          cy="300"
          r="257"
          stroke="var(--paper)"
          strokeWidth="13"
          strokeDasharray="3 7"
        />
        <circle cx="300" cy="300" r="235" fill="var(--ink)" />
        {Array.from({ length: 6 }, (_, i) => (
          <g key={i} transform={`rotate(${60 * i} 300 300)`}>
            <circle cx="300" cy="148" r="65" fill="var(--paper)" />
            <circle cx="300" cy="148" r="53" stroke="var(--hot)" strokeWidth="4" />
            <circle cx="300" cy="148" r="40" fill="var(--hot)" />
          </g>
        ))}
        <circle cx="300" cy="300" r="58" fill="var(--paper)" />
        <path d="M285 269 333 300 285 331Z" fill="var(--ink)" />
      </g>
    </svg>
  );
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

function Rhythm({ report, heading }: { report: WrappedReport; heading: string }) {
  const t = useT();
  const max = Math.max(...report.months);
  const peak = report.months.indexOf(max);
  const month = (index: number, style: "long" | "narrow" = "long") =>
    new Intl.DateTimeFormat(formatLocale(), { month: style, calendar: "gregory" }).format(
      new Date(2000, index, 1),
    );
  return (
    <>
      <h2>{heading}</h2>
      <ol className="wr-chart">
        {report.months.map((seconds, i) => (
          <li key={i} data-peak={i === peak} title={joinList([month(i), duration(seconds)])}>
            <span className="sr-only">
              {month(i)} {duration(seconds)}
            </span>
            <i style={{ height: max ? (seconds / max) * 100 + "%" : "0%" }} />
            <span aria-hidden="true">{month(i, "narrow")}</span>
          </li>
        ))}
      </ol>
      {max > 0 && (
        <p>{t("web.wrapped.peakMonth", { month: month(peak), duration: duration(max) })}</p>
      )}
      {report.kind === "personal" && report.busiest_day && (
        <p>
          {t("web.wrapped.peakDay", {
            date: formatDate(report.busiest_day, "medium"),
            duration: duration(report.busiest_day_seconds),
          })}
        </p>
      )}
    </>
  );
}

function SceneBody({
  scene,
  report,
  server,
  year,
  onClose,
}: Pick<StoryProps, "year" | "server" | "onClose"> & { scene: Scene; report: WrappedReport }) {
  const t = useT();
  const total = duration(report.watch_seconds);
  const participation =
    report.kind === "personal"
      ? t("web.wrapped.days", { count: report.active_days })
      : server?.profiles;
  const estimate = report.estimated && <small>{t("web.wrapped.estimated")}</small>;
  switch (scene) {
    case "time":
      return (
        <>
          <Reel />
          <div className="wr-lead">
            {report.watch_seconds > 0 ? (
              <>
                <h2>{server?.time ?? t("web.wrapped.time")}</h2>
                <strong className="wr-runtime">{total}</strong>
                <p>{participation}</p>
                <small>{server?.coverage ?? t("web.wrapped.coverage")}</small>
                {estimate}
              </>
            ) : (
              <h2>{t("web.wrapped.empty")}</h2>
            )}
          </div>
        </>
      );
    case "origins":
      return report.kind === "personal" && <Origins report={report} />;
    case "rhythm":
      return <Rhythm report={report} heading={server?.rhythm ?? t("web.wrapped.rhythm")} />;
    case "mix":
      return (
        report.kind === "personal" && (
          <>
            <h2>{t("web.wrapped.mix")}</h2>
            <div className="wr-pair">
              <strong>{t("web.wrapped.movies", { count: report.movies })}</strong>
              <strong>{t("web.wrapped.episodes", { count: report.episodes })}</strong>
            </div>
            <small>{t("web.wrapped.mixNote")}</small>
          </>
        )
      );
    case "audience":
      return (
        report.kind === "server" &&
        server && (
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
        )
      );
    case "finale":
      return (
        <div className="wr-ticket">
          <div>
            <h2>{t("web.wrapped.finale")}</h2>
            <strong className="wr-runtime">{total}</strong>
            <p>{participation}</p>
            {report.kind === "personal" && (report.movies > 0 || report.episodes > 0) && (
              <p>
                {joinList([
                  t("web.wrapped.movies", { count: report.movies }),
                  t("web.wrapped.episodes", { count: report.episodes }),
                ])}
              </p>
            )}
            {estimate}
          </div>
          <div className="wr-stub">
            <Clapperboard aria-hidden="true" />
            {numberText(year)}
            <i />
          </div>
        </div>
      );
  }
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
  const scenes = scenesFor(report);
  const current = Math.min(index, scenes.length - 1);
  const last = current === scenes.length - 1;
  const scene = scenes[current]!;
  function keys(e: KeyboardEvent<HTMLDivElement>) {
    if (e.target instanceof HTMLSelectElement || e.metaKey || e.ctrlKey || e.altKey) return;
    if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
    e.preventDefault();
    e.stopPropagation();
    const next = (e.key === "ArrowRight") !== e.currentTarget.matches(":dir(rtl)");
    setIndex(Math.max(0, Math.min(scenes.length - 1, current + (next ? 1 : -1))));
  }
  return (
    <div className="wr-story" ref={root} tabIndex={-1} data-scene={scene} onKeyDown={keys}>
      <header>
        <strong>
          <Clapperboard aria-hidden="true" />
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
        <div className="wr-frame" key={scene}>
          {error ? (
            <>
              <h2>{t("web.wrapped.error")}</h2>
              <button type="button" onClick={onRetry}>
                {t("common.retry")}
              </button>
            </>
          ) : report ? (
            <SceneBody {...{ scene, report, server, year, onClose }} />
          ) : (
            <p>{t("web.ui.loading")}</p>
          )}
        </div>
      </div>
      <footer>
        <bdi>{tz}</bdi>
        {scenes.length > 1 && (
          <>
            <div className="wr-progress">
              <span className="sr-only">
                {t("web.wrapped.step", { current: current + 1, total: scenes.length })}
              </span>
              {scenes.map((s, i) => (
                <i key={s} data-active={i <= current} />
              ))}
            </div>
            <button
              type="button"
              disabled={current === 0}
              onClick={() => setIndex(current - 1)}
              aria-label={t("web.wrapped.previous")}
            >
              <ArrowLeft />
            </button>
            <button
              type="button"
              className="wr-next"
              onClick={() => setIndex(last ? 0 : current + 1)}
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
