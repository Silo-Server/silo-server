/** A season the library has none of, as listCatalogItemUnavailableSeasons answers it. */
export interface UnavailableSeasonLike {
  season_number: number;
  state: "missing" | "upcoming";
}

/** One card in a series' season row. */
export type SeasonPickerEntry<S, U> =
  | { kind: "season"; season: S }
  | { kind: "unavailable"; season: U }
  | { kind: "missingRun"; seasons: [U, ...U[]] };

/**
 * Merges the seasons the library has with the ones it has none of into the
 * season row, in season order. Consecutive missing seasons (no season the
 * library has, and no upcoming season, between them) of more than one become
 * one run card; gaps in numbering alone do not break a run. Upcoming seasons
 * are never folded. An unavailable season the library now has is dropped.
 */
export function buildSeasonPickerEntries<
  S extends { season_number: number },
  U extends UnavailableSeasonLike,
>(seasons: S[], unavailable: U[]): SeasonPickerEntry<S, U>[] {
  const have = new Set(seasons.map((season) => season.season_number));
  const merged: ({ kind: "season"; season: S } | { kind: "unavailable"; season: U })[] = [
    ...seasons.map((season) => ({ kind: "season" as const, season })),
    ...unavailable
      .filter((season) => !have.has(season.season_number))
      .map((season) => ({ kind: "unavailable" as const, season })),
  ].sort((a, b) => a.season.season_number - b.season.season_number);

  const entries: SeasonPickerEntry<S, U>[] = [];
  let run: U[] = [];
  const flush = () => {
    const [first, ...rest] = run;
    if (first && rest.length > 0) entries.push({ kind: "missingRun", seasons: [first, ...rest] });
    else if (first) entries.push({ kind: "unavailable", season: first });
    run = [];
  };
  for (const entry of merged) {
    if (entry.kind === "unavailable" && entry.season.state === "missing") {
      run.push(entry.season);
      continue;
    }
    flush();
    entries.push(entry);
  }
  flush();
  return entries;
}
