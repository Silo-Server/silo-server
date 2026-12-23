/**
 * Split and join for a comma-separated list setting that the row editor shows one entry per
 * row. The setting stays one string; the server trims, lowercases, removes repeats and
 * validates it when it is saved.
 */

const SEPARATOR = ",";

/** The rows a saved value rebuilds into: the value split at commas. An empty value gives none. */
export function splitAddressList(value: string): string[] {
  return value === "" ? [] : value.split(SEPARATOR);
}

/**
 * The value that the rows stage: every row split at commas (a pasted list in one row becomes
 * several entries), each piece trimmed, empty pieces dropped, order kept.
 */
export function joinAddressRows(rows: readonly string[]): string {
  return rows
    .flatMap((row) => row.split(SEPARATOR))
    .map((piece) => piece.trim())
    .filter((piece) => piece !== "")
    .join(SEPARATOR);
}
