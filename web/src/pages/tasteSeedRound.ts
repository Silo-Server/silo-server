import type { SectionItem } from "@/api/types";

export const ROUND_SIZE = 12;
export const MAX_ROUNDS = 3;
const DISCOVERY_INTERVAL = 10;

export interface TasteRound {
  ids: string[];
  genres: string[];
}

function isAnime(item: SectionItem) {
  const japanese = /^(ja|jpn)$/i.test(item.original_language ?? "");
  return (
    item.genres?.some(
      (genre) => /^anime$/i.test(genre.trim()) || (japanese && /^animation$/i.test(genre.trim())),
    ) ?? false
  );
}

// Set aside excess anime before taking the ranking window. Otherwise the
// same deferred cards can fill the window and crowd out new candidates.
export function tastePool(candidates: SectionItem[], picks: SectionItem[], size: number) {
  // Even after a pick, leave room for alternatives in the ranking window.
  const limit = picks.some(isAnime) ? size : Math.max(1, Math.floor(size / DISCOVERY_INTERVAL));
  let anime = 0;
  return candidates.filter((item) => !isAnime(item) || ++anime <= limit);
}

function rankByTaste(candidates: SectionItem[], picks: SectionItem[]) {
  const genres = new Map<string, number>();
  const eras = new Set<number>();
  const types = new Set<string>();
  // Sum cosine similarities. Each pick contributes a unit vector and
  // each candidate is normalized too, regardless of how many tags it has.
  for (const item of picks) {
    const tags = new Set(item.genres ?? []);
    for (const genre of tags)
      genres.set(genre, (genres.get(genre) ?? 0) + 1 / Math.sqrt(tags.size));
    if (item.year) eras.add(Math.floor(item.year / 10));
    types.add(item.type);
  }
  const likesAnime = picks.some(isAnime);
  const ranked = candidates
    .filter((item) => !item.user_state?.not_interested && (likesAnime || !isAnime(item)))
    .map((item) => {
      const tags = new Set(item.genres ?? []);
      let overlap = 0;
      for (const genre of tags) overlap += genres.get(genre) ?? 0;
      const score = overlap / Math.sqrt(tags.size || 1);
      const sameEra = eras.has(Math.floor(item.year / 10));
      return { item, score, tie: Number(sameEra) + Number(types.has(item.type)) };
    })
    .sort((a, b) => b.score - a.score || b.tie - a.tie);
  return { genres, ranked };
}

function group(item: SectionItem | undefined) {
  if (!item) return undefined;
  return isAnime(item) ? "Anime" : item.genres?.[0];
}

// Give a different interest the lead on each step. Prefer genres that
// have had less exposure, using the current picks to break ties.
function roundGenres(weights: Map<string, number>, matches: SectionItem[], previous: TasteRound[]) {
  const available = new Set(matches.flatMap((item) => item.genres ?? []));
  const leads = new Set(previous.map((round) => round.genres[0]));
  const appearances = previous.flatMap((round) => round.genres);
  const count = (genre: string) => appearances.filter((tag) => tag === genre).length;
  return [...weights.keys()]
    .filter((genre) => available.has(genre))
    .sort(
      (a, b) =>
        Number(leads.has(a)) - Number(leads.has(b)) ||
        count(a) - count(b) ||
        weights.get(b)! - weights.get(a)!,
    )
    .slice(0, 3);
}

// Alternate matches with discovery. Prefer a different primary genre
// after two in a row, even when the same genre leads both lists.
function mix(
  candidates: SectionItem[],
  picks: SectionItem[],
  size: number,
  previousRounds?: TasteRound[],
) {
  const round = previousRounds !== undefined;
  const eligible = tastePool(candidates, picks, size);
  const pool = round ? eligible : eligible.slice(0, 2 * size);
  const { genres, ranked } = rankByTaste(pool, picks);
  const picked = new Set(picks.map((item) => item.content_id));
  const matches = ranked
    .filter(({ item, score, tie }) => (score || tie) && !picked.has(item.content_id))
    .map(({ item }) => item);
  const focus = round ? roundGenres(genres, matches, previousRounds) : [];
  const discovery = round
    ? pool.filter((item) => !item.genres?.some((genre) => genres.has(genre)))
    : pool;
  const batch: SectionItem[] = [];
  const used = new Set<string>();
  const unused = (item: SectionItem) => !used.has(item.content_id);
  let lastAnime = -DISCOVERY_INTERVAL;
  const likesAnime = picks.some(isAnime);
  for (let i = 0; i < Math.min(size, pool.length); i++) {
    const previous = group(batch.at(-1));
    const repeated = previous === group(batch.at(-2)) ? previous : undefined;
    const spaced = (item: SectionItem) =>
      unused(item) &&
      (!repeated || group(item) !== repeated) &&
      (likesAnime || i - lastAnime >= DISCOVERY_INTERVAL || !isAnime(item));
    const personalize =
      round || picks.length >= 3 ? i % 3 !== 2 : picks.length === 2 ? i % 2 === 0 : i % 3 === 0;
    const preferred = personalize ? matches : discovery;
    // Each trio starts with a featured genre, then a strong match
    // across all picks, then a discovery from a different genre.
    let target: SectionItem | undefined;
    if (focus.length && i % 3 === 0) {
      const genre = focus[(i / 3) % focus.length]!;
      target = matches.find((item) => spaced(item) && item.genres?.includes(genre));
    } else if (round && !personalize) {
      target = discovery.find(
        (item) => spaced(item) && !batch.some((other) => group(other) === group(item)),
      );
    }
    const item =
      target ??
      preferred.find(spaced) ??
      pool.find(spaced) ??
      preferred.find(unused) ??
      pool.find(unused);
    if (!item) break;
    batch.push(item);
    used.add(item.content_id);
    if (isAnime(item)) lastAnime = i;
  }
  // Small and specialized libraries can still offer every title.
  if (batch.length < size) {
    for (const item of candidates) {
      if (!unused(item)) continue;
      batch.push(item);
      used.add(item.content_id);
      if (batch.length === size) break;
    }
  }
  return { batch, focus };
}

export function tasteBrowseBatch(candidates: SectionItem[], picks: SectionItem[], size: number) {
  return mix(candidates, picks, size).batch;
}

// Freeze each round when it opens so a pick never moves another button.
export function tasteRound(
  candidates: SectionItem[],
  picks: SectionItem[],
  previous: TasteRound[] = [],
): TasteRound {
  const { batch, focus } = mix(candidates, picks, ROUND_SIZE, previous);
  return {
    ids: batch.map((item) => item.content_id),
    genres: focus.filter((genre) => batch.some((item) => item.genres?.includes(genre))),
  };
}
