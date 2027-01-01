import { V2ProblemError } from "@/api/v2/request";

/** The longest search the server takes; the search boxes take no more. */
export const SEARCH_MAX_CHARS = 200;

/** A search as it came from an address, no longer than a box would take. */
export const cappedSearch = (text: string) => text.slice(0, SEARCH_MAX_CHARS);

/** The server refused the words themselves: asking the same again answers the same. */
export const isSearchRefused = (error: unknown): boolean =>
  error instanceof V2ProblemError && error.problemType === "validation_failed";
