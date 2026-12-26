import type { TVOnNowItem, TVProgram, TVProgramSummary } from "@/api/v2/tv";
import type { Translate } from "@/i18n";
import { isUnlisted } from "@/lib/tv/guide";
import { programHeading, progressThrough } from "@/lib/tv/onNow";
import { SEPARATOR } from "./channelName";
import { episodeLine, timeLeft } from "./programText";

/** What every On Now layout says about one channel, worked out once. */
interface OnNowText {
  /** The program on air; none when nothing is on, and none when no guide says what is. */
  program: TVProgram | undefined;
  summary: TVProgramSummary | undefined;
  /** The channel plays, and no guide listing says what. */
  unlisted: boolean;
  /** The program's title, that there are no listings, or why the channel shows nothing. */
  heading: string;
  /** The episode for a series, else a few facts: genres, rating. */
  secondLine: string;
  startMs: number;
  endMs: number;
  /**
   * The program ran out and the next read has not answered yet (or cannot):
   * the channel stops counting it down instead of holding a full bar.
   */
  ended: boolean;
  /** "37m left", while the program is on. */
  left: string | null;
  /** How far through the program the channel is, 0 to 1. */
  progress: number;
  /** The title of what follows, when something does. */
  nextHeading: string | null;
}

export function describeOnNow(t: Translate, item: TVOnNowItem, nowMs: number): OnNowText {
  const unlisted = isUnlisted(item.now?.program);
  const program = unlisted ? undefined : item.now?.program;
  const summary = item.now?.summary;
  const startMs = program ? Date.parse(program.start_at) : 0;
  const endMs = program ? Date.parse(program.end_at) : 0;
  const ended = program !== undefined && nowMs >= endMs;
  const episode = program ? episodeLine(t, program, summary) : "";
  const facts = program
    ? [
        // The year is in the heading, after the title.
        ...(summary?.genres.slice(0, 2) ?? []),
        summary?.content_rating || program.rating || null,
      ].filter(Boolean)
    : [];
  return {
    program,
    summary,
    unlisted,
    heading: program
      ? programHeading(program, summary)
      : t(unlisted ? "tv.guide.noListings" : "web.tv.onNow.reason.noProgram"),
    secondLine: episode || facts.join(SEPARATOR),
    startMs,
    endMs,
    ended,
    left:
      program && !ended ? t("web.tv.progress.timeLeft", { time: timeLeft(endMs, nowMs) }) : null,
    progress: program ? progressThrough(startMs, endMs, nowMs) : 0,
    nextHeading:
      item.next && !unlisted ? programHeading(item.next.program, item.next.summary) : null,
  };
}
