import { useState, type KeyboardEvent, type ReactNode } from "react";
import { Clapperboard } from "lucide-react";

import type { V2Result } from "@/api/v2/request";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatDate, formatTime, parseCalendarDate } from "@/lib/datetime";
import { duration, monthName } from "./wrappedFormat";

type Personal = V2Result<"GET /api/v2/history/wrapped">;
type Title = NonNullable<Personal["first_title"]>;
type RankedTitle = Pick<Title, "title" | "year" | "watch_seconds" | "episodes" | "poster_url">;

export function Poster({ item, optional }: { item: RankedTitle; optional?: boolean }) {
  const [failed, setFailed] = useState<string>();
  const src = item.poster_url !== failed ? item.poster_url : undefined;
  if (!src && optional) return null;
  return (
    <div className="wr-poster" aria-hidden="true">
      {src ? (
        <img src={src} alt="" decoding="async" onError={() => setFailed(item.poster_url)} />
      ) : (
        <Clapperboard />
      )}
    </div>
  );
}

// A still from the viewer's own title fills the screen behind a scene.
export function Backdrop({ src }: { src?: string }) {
  const [failed, setFailed] = useState<string>();
  if (!src || src === failed) return null;
  return (
    <div className="wr-backdrop" aria-hidden="true">
      <img key={src} src={src} alt="" decoding="async" onError={() => setFailed(src)} />
    </div>
  );
}

/** Long names step down in size so they still fit the screen. */
function nameLength(name = "") {
  if (name.length > 44) return "longest";
  return name.length > 22 ? "long" : undefined;
}

function Name({ item }: { item: RankedTitle }) {
  return (
    <>
      <bdi>{item.title}</bdi>
      {!!item.year && <span className="wr-release">{numberText(item.year)}</span>}
    </>
  );
}

export function TitleFeature({
  heading,
  item,
  children,
}: {
  heading: string;
  item: RankedTitle;
  children: ReactNode;
}) {
  return (
    <div className="wr-feature">
      <h2>{heading}</h2>
      <div className="wr-artwork">
        <Poster item={item} />
      </div>
      <strong className="wr-stat" data-length={nameLength(item.title)}>
        <Name item={item} />
      </strong>
      {children}
    </div>
  );
}

export function TitleList({ heading, items }: { heading: string; items: RankedTitle[] }) {
  const t = useT();
  const longest = Math.max(...items.map((item) => item.watch_seconds ?? 0));
  return (
    <div className="wr-ranking">
      <h2>{heading}</h2>
      <ol>
        {items.map((item, i) => (
          <li key={i}>
            <div className="wr-place" aria-hidden="true">
              <Poster item={item} optional />
              <span>{numberText(i + 1)}</span>
            </div>
            <div className="wr-ranked-title">
              <strong>
                <Name item={item} />
              </strong>
              <p>
                {joinList([
                  duration(item.watch_seconds ?? 0),
                  ...(item.episodes ? [t("web.wrapped.episodes", { count: item.episodes })] : []),
                ])}
              </p>
              {longest > 0 && (
                <i
                  aria-hidden="true"
                  style={{ width: ((item.watch_seconds ?? 0) / longest) * 100 + "%" }}
                />
              )}
            </div>
          </li>
        ))}
      </ol>
    </div>
  );
}

function Ticket({ text, item }: { text: string; item?: RankedTitle }) {
  return (
    <div className="wr-ticket">
      <strong>{text}</strong>
      {item?.poster_url && (
        <div>
          <Poster item={item} optional />
          <bdi>{item.title}</bdi>
        </div>
      )}
    </div>
  );
}

export function Actor({ report }: { report: Personal }) {
  const t = useT();
  const photo = report.actor_photo_url;
  const works = report.actor_works ?? [];
  return (
    <div className="wr-actor">
      {photo ? (
        <Poster item={{ title: "", poster_url: photo }} optional />
      ) : (
        <div className="wr-spotlight" aria-hidden="true" />
      )}
      <div>
        <h2>{t("web.wrapped.actor")}</h2>
        <strong className="wr-stat" data-length={nameLength(report.actor)}>
          <bdi>{report.actor}</bdi>
        </strong>
        <p>{t("web.wrapped.actorTitles", { count: report.actor_titles ?? 0 })}</p>
        {works.length > 0 && (
          <ul>
            {works.map((item) => (
              <li key={[item.kind, item.title, item.year].join("|")}>
                <Poster item={item} optional />
                <bdi>{item.title}</bdi>
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}

export function HighlightPair({
  heading,
  first,
  second,
  firstTitle,
  secondTitle,
  note,
}: {
  heading: string;
  first: string;
  second: string;
  firstTitle?: RankedTitle;
  secondTitle?: RankedTitle;
  note?: string;
}) {
  return (
    <>
      <h2>{heading}</h2>
      <div className="wr-pair">
        {first && <Ticket text={first} item={firstTitle} />}
        {second && <Ticket text={second} item={secondTitle} />}
      </div>
      {note && <small>{note}</small>}
    </>
  );
}

export function Streak({ report }: { report: Personal }) {
  const t = useT();
  const days = report.longest_streak ?? 0;
  const start = parseCalendarDate(report.streak_start);
  const end = start && new Date(start);
  if (end) end.setDate(end.getDate() + days - 1);
  return (
    <>
      <h2>{t("web.wrapped.streak")}</h2>
      <strong className="wr-stat">{t("web.wrapped.consecutive", { count: days })}</strong>
      {start && end && (
        <p>{[formatDate(start, "medium"), formatDate(end, "medium")].join(" – ")}</p>
      )}
      <div className="wr-strip" aria-hidden="true">
        {Array.from({ length: Math.min(14, days) }, (_, i) => (
          <i key={i} />
        ))}
      </div>
      {report.streak_title && (
        <p>{t("web.wrapped.streakTitle", { title: report.streak_title.title })}</p>
      )}
      {report.usual_hour !== undefined && (
        <p>
          {t("web.wrapped.usualHour", {
            hour: formatTime(Date.UTC(2000, 0, 1, report.usual_hour), { timeZone: "UTC" }),
          })}
        </p>
      )}
    </>
  );
}

export function Rhythm({
  months,
  winners,
  heading,
  busiestDay,
  busiestSeconds,
}: {
  months: number[];
  winners?: Title[];
  heading: string;
  busiestDay?: string;
  busiestSeconds?: number;
}) {
  const t = useT();
  const max = Math.max(...months);
  const peak = months.indexOf(max);
  const [selected, setSelected] = useState(peak);
  const interactive = !!winners?.length;
  const winner = winners?.find((item) => item.month === selected + 1);
  function move(e: KeyboardEvent<HTMLOListElement>) {
    if (
      e.metaKey ||
      e.ctrlKey ||
      e.altKey ||
      !["ArrowLeft", "ArrowRight", "Home", "End"].includes(e.key)
    )
      return;
    e.preventDefault();
    e.stopPropagation();
    const buttons = Array.from(e.currentTarget.querySelectorAll("button"));
    const current = buttons.findIndex((button) => button === e.target);
    const forward = (e.key === "ArrowRight") !== e.currentTarget.matches(":dir(rtl)");
    const next =
      e.key === "Home" ? 0 : e.key === "End" ? buttons.length - 1 : current + (forward ? 1 : -1);
    const target = buttons[next];
    if (target) {
      target.focus({ preventScroll: true });
      target.click();
    }
  }
  return (
    <>
      <Backdrop src={winner?.backdrop_url} />
      <h2>{interactive ? t("web.wrapped.months") : heading}</h2>
      {interactive && (
        <div className="wr-month">
          {winner && <Poster item={winner} />}
          <div>
            <p>
              {t("web.wrapped.monthTotal", {
                month: monthName(selected),
                duration: duration(months[selected]!),
              })}
            </p>
            {winner && (
              <>
                <strong className="wr-stat" data-length={nameLength(winner.title)}>
                  <Name item={winner} />
                </strong>
                {!!winner.watch_seconds && (
                  <p>
                    {t("web.wrapped.monthWinner", { duration: duration(winner.watch_seconds) })}
                  </p>
                )}
              </>
            )}
          </div>
        </div>
      )}
      <ol
        className="wr-chart"
        data-interactive={interactive}
        onKeyDown={interactive ? move : undefined}
      >
        {months.map((seconds, i) => {
          const label = joinList([monthName(i), duration(seconds)]);
          const bar = (
            <>
              <span className="wr-column">
                <i style={{ height: max ? (seconds / max) * 100 + "%" : "0%" }} />
              </span>
              <span aria-hidden="true">{monthName(i, "narrow")}</span>
            </>
          );
          return (
            <li key={i} data-peak={i === selected} title={label}>
              {interactive && seconds > 0 ? (
                <button
                  type="button"
                  aria-label={label}
                  aria-pressed={i === selected}
                  onClick={() => setSelected(i)}
                >
                  {bar}
                </button>
              ) : (
                <>
                  <span className="sr-only">{label}</span>
                  {bar}
                </>
              )}
            </li>
          );
        })}
      </ol>
      {!interactive && max > 0 && (
        <p>{t("web.wrapped.peakMonth", { month: monthName(peak), duration: duration(max) })}</p>
      )}
      {busiestDay && !!busiestSeconds && (
        <p>
          {t("web.wrapped.peakDay", {
            date: formatDate(busiestDay, "medium"),
            duration: duration(busiestSeconds),
          })}
        </p>
      )}
    </>
  );
}
