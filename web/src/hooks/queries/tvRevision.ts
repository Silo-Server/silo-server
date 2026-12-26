import type { QueryClient } from "@tanstack/react-query";

/**
 * The lineup revision a profile's cache follows, and the one rule every TV
 * read is judged by.
 *
 * A revision is opaque: two of them can be told apart, not ordered. So
 * "newer" comes from the order things happen in, never from the values. The
 * cache holds the current revision and a generation, which counts the times
 * the revision has changed. A read takes a ticket (the generation) when it
 * starts; when it answers, its revision is:
 *
 * - current: the revision the cache holds, or the first one it ever hears
 *   (that one is a baseline, not a change: the generation stays);
 * - newer: another one, from a read that started at the current generation:
 *   the server moved since the cache last heard. The revision changes to it
 *   and the generation goes up, once;
 * - older: another one, from a read that started before the revision last
 *   changed: news older than what the cache holds. It changes nothing; the
 *   read is made again under the current revision.
 *
 * Two servers that briefly disagree are followed in the order their answers
 * arrive. A read can move the revision at most once, and only a read started
 * after the last move can move it again, so the cache follows the servers
 * one round trip at a time until they agree. An event from the server says
 * the revision outright, and is taken as it comes.
 */
export interface LineupTicket {
  readonly generation: number;
}

export type RevisionVerdict = "current" | "newer" | "older";

interface RevisionState {
  /** Undefined until one is heard. */
  revision: string | undefined;
  generation: number;
  listeners: Set<() => void>;
}

const states = new WeakMap<QueryClient, Map<string, RevisionState>>();

function stateOf(queryClient: QueryClient, profileKey: string): RevisionState {
  let byProfile = states.get(queryClient);
  if (!byProfile) {
    byProfile = new Map();
    states.set(queryClient, byProfile);
  }
  let state = byProfile.get(profileKey);
  if (!state) {
    state = { revision: undefined, generation: 0, listeners: new Set() };
    byProfile.set(profileKey, state);
  }
  return state;
}

function moveTo(state: RevisionState, revision: string, change: boolean) {
  state.revision = revision;
  if (change) state.generation += 1;
  for (const listener of state.listeners) listener();
}

/** Taken as a read starts: what its answer is judged against. */
export function takeLineupTicket(queryClient: QueryClient, profileKey: string): LineupTicket {
  return { generation: stateOf(queryClient, profileKey).generation };
}

/** Judges the revision a read answered with; a newer one becomes the current one. */
export function judgeLineupRevision(
  queryClient: QueryClient,
  profileKey: string,
  ticket: LineupTicket,
  revision: string,
): RevisionVerdict {
  const state = stateOf(queryClient, profileKey);
  if (state.revision === revision) return "current";
  if (state.revision === undefined) {
    moveTo(state, revision, false);
    return "current";
  }
  if (ticket.generation !== state.generation) return "older";
  moveTo(state, revision, true);
  return "newer";
}

/** A revision the server said outright (an event): taken as it comes. */
export function pushLineupRevision(queryClient: QueryClient, profileKey: string, revision: string) {
  const state = stateOf(queryClient, profileKey);
  if (state.revision !== revision) moveTo(state, revision, state.revision !== undefined);
}

/** The revision the cache holds; undefined before it has heard one. */
export function lineupRevisionOf(queryClient: QueryClient, profileKey: string): string | undefined {
  return stateOf(queryClient, profileKey).revision;
}

/**
 * What a cache key names the lineup by: "?" until the revision first changes
 * (what was read before that is of the first one heard, whenever it was
 * heard), then the revision. Hearing the first revision moves no key, so a
 * read on its way under "?" is not left behind for a second one.
 */
export function lineupKeyOf(queryClient: QueryClient, profileKey: string): string {
  const state = stateOf(queryClient, profileKey);
  return state.generation === 0 || !state.revision ? "?" : state.revision;
}

/** Calls `listener` whenever the revision changes. */
export function subscribeLineupRevision(
  queryClient: QueryClient,
  profileKey: string,
  listener: () => void,
): () => void {
  const state = stateOf(queryClient, profileKey);
  state.listeners.add(listener);
  return () => void state.listeners.delete(listener);
}

/**
 * A read whose every answer was older news: the lineup kept moving while it
 * was out, as often as it is read again. The read fails rather than keep an
 * old lineup's answer; the caller's error and retry take it from there.
 */
export class LineupStaleError extends Error {
  constructor() {
    super("The lineup kept changing while it was read.");
    this.name = "LineupStaleError";
  }
}

/**
 * Forgets every profile's lineup on this client: the cache was cleared (a
 * sign-out, another account or profile), so nothing heard before it holds.
 * The next answer is a first again. Those that follow a revision hear it.
 */
export function forgetLineupRevisions(queryClient: QueryClient) {
  for (const state of states.get(queryClient)?.values() ?? []) {
    if (state.revision === undefined && state.generation === 0) continue;
    state.revision = undefined;
    state.generation = 0;
    for (const listener of state.listeners) listener();
  }
}

/**
 * The key an answer of `revision`, read on `ticket`, is kept under once it is
 * judged (see `lineupKeyOf`), without judging it: null for older news, which
 * is kept under none. Lets a reader store an answer where the view will look
 * for it before the cache hears of a new lineup.
 */
export function lineupKeyAfter(
  queryClient: QueryClient,
  profileKey: string,
  ticket: LineupTicket,
  revision: string,
): string | null {
  const state = stateOf(queryClient, profileKey);
  // As `judgeLineupRevision` would find. Current, or the first heard (a
  // baseline, which moves no generation): the key is as `lineupKeyOf` has it.
  if (state.revision === revision || state.revision === undefined) {
    return state.generation === 0 ? "?" : revision;
  }
  // Newer moves the generation, and the key to the revision; older is none.
  return ticket.generation === state.generation ? revision : null;
}
