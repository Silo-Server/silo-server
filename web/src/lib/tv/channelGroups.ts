/**
 * The keys of the two groups every channel list has, and how wide its
 * number column is. A collection and a source's own group have keys of
 * their own, made where the list is drawn.
 */
export const ALL_GROUP = "all";
export const FAVORITES_GROUP = "favorites";

/** The width, in characters, that every number of the list fits: at least two, at most eight. */
export function numberColumnChars(numbers: readonly (string | undefined)[]): number {
  let widest = 0;
  for (const number of numbers) if (number && number.length > widest) widest = number.length;
  return Math.min(8, Math.max(2, widest));
}
