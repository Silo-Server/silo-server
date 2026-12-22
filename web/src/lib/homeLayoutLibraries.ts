import type { HomeLayoutLibrary } from "@/lib/homeLayoutTransfer";
import {
  libraryChoiceValue,
  OLDER_INCLUDE_KEYS,
  storedLibraryChoice,
} from "@/lib/homeRows/libraryChoice";

// How a home layout import reads and rewrites the library IDs in a section's config.

export function isPositiveInteger(value: unknown): value is number {
  return typeof value === "number" && Number.isInteger(value) && value > 0;
}

// Config members holding library IDs, read the way the backend reads them.
const LIBRARY_ID_KEYS = ["filter_library_id", "generated_library_id", "library_id"] as const;
const LIBRARY_ID_LIST_KEYS = ["filter_library", "filter_library_ids", "library_ids"] as const;

// Rewrites the library IDs in a config through the map, or returns null when
// one of them has no library here.
export function remapConfigLibraries(
  config: Record<string, unknown>,
  libraries: Map<number, HomeLayoutLibrary>,
): Record<string, unknown> | null {
  const next = { ...config };
  const choice = storedLibraryChoice(config);
  if (choice) {
    // The server reads the choice alone, so the older keys only named libraries it ignores.
    for (const key of OLDER_INCLUDE_KEYS) delete next[key];
    const ids = choice.library_ids.map((id) => libraries.get(id)?.id);
    // A library with no match here has nothing to leave out; one to show does.
    if (choice.mode === "only" && ids.includes(undefined)) return null;
    const known = ids.filter((id) => id !== undefined);
    next.library_choice = libraryChoiceValue(
      known.length > 0
        ? { mode: choice.mode, library_ids: known }
        : { mode: "all", library_ids: [] },
    );
  }
  for (const key of LIBRARY_ID_KEYS) {
    const value = next[key];
    if (!isPositiveInteger(value)) continue;
    const mapped = libraries.get(value);
    if (!mapped) return null;
    next[key] = mapped.id;
  }
  for (const key of LIBRARY_ID_LIST_KEYS) {
    const value = next[key];
    if (!Array.isArray(value)) continue;
    const ids: unknown[] = [];
    for (const id of value) {
      if (!isPositiveInteger(id)) {
        ids.push(id);
        continue;
      }
      const mapped = libraries.get(id);
      if (!mapped) return null;
      ids.push(mapped.id);
    }
    next[key] = ids;
  }
  return next;
}

function positiveIds(value: unknown): number[] {
  if (isPositiveInteger(value)) return [value];
  return Array.isArray(value) ? value.filter(isPositiveInteger) : [];
}

// Whether each library filter in a config names at least one library the
// profile can open, read the way the server reads it: library_choice alone when
// there is one (only "only" names libraries to show), else filter_library_ids
// together with filter_library_id, else library_ids; plus a custom filter's
// filter_library and an editorial section's library_id. An empty filter
// means every library. The server limits a section to the libraries the
// profile can open, so one reachable library is enough.
export function libraryFiltersReachable(
  config: Record<string, unknown>,
  libraries: Map<number, HomeLayoutLibrary>,
): boolean {
  const flat = [
    ...positiveIds(config.filter_library_ids),
    ...positiveIds(config.filter_library_id),
  ];
  const choice = storedLibraryChoice(config);
  const included = choice
    ? choice.mode === "only"
      ? choice.library_ids
      : []
    : flat.length > 0
      ? flat
      : positiveIds(config.library_ids);
  const filters = [included, positiveIds(config.filter_library), positiveIds(config.library_id)];
  return filters.every((ids) => ids.length === 0 || ids.some((id) => libraries.has(id)));
}
