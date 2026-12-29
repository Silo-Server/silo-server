import type { TVProgram, TVProgramSummary } from "@/api/v2/tv";
import { codeNumber, numberText, type Translate } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { episodeName, episodeOwnTitle } from "@/lib/episodeCardLabels";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";
import { episodeTitle } from "@/lib/tv/onNow";
import { formatGuideDay, midnightsWithin } from "@/lib/tv/timeZone";
import { SEPARATOR } from "./channelName";

const MINUTE_MS = 60_000;

type Numbered = Pick<TVProgram, "season_number" | "episode_number">;

/**
 * An episode's number ("S2:E6") and its own name, each empty when the program
 * has none. Without a season there is no "S2:E6", so an untitled episode is
 * named by its number instead.
 */
export function episodeParts(
  t: Translate,
  program: Numbered & Pick<TVProgram, "subtitle">,
  summary?: TVProgramSummary,
): { code: string; name: string } {
  const season = summary?.season_number ?? program.season_number;
  const episode = summary?.episode_number ?? program.episode_number;
  const code =
    season != null && episode != null
      ? t("web.player.episode.code", {
          season: codeNumber(season),
          episode: codeNumber(episode),
        })
      : "";
  const title = episodeTitle(program, summary);
  return {
    code,
    name: code ? (episodeOwnTitle(episode, title) ?? "") : episodeName(t, episode, title),
  };
}

/**
 * An episode's line under its series: "S2:E6 · The Lighthouse". Empty for a
 * movie. Consecutive episodes of a series share its title; this tells them apart.
 */
export function episodeLine(
  t: Translate,
  program: Numbered & Pick<TVProgram, "subtitle">,
  summary?: TVProgramSummary,
): string {
  const { code, name } = episodeParts(t, program, summary);
  return [code, name].filter(Boolean).join(SEPARATOR);
}

/**
 * A span's start and end as clock times in `timeZone`. A span that starts and
 * ends inside one minute would read as the same time twice, and one under two
 * minutes long as a minute, so those are given to the second.
 */
export function clockTimes(
  startAt: string | number,
  endAt: string | number,
  timeZone: string,
): { start: string; end: string } {
  const start = formatTime(startAt, { timeZone });
  const end = formatTime(endAt, { timeZone });
  if (start !== end && !isShortSpan(startAt, endAt)) return { start, end };
  return {
    start: formatTime(startAt, { timeZone, second: "2-digit" }),
    end: formatTime(endAt, { timeZone, second: "2-digit" }),
  };
}

const SHORT_SPAN_MS = 2 * MINUTE_MS;

/**
 * Whether a span is short enough that minutes would misread: a clip from
 * 10:06:43 to 10:07:03 shown as "10:06 – 10:07" reads as a minute long.
 * Spans that start and end on whole minutes say all they have in minutes.
 */
function isShortSpan(startAt: string | number, endAt: string | number): boolean {
  const startMs = typeof startAt === "number" ? startAt : Date.parse(startAt);
  const endMs = typeof endAt === "number" ? endAt : Date.parse(endAt);
  if (endMs - startMs >= SHORT_SPAN_MS) return false;
  return startMs % MINUTE_MS !== 0 || endMs % MINUTE_MS !== 0;
}

/** When a span starts, as a clock time in `timeZone`: to the second for a short one. */
export function startTime(startMs: number, endMs: number, timeZone: string): string {
  return formatTime(
    startMs,
    isShortSpan(startMs, endMs) ? { timeZone, second: "2-digit" } : { timeZone },
  );
}

/** When a program of about now starts, to read: "9:00 PM", "Tomorrow 1:00 AM", or with its date on any other day. */
export function upcomingTime(
  t: Translate,
  startMs: number,
  nowMs: number,
  timeZone: string,
): string {
  const time = formatTime(startMs, { timeZone });
  const day = formatGuideDay(startMs, timeZone, "short");
  if (day === formatGuideDay(nowMs, timeZone, "short")) return time;
  const nextDay = midnightsWithin(nowMs + 1, startMs + 1, timeZone).length === 1;
  return `${nextDay ? t("web.tv.guide.tomorrow") : day} ${time}`;
}

/** A program's own start and end as clock times in `timeZone`. */
export function programTimes(
  program: Pick<TVProgram, "start_at" | "end_at">,
  timeZone: string,
): { start: string; end: string } {
  return clockTimes(program.start_at, program.end_at, timeZone);
}

// The server cuts a summary's overview to this many characters, and may give
// up a few more to keep the cut off a combining mark (docs/tv-api.md).
const OVERVIEW_CUT_CHARS = 280;
const OVERVIEW_CUT_BACKOFF = 16;
const ENDS_A_SENTENCE = /[.!?\u2026\u3002\uFF01\uFF1F]["'\u201D\u2019)\]]*$/u;

/**
 * A summary's overview, to read. One the server cut short stops in the
 * middle of a word; it is taken back to the last whole word and ends in an
 * ellipsis, so it reads as a shortened text and not as a broken one. The
 * server does not say whether it cut: a text of the cut's length that does
 * not end a sentence is taken for one.
 */
export function overviewText(overview: string | undefined): string {
  const text = (overview ?? "").trim();
  if (!text) return "";
  if ([...text].length < OVERVIEW_CUT_CHARS - OVERVIEW_CUT_BACKOFF) return text;
  if (ENDS_A_SENTENCE.test(text)) return text;
  const lastSpace = text.search(/\s\S*$/u);
  // A text without spaces (many scripts have none) keeps every character.
  const kept = lastSpace > text.length / 2 ? text.slice(0, lastSpace) : text;
  return kept.replace(/[\s,;:\u2013\u2014-]+$/u, "") + "\u2026";
}

/** How long a slot runs, to read: "1h 20m". At least a minute. */
export function slotLength(startMs: number, endMs: number): string {
  return formatRuntimeMinutes(Math.max(1, Math.round((endMs - startMs) / MINUTE_MS)));
}

/**
 * How long each of `count` programs in a span runs on average, to read: "3m",
 * and "12s" under a minute, where minutes would say one for a few seconds.
 */
export function averageLength(t: Translate, spanMs: number, count: number): string {
  const eachMs = spanMs / Math.max(1, count);
  if (eachMs >= MINUTE_MS) return formatRuntimeMinutes(Math.round(eachMs / MINUTE_MS));
  const seconds = Math.max(1, Math.round(eachMs / 1000));
  return t("web.tv.block.seconds", { count: seconds, count_text: numberText(seconds) });
}

/** The time until `endMs`, to read: "37m". Rounded up, so it never says zero while on air. */
export function timeLeft(endMs: number, nowMs: number): string {
  return formatRuntimeMinutes(Math.max(1, Math.ceil((endMs - nowMs) / MINUTE_MS)));
}

/**
 * The time until `endMs`, to read, with seconds under a minute: "37m", "12s".
 * For a caller whose clock is good to the second.
 */
export function timeLeftExact(t: Translate, endMs: number, nowMs: number): string {
  const leftMs = endMs - nowMs;
  if (leftMs >= MINUTE_MS) return timeLeft(endMs, nowMs);
  const seconds = Math.max(1, Math.ceil(leftMs / 1000));
  return t("web.tv.block.seconds", { count: seconds, count_text: numberText(seconds) });
}
