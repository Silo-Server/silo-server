import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { isNotFoundProblem } from "@/api/v2/request";
import { isTVDisabled, type TVChannel, type TVOnNowItem } from "@/api/v2/tv";
import { useTVChannelOnNow } from "@/hooks/queries/tv";
import { ON_NOW_IDLE_REFRESH_MS } from "@/hooks/useRefreshAt";
import { nextPlayingChangeMs, playingAt } from "@/lib/tv/onNow";
import { serverClockOffsetMs } from "@/lib/tv/serverClock";

type Slot = NonNullable<TVOnNowItem["now"]>;

/**
 * A channel's own read is asked again no sooner than this after its last
 * answer, however short its programs. The read is one small request, so the
 * floor only keeps a list that keeps running out (a channel most of whose
 * programs the profile may not play) from turning into a request a clip.
 */
export const PLAYING_REFRESH_FLOOR_MS = 5_000;
// A moment past the instant, so the server has moved on when it is asked.
const SLACK_MS = 1_000;
// An answer that lists nothing the profile may play says only that the ten
// slots the server looked at hold nothing: on a channel of short clips that
// is a minute or two of schedule. It is asked again this soon, not at the
// idle refresh.
const NOTHING_LISTED_RETRY_MS = 30_000;
// A read that failed is asked again after this long, then twice as long each
// time, up to a minute: one request an asking.
const RETRY_FIRST_MS = 5_000;
const RETRY_MAX_MS = 60_000;
// Programs of earlier answers are kept this long after they end, for a
// caller that is a moment behind the schedule (a player still on a clip
// the clock has left).
const KEEP_ENDED_MS = 2 * 60_000;

/** What one channel plays now and after, kept right by the clock between reads. */
export interface TVPlaying {
  /** The channel as its read gave it; undefined before the answer. */
  channel: TVChannel | undefined;
  /** The program on air at this moment; none when nothing plays, or before the answer. */
  now: Slot | undefined;
  /** Why nothing is on, as the read said, while it still holds. */
  reason: TVOnNowItem["reason"];
  /** The programs that follow, in time order, as far as the last read listed them. */
  upcoming: Slot[];
  /**
   * Every program the reads have named, in time order: the one on air, the
   * ones after it, and those that ended in the last two minutes. For a
   * caller that follows something other than the clock: the player shows a
   * clip until it has loaded the next, and what follows *that* clip, and its
   * year, are here though the clock has moved on.
   */
  listed: Slot[];
  /** An answer is in: `now` absent means nothing is playing. */
  known: boolean;
}

const UNKNOWN: TVPlaying = {
  channel: undefined,
  now: undefined,
  reason: undefined,
  upcoming: [],
  listed: [],
  known: false,
};

const serverNow = () => Date.now() + serverClockOffsetMs();

/**
 * What a channel is playing and what follows, for the places a guide row or
 * a lineup's item cannot say: a row shows a run of short programs as one
 * block with no title, and a lineup's item is for the instant it was read.
 *
 * The channel's own On Now read answers, with the five programs after the
 * one on air. Between reads the list is walked by the clock, so "now" and
 * "next" change at each program's own start and end with no request. It is
 * read again when its last listed program starts (the list is about to run
 * out), no sooner than the floor after the last answer and at least every
 * five minutes; never in a hidden tab, and once on its return if due. On a
 * channel of ten-second clips that is a request about every forty seconds.
 * Every caller for the same channel shares one read.
 *
 * Nothing is read while `enabled` is false.
 */
export function useTVPlaying(
  channelId: string | undefined,
  options: { enabled: boolean },
): TVPlaying {
  const enabled = options.enabled && channelId !== undefined;
  const read = useTVChannelOnNow(channelId, { enabled });
  const item = enabled ? read.item : undefined;

  // The instant the answer is walked to: now, at each start and end it lists.
  // Stepped before the page is painted, so a new answer is never drawn at the
  // instant the one before it was walked to.
  const [atMs, setAtMs] = useState(serverNow);
  useLayoutEffect(() => {
    if (!item) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const step = () => {
      const at = serverNow();
      setAtMs(at);
      const next = nextPlayingChangeMs(item, at);
      if (next !== null) timer = setTimeout(step, Math.max(50, next - at));
    };
    step();
    return () => clearTimeout(timer);
  }, [item]);

  // The programs of this answer and of the ones just before it.
  const [seen, setSeen] = useState<{ item: TVOnNowItem; listed: Slot[] } | null>(null);
  if (item && seen?.item !== item) {
    const fresh = [...(item.now ? [item.now] : []), ...(item.upcoming ?? [item.next])].filter(
      (slot): slot is Slot => slot !== undefined,
    );
    const from = fresh[0] ? Date.parse(fresh[0].program.start_at) : atMs;
    const ids = new Set(fresh.map((slot) => slot.program.id));
    const kept = (seen?.item.channel.id === item.channel.id ? seen.listed : []).filter(
      (slot) =>
        !ids.has(slot.program.id) &&
        Date.parse(slot.program.start_at) < from &&
        Date.parse(slot.program.end_at) > from - KEEP_ENDED_MS,
    );
    setSeen({ item, listed: [...kept, ...fresh] });
  }

  // When the answer runs out: as its last listed program starts, there is
  // nothing known to follow. With no list, when the program on air ends.
  const runsOutAtMs = useMemo(() => {
    if (!item) return null;
    const last = (item.upcoming ?? (item.next ? [item.next] : [])).at(-1);
    if (last) return Date.parse(last.program.start_at);
    return item.now ? Date.parse(item.now.program.end_at) : null;
  }, [item]);
  const nothingListed = item !== undefined && !item.now && runsOutAtMs === null;
  // A channel that is gone, or TV turned off, answers the same again: only a
  // change of the lineup asks anew. Any other failure is asked again, after a
  // longer wait each time.
  const final = read.isError && (isNotFoundProblem(read.error) || isTVDisabled(read.error));
  const { answeredAtMs, heardAtMs, refresh } = read;
  const latest = useRef({ heardAtMs, refresh });
  useEffect(() => {
    latest.current = { heardAtMs, refresh };
  });
  const failing = read.isError;
  const attemptsRef = useRef(0);
  // The waits start short again once a read answers. Not while one is only
  // on its way: with no answer held yet, a new asking is "pending", not
  // failed, and would start them over each time.
  const answered = read.known && !failing;
  useEffect(() => {
    if (answered) attemptsRef.current = 0;
  }, [answered]);
  const dueAtMs = runsOutAtMs;
  useEffect(() => {
    if (!enabled || final || answeredAtMs === 0) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const arm = () => {
      clearTimeout(timer);
      if (document.visibilityState === "hidden") return;
      const outAt =
        dueAtMs === null ? Number.POSITIVE_INFINITY : dueAtMs + SLACK_MS - serverClockOffsetMs();
      const due = failing
        ? answeredAtMs + Math.min(RETRY_MAX_MS, RETRY_FIRST_MS * 2 ** attemptsRef.current)
        : nothingListed
          ? answeredAtMs + NOTHING_LISTED_RETRY_MS
          : Math.min(
              Math.max(outAt, answeredAtMs + PLAYING_REFRESH_FLOOR_MS),
              answeredAtMs + ON_NOW_IDLE_REFRESH_MS,
            );
      timer = setTimeout(
        () => {
          // Another caller's request for the same channel has come back since
          // this was armed: the new answer arms it again.
          if (latest.current.heardAtMs() > answeredAtMs) return;
          if (failing) attemptsRef.current += 1;
          latest.current.refresh();
        },
        Math.max(0, due - Date.now()),
      );
    };
    arm();
    document.addEventListener("visibilitychange", arm);
    return () => {
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", arm);
    };
  }, [answeredAtMs, dueAtMs, enabled, failing, final, nothingListed]);

  const gone = enabled && read.isError && isNotFoundProblem(read.error);
  return useMemo<TVPlaying>(() => {
    // Gone comes first: an answer from before the channel left is still in
    // the cache, and is not what the channel plays any more.
    if (gone || !item) return UNKNOWN;
    const { now, upcoming } = playingAt(item, atMs);
    return {
      channel: item.channel,
      now,
      // The reason was for the instant of the read; a program that has
      // started since replaces it.
      reason: now ? undefined : (item.reason ?? "no_program"),
      upcoming,
      listed: seen?.item === item ? seen.listed : [],
      known: true,
    };
  }, [atMs, gone, item, seen]);
}
