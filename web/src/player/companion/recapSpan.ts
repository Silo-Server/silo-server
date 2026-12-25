import type { RecapBullet } from "./useWatchCompanion";

/** The episodes a "Previously on" recap shows: one season, from its first to its last cited episode. */
export interface RecapSpan {
  season: number;
  first: number;
  last: number;
}

/**
 * The span of the episodes the bullets cite, or null when none names one. The
 * server sends no range for "Previously on", so the span is what a viewer sees
 * cited, which can be narrower than the six episodes the recap read.
 */
export function recapSpan(bullets: readonly RecapBullet[] | undefined): RecapSpan | null {
  const episodes = (bullets ?? []).flatMap((bullet) => (bullet.episode ? [bullet.episode] : []));
  const [head, ...rest] = episodes;
  if (!head) return null;
  const numbers = [head, ...rest].map((episode) => episode.number);
  return { season: head.season, first: Math.min(...numbers), last: Math.max(...numbers) };
}
