import type { TVGroup, TVGroupList } from "@/api/v2/tv";

type GroupPageReader = (
  query: { limit?: number; cursor?: string },
  signal?: AbortSignal,
) => Promise<TVGroupList>;

/** The most groups the server gives a page. */
const GROUP_PAGE_LIMIT = 1000;

interface GroupList {
  /** Every group of the profile's channels, in the server's order (by name). */
  items: TVGroup[];
  lineupRevision: string;
}

/**
 * Reads every group of the profile's lineup: a source's own names for sets
 * of its channels ("News", "Sports"), each with how many of the profile's
 * channels are in it. The caller restarts the read if a cursor expires.
 */
export async function loadGroups(
  readPage: GroupPageReader,
  signal?: AbortSignal,
): Promise<GroupList> {
  const items: TVGroup[] = [];
  const seen = new Set<string>();
  let lineupRevision = "";
  let cursor: string | undefined;
  const cursors = new Set<string>();
  for (;;) {
    signal?.throwIfAborted();
    const before = items.length;
    const page = await readPage({ limit: GROUP_PAGE_LIMIT, ...(cursor ? { cursor } : {}) }, signal);
    lineupRevision = page.lineup_revision;
    for (const group of page.items) {
      const key = groupKey(group.name);
      if (seen.has(key)) continue;
      seen.add(key);
      items.push(group);
    }
    if (!page.page?.has_more) break;
    const next = page.page.next_cursor;
    if (!next || cursors.has(next) || items.length === before) {
      throw new Error("Group pagination did not advance.");
    }
    cursors.add(next);
    cursor = next;
  }
  return { items, lineupRevision };
}

/**
 * What makes two names one group, as the server reads a name: composed one
 * way, its ends trimmed and each run of spaces as one. Case counts: "News"
 * and "news" are two groups of one lineup, each with its own channels.
 */
export const groupKey = (name: string): string => name.normalize("NFC").trim().replace(/\s+/g, " ");

export const sameGroup = (a: string | null | undefined, b: string | null | undefined): boolean =>
  a != null && b != null && groupKey(a) === groupKey(b);

/**
 * The groups (or anything else with a name, such as collections) whose
 * names hold what was typed, in their order: every word typed must be
 * somewhere in the name, without regard to case.
 */
export function matchingGroups<T extends { name: string }>(
  groups: readonly T[],
  typed: string,
): T[] {
  // Finding a name is not telling two apart: here case is let go.
  const fold = (text: string) => groupKey(text).toLowerCase();
  const words = fold(typed).split(/\s+/).filter(Boolean);
  if (words.length === 0) return [...groups];
  return groups.filter((group) => {
    const name = fold(group.name);
    return words.every((word) => name.includes(word));
  });
}
