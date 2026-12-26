import { patchChannel } from "./tvPatch";
import {
  forgetLineupRevisions,
  judgeLineupRevision,
  lineupKeyAfter,
  LineupStaleError,
  lineupKeyOf,
  lineupRevisionOf,
  pushLineupRevision,
  subscribeLineupRevision,
  takeLineupTicket,
  type LineupTicket,
  type RevisionVerdict,
} from "./tvRevision";
import { keyProfile, tvKeys, type ProfileId } from "./tvKeys";
import { useCallback, useEffect, useMemo, useState, useSyncExternalStore } from "react";
import {
  hashKey,
  queryOptions,
  useMutation,
  useQueries,
  useQuery,
  useQueryClient,
  type Query,
  type QueryClient,
  type QueryKey,
  type UseQueryResult,
} from "@tanstack/react-query";
import { RequestLimiter } from "@/lib/requestLimiter";
import { isPersonalChannelId } from "@/lib/tv/guide";
import {
  GUIDE_BLOCK_ROWS,
  LineupMovedError,
  followsPrograms,
  guideFilterKey,
  onNowFilterKey,
  type OnNowListFilter,
  guideFilterQuery,
  readGuideBlock,
  type GuideBlock,
  type GuideListFilter,
} from "@/lib/tv/guideBlocks";
import {
  isInvalidTVCursor,
  isTVDisabled,
  readTVCapabilities,
  readTVChannel,
  readTVChannels,
  readTVCollections,
  readTVGuidePage,
  readTVOnNowPage,
  readTVProgram,
  setTVCollectionHidden,
  setTVFavorite,
  tuneTVChannel,
  type TVCapabilities,
  type TVCollectionList,
  type TVOnNowItem,
  type TVOnNowPage,
} from "@/api/v2/tv";
import { fetchPersonalChannel } from "@/api/v2/personalChannels";
import {
  isNotFoundProblem,
  isTransientV2Error,
  v2RetryDelayMs,
  V2ProblemError,
} from "@/api/v2/request";
import { useEventChannel } from "@/components/realtimeEventsContext";
import { tellTVSessionEnded } from "@/lib/tv/sessionEnded";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { artworkQuery } from "@/lib/artworkWidths";
import { noteServerClockOffset } from "@/lib/tv/serverClock";

export { tvKeys };

/**
 * The reads that follow the schedule: guide windows and On Now. One filter
 * for both, so every reload that drops guide pages reads On Now again too.
 * Without `blocks`, the blocks kept by lineup (the guide's and On Now's) are
 * left out: a lineup change re-keys them, and they are read under the new key.
 */
function scheduleReads(profileId: ProfileId, blocks = true) {
  const roots = [tvKeys.guides(profileId), tvKeys.onNows(profileId)];
  const blockRoots = [tvKeys.guideBlocks(profileId), tvKeys.onNowBlocks(profileId)];
  const under = (key: QueryKey, root: readonly string[]) =>
    root.every((part, index) => key[index] === part);
  return {
    predicate: ({ queryKey, state }: Query) =>
      // A schedule update cannot correct invalid search terms.
      !(state.error instanceof V2ProblemError && state.error.status === 422) &&
      roots.some((root) => under(queryKey, root)) &&
      (blocks || !blockRoots.some((root) => under(queryKey, root))),
  };
}

export function useTVProfileId(): ProfileId {
  return useCurrentProfile().profile?.id ?? null;
}

// Only transport failures and temporary server errors get a timed retry.
// readOfLineup owns the separate budget for restarting an obsolete read.
export function retryTVRead(failureCount: number, error: unknown) {
  return failureCount < 2 && isTransientV2Error(error);
}

/**
 * A TV read that answers "TV channels are off" is the news that they were
 * turned off: the capability is read again, and every screen that depends on
 * it follows. The event that says so does not arrive while the socket is down.
 */
export function noteTVReadFailure(queryClient: QueryClient, profileId: ProfileId, error: unknown) {
  if (!isTVDisabled(error)) return;
  void queryClient.invalidateQueries({ queryKey: tvKeys.capabilities(profileId) });
}

export async function tvRead<T>(
  queryClient: QueryClient,
  profileId: ProfileId,
  read: () => Promise<T>,
): Promise<T> {
  try {
    return await read();
  } catch (error) {
    noteTVReadFailure(queryClient, profileId, error);
    throw error;
  }
}

// ---------------------------------------------------------------------------
// Lineup revision
// ---------------------------------------------------------------------------

/** What one profile's TV cache was read under, and the reloads in progress. */
interface LineupSync {
  /** The reload after this profile's own write, while it runs. */
  ownReload: Promise<unknown> | null;
  /** The events socket delivered a snapshot to this tab before. */
  sawSnapshot: boolean;
  guideReloading: boolean;
  guideReloadAgain: boolean;
  /** The guides went stale while the tab was hidden; they are read on its return. */
  guideReloadOwed: boolean;
  /** A reload asked for covers the guide's blocks (a schedule change), not only On Now. */
  guideReloadBlocks: boolean;
  /** The lineup changed while the tab was hidden: the lists are read on its return. */
  lineupReloadOwed: boolean;
}

const lineupSyncs = new WeakMap<QueryClient, Map<string, LineupSync>>();

/**
 * Forgets what TV heard on this client, with the cache it is cleared with (a
 * sign-out, another account or profile): the lineup revisions, and whether a
 * snapshot came. The next snapshot is the tab's first again, and reloads nothing.
 */
export function forgetTVState(queryClient: QueryClient) {
  forgetLineupRevisions(queryClient);
  lineupSyncs.delete(queryClient);
  // The blocks the cache held are gone with it.
  const reads = blockReads.get(queryClient);
  reads?.landing.clear();
  reads?.used.clear();
}

function lineupSync(queryClient: QueryClient, profileId: ProfileId): LineupSync {
  let byProfile = lineupSyncs.get(queryClient);
  if (!byProfile) {
    byProfile = new Map();
    lineupSyncs.set(queryClient, byProfile);
  }
  let sync = byProfile.get(keyProfile(profileId));
  if (!sync) {
    sync = {
      ownReload: null,
      sawSnapshot: false,
      guideReloading: false,
      guideReloadAgain: false,
      guideReloadOwed: false,
      guideReloadBlocks: false,
      lineupReloadOwed: false,
    };
    byProfile.set(keyProfile(profileId), sync);
  }
  return sync;
}

/** Marks the lists stale and reads the ones on screen again; a read already on its way is kept. */
function reloadLineup(queryClient: QueryClient, profileId: ProfileId) {
  const sync = lineupSync(queryClient, profileId);
  // A hidden tab reads nothing: the lists are marked stale, and read on its return.
  if (typeof document !== "undefined" && document.visibilityState === "hidden") {
    sync.lineupReloadOwed = true;
    return queryClient.invalidateQueries(
      { queryKey: tvKeys.lineup(profileId), refetchType: "none" },
      { cancelRefetch: false },
    );
  }
  sync.lineupReloadOwed = false;
  return queryClient.invalidateQueries(
    { queryKey: tvKeys.lineup(profileId) },
    { cancelRefetch: false },
  );
}

/**
 * The lists, the guides and On Now, read again once; reads already on their
 * way are kept, and the guides follow `reloadGuides` (one more pass after a
 * read in flight, nothing while the tab is hidden).
 */
function reloadLineupAndGuides(queryClient: QueryClient, profileId: ProfileId) {
  // The guide's blocks are keyed by the lineup: a new one is read under its
  // own keys, where it is shown. Only On Now is read again here.
  reloadGuides(queryClient, profileId, false);
  return reloadLineup(queryClient, profileId);
}

/**
 * Reads the guides and On Now on screen again, without ever cutting a read short. A read
 * of a window is many requests; a steady stream of events that each restarted
 * it would keep the guide from ever finishing. Requests made while a reload
 * runs are answered by one more reload after it.
 *
 * A hidden tab reads nothing: the events socket reconnects every few minutes
 * and each reconnect asks for this, which for a large lineup is many requests
 * nobody is looking at. The guides are marked stale and read once when the
 * tab is back (`reloadGuidesOwed`).
 */
function reloadGuides(queryClient: QueryClient, profileId: ProfileId, blocks = true) {
  const sync = lineupSync(queryClient, profileId);
  // A reload asked for while another waits covers the guide's blocks if either does.
  sync.guideReloadBlocks ||= blocks;
  if (typeof document !== "undefined" && document.visibilityState === "hidden") {
    sync.guideReloadOwed = true;
    void queryClient.invalidateQueries(
      { ...scheduleReads(profileId, blocks), refetchType: "none" },
      { cancelRefetch: false },
    );
    return;
  }
  sync.guideReloadOwed = false;
  if (sync.guideReloading) {
    sync.guideReloadAgain = true;
    return;
  }
  sync.guideReloading = true;
  const filter = scheduleReads(profileId, sync.guideReloadBlocks);
  const withBlocks = sync.guideReloadBlocks;
  sync.guideReloadBlocks = false;
  // A read that was already on its way started before the change that asked
  // for this reload: it is left to finish, and one more follows it. The
  // invalidation waits for those a view shows; one read ahead has none, so
  // it is waited for here, or the next pass would find it still on its way.
  const inFlight = queryClient.getQueryCache().findAll({ ...filter, fetchStatus: "fetching" });
  const joined = inFlight.length > 0;
  void queryClient
    .invalidateQueries(filter, { cancelRefetch: false })
    .catch(() => {})
    .then(() => settled(queryClient, inFlight))
    .then(() => {
      sync.guideReloading = false;
      if (!joined && !sync.guideReloadAgain) return;
      sync.guideReloadAgain = false;
      reloadGuides(queryClient, profileId, withBlocks);
    });
}

/** Resolves once none of `queries` is being read. */
function settled(queryClient: QueryClient, queries: readonly Query[]): Promise<void> {
  const busy = () => queries.some((query) => query.state.fetchStatus === "fetching");
  if (!busy()) return Promise.resolve();
  return new Promise((resolve) => {
    const stop = queryClient.getQueryCache().subscribe(() => {
      if (busy()) return;
      stop();
      resolve();
    });
  });
}

/**
 * The tab is visible again: reads the lists and the guides once if they went
 * stale while it was hidden, as much of them as was owed (On Now alone, or
 * the guide's blocks too).
 */
export function reloadGuidesOwed(queryClient: QueryClient, profileId: ProfileId) {
  const sync = lineupSync(queryClient, profileId);
  if (sync.lineupReloadOwed) void reloadLineup(queryClient, profileId);
  // The blocks owed, if any, are in `guideReloadBlocks` already.
  if (sync.guideReloadOwed) reloadGuides(queryClient, profileId, false);
}

/**
 * Judges the revision a TV read answered with, by the read's ticket (see
 * `tvRevision`). A newer one is a change of the lineup: the lists and the
 * guides are read again. The answer that brought the news is fresh as it is.
 */
export function noteLineupRevision(
  queryClient: QueryClient,
  profileId: ProfileId,
  revision: string,
  ticket: LineupTicket,
): RevisionVerdict {
  const verdict = judgeLineupRevision(queryClient, keyProfile(profileId), ticket, revision);
  if (verdict === "newer") void reloadLineupAndGuides(queryClient, profileId);
  return verdict;
}

/** Taken as a TV read starts: what its answer's revision is judged by. */
export function lineupTicket(queryClient: QueryClient, profileId: ProfileId): LineupTicket {
  return takeLineupTicket(queryClient, keyProfile(profileId));
}

/** The lineup revision the profile's cache holds, as last heard. */
export function currentLineupRevision(queryClient: QueryClient, profileId: ProfileId) {
  return lineupRevisionOf(queryClient, keyProfile(profileId));
}

/**
 * What the guide's block keys name the lineup by, kept up to date in a
 * component: "?" until the revision first changes, then the revision (see
 * `lineupKeyOf`).
 */
export function useLineupKey(): string {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const profileKey = keyProfile(profileId);
  return useSyncExternalStore(
    useCallback(
      (listener: () => void) => subscribeLineupRevision(queryClient, profileKey, listener),
      [queryClient, profileKey],
    ),
    () => lineupKeyOf(queryClient, profileKey),
  );
}

/** Retries of a read whose answer was older news than the cache holds. */
const OLDER_ANSWER_RETRIES = 2;

/**
 * A TV read under the revision rule: its ticket taken as it starts, its
 * answer judged as it comes. An answer of an older lineup than the cache
 * holds is not kept: the read is made again, under the current one. A read
 * whose pages the lineup changed between (a refused cursor, a block of two
 * lineups) is made again whole too.
 */
export async function readOfLineup<T>(
  queryClient: QueryClient,
  profileId: ProfileId,
  read: () => Promise<T>,
  revisionOf: (answer: T) => string | null | undefined,
  /**
   * Called with each answer before its revision is judged (and announced,
   * when it is new), with the key it is kept under once judged: null for an
   * answer that is older news.
   */
  beforeJudging?: (answer: T, revision: string, key: string | null) => void,
): Promise<{ answer: T; verdict: RevisionVerdict }> {
  for (let attempt = 0; ; attempt++) {
    const ticket = lineupTicket(queryClient, profileId);
    let answer: T;
    try {
      answer = await tvRead(queryClient, profileId, read);
    } catch (error) {
      const moved = error instanceof LineupMovedError || isInvalidTVCursor(error);
      if (moved && attempt < OLDER_ANSWER_RETRIES) continue;
      throw error;
    }
    const revision = revisionOf(answer);
    if (!revision) return { answer, verdict: "current" };
    beforeJudging?.(
      answer,
      revision,
      lineupKeyAfter(queryClient, keyProfile(profileId), ticket, revision),
    );
    const verdict = noteLineupRevision(queryClient, profileId, revision, ticket);
    if (verdict !== "older") return { answer, verdict };
    // Leave the error for a manual retry once the restart budget is spent.
    if (attempt >= OLDER_ANSWER_RETRIES) throw new LineupStaleError();
  }
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

const capabilitiesQuery = (profileId: string | null) => ({
  queryKey: tvKeys.capabilities(profileId),
  queryFn: ({ signal }: { signal?: AbortSignal }) => readTVCapabilities(signal),
  staleTime: 5 * 60 * 1000,
});

/** The capability document, from what the app has read of it or else from the server. */
export const fetchTVCapabilities = (queryClient: QueryClient, profileId: string | null) =>
  queryClient.fetchQuery(capabilitiesQuery(profileId));

/**
 * The administrator's default of the live buffer setting, in seconds, for a
 * profile that has live channels on a server that knows the setting. Undefined
 * for every other, which is not offered it.
 */
export function useLiveBufferDefault(): number | undefined {
  const profileId = useTVProfileId();
  const { data } = useQuery({
    queryKey: tvKeys.capabilities(profileId),
    queryFn: ({ signal }) => readTVCapabilities(signal),
    enabled: profileId !== null,
    staleTime: 5 * 60 * 1000,
  });
  return data?.allowed && data.supported_modes.includes("live")
    ? data.live_buffer_default_seconds
    : undefined;
}

/**
 * Whether the acting profile has Live TV: TV channels are on and the profile
 * may use them. False until the capability document says so, so nothing that
 * depends on it shows early.
 */
export function useLiveTVAvailable(options?: { enabled?: boolean }): {
  available: boolean;
  personal: TVCapabilities["personal_channels"];
  channelVisibility: boolean;
  showServerChannels: boolean;
  /** The profile may have On Now rows on Home; false: it has none to read. */
  homeRows: boolean;
  isPending: boolean;
  isError: boolean;
  refetch: () => void;
} {
  const profileId = useTVProfileId();
  const query = useQuery({
    ...capabilitiesQuery(profileId),
    enabled: (options?.enabled ?? true) && profileId !== null,
  });
  const available = query.data?.state === "available" && query.data.allowed;
  return {
    available,
    personal: available ? query.data?.personal_channels : undefined,
    channelVisibility: available && query.data?.channel_visibility === true,
    showServerChannels: query.data?.show_server_channels !== false,
    homeRows:
      query.data?.state === "available" && query.data.allowed && query.data.home_rows === true,
    isPending: query.isPending,
    isError: query.isError,
    refetch: () => void query.refetch(),
  };
}

/** The page or Home has already checked TV access. Observe that decision without starting another read. */
export function usePersonalLineup() {
  return useLiveTVAvailable({ enabled: false }).personal?.can_read === true;
}

/** The collections read: the collections, and how many listed channels none of them holds. */
function useTVCollectionList<T>(
  select: (list: TVCollectionList) => T,
  options?: { includeHidden?: boolean; enabled?: boolean },
) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const includeHidden = options?.includeHidden ?? false;
  const includePersonal = usePersonalLineup();
  return useQuery({
    queryKey: tvKeys.collections(profileId, includeHidden, includePersonal),
    queryFn: async ({ signal }) => {
      const { answer: list } = await readOfLineup(
        queryClient,
        profileId,
        () => readTVCollections(includeHidden, signal, includePersonal),
        (answer) => answer.lineup_revision,
      );
      return list;
    },
    select,
    enabled: options?.enabled ?? true,
    staleTime: 60 * 1000,
    retry: retryTVRead,
  });
}

const collectionsOf = (list: TVCollectionList) => list.items;
const uncollectedOf = (list: TVCollectionList) => list.uncollected_count;

export function useTVCollections(options?: { includeHidden?: boolean; enabled?: boolean }) {
  return useTVCollectionList(collectionsOf, options);
}

/**
 * How many of the listed channels no collection the profile is shown holds:
 * the length of On Now's "Other channels" shelf, from the collections read.
 */
export function useTVUncollectedCount(options?: { enabled?: boolean }) {
  return useTVCollectionList(uncollectedOf, options);
}

class PersonalChannelPending extends Error {}

// During a rebuild an owned channel disappears from the lineup. Only a
// successful viewer read can start playback. A pending definition lets the
// player retry that read without dropping an already playing program.
async function readForPlayback<T>(
  client: QueryClient,
  profileId: ProfileId,
  read: (id: string, signal?: AbortSignal) => Promise<T>,
  id: string,
  signal: AbortSignal,
  retryReady = true,
): Promise<T> {
  try {
    return await read(id, signal);
  } catch (error) {
    if (!isNotFoundProblem(error) || signal.aborted || !isPersonalChannelId(id)) throw error;
    const caps = client.getQueryData<TVCapabilities>(tvKeys.capabilities(profileId));
    if (!caps?.personal_channels?.can_read) throw error;
    const detail = await fetchPersonalChannel(id, signal).catch((problem: unknown) => {
      if (isTransientV2Error(problem)) throw problem;
      throw error;
    });
    if (detail.channel.build_state === "pending") throw new PersonalChannelPending();
    // Publication may have finished between reads. Retry once immediately,
    // checking for another edit if the channel disappears again.
    if (retryReady && detail.channel.build_state === "ready") {
      return readForPlayback(client, profileId, read, id, signal, false);
    }
    throw error;
  }
}

/** One channel by id, also one the profile hid from its lists (`listed: false`). */
export function useTVChannel(channelId: string | undefined, options?: { resume?: boolean }) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useQuery({
    queryKey: tvKeys.channel(profileId, channelId ?? ""),
    queryFn: ({ signal }) =>
      tvRead(queryClient, profileId, () =>
        options?.resume
          ? readForPlayback(queryClient, profileId, readTVChannel, channelId!, signal)
          : readTVChannel(channelId!, signal),
      ),
    enabled: !!channelId,
    staleTime: options?.resume ? 0 : 60 * 1000,
    // Five retries give a restart about half a minute. If visibility is
    // still unknown, return to the guide and keep the last channel.
    retry: options?.resume
      ? (attempt, error) =>
          attempt < 5 && (error instanceof PersonalChannelPending || isTransientV2Error(error))
      : retryTVRead,
    retryDelay: (attempt, error) => v2RetryDelayMs(error, Math.min(1000 * 2 ** attempt, 30_000)),
  });
}

/** Server channels sort numbered first. A personal channel never has a number. */
export function useTVNumberEntry() {
  const profileId = useTVProfileId();
  const { channelVisibility, showServerChannels } = useLiveTVAvailable({ enabled: false });
  const first = useQuery({
    queryKey: [...tvKeys.lineup(profileId), "numbered"],
    queryFn: async ({ signal }) =>
      Boolean((await readTVChannels({ limit: 1 }, signal)).items[0]?.number),
    enabled: channelVisibility && showServerChannels,
    staleTime: 60 * 1000,
    retry: retryTVRead,
  });
  return !channelVisibility || (showServerChannels && first.data === true);
}

// ---------------------------------------------------------------------------
// The Full Guide's blocks
// ---------------------------------------------------------------------------

const SEARCH_REFRESH_MS = 60_000;
/** An index still building can finish well before the next program change. */
export const searchRefreshMs = (partial?: boolean) => (partial ? 5_000 : SEARCH_REFRESH_MS);

/** Block reads in flight at once, for one app: what is on screen goes first. */
const GUIDE_BLOCK_CONCURRENCY = 4;
/** What is on screen, and what is read ahead while the page is idle. */
export const GUIDE_PRIORITY_VISIBLE = 0;
export const GUIDE_PRIORITY_AHEAD = 1;
/**
 * Blocks holding rows that one app keeps, most recently used first. The bound
 * holds at every moment a block comes in: the ones used longest ago go then.
 * A block asked for holds no rows until it is read, and is not counted. A
 * block on screen or being read again is never dropped, so the bound is
 * exceeded only while those alone are more than it (they are a few screens).
 */
export const GUIDE_BLOCKS_KEPT = 64;

interface BlockReads {
  limiter: RequestLimiter;
  /** When each block was last on screen or read, by query hash. */
  used: Map<string, number>;
  /**
   * Blocks whose rows are about to land (read, not yet in the cache), by
   * query hash, with their profile's key part: room was made for them.
   */
  landing: Map<string, string>;
}
const blockReads = new WeakMap<QueryClient, BlockReads>();

export function guideBlockReads(queryClient: QueryClient): BlockReads {
  let reads = blockReads.get(queryClient);
  if (!reads) {
    reads = {
      limiter: new RequestLimiter(GUIDE_BLOCK_CONCURRENCY),
      used: new Map(),
      landing: new Map(),
    };
    blockReads.set(queryClient, reads);
    const landing = reads.landing;
    // A block about to land is landed (or its read ended) once its query
    // settles or goes.
    queryClient.getQueryCache().subscribe((event) => {
      if (!landing.has(event.query.queryHash)) return;
      if (
        event.type === "removed" ||
        (event.type === "updated" &&
          (event.action.type === "success" || event.query.state.fetchStatus === "idle"))
      ) {
        landing.delete(event.query.queryHash);
      }
    });
  }
  return reads;
}

export interface GuideBlockSpec extends GuideListFilter {
  filterKey: string;
  /** The lineup revision the block is asked under: the one the cache holds, "?" before it knows one. */
  revision: string;
  startMs: number;
  endMs: number;
  block: number;
}

/**
 * The query of one block. `priority` orders it among the other block reads:
 * on screen first, then what is read ahead. Reads wait their turn outside the
 * fetch, so a block that leaves the screen before its turn costs nothing.
 */
export function tvGuideBlockQuery(
  queryClient: QueryClient,
  profileId: ProfileId,
  spec: GuideBlockSpec,
  priority: number = GUIDE_PRIORITY_VISIBLE,
) {
  const keyOf = (revision: string) =>
    tvKeys.guideBlock(profileId, spec.filterKey, revision, spec.startMs, spec.endMs, spec.block);
  const queryKey = keyOf(spec.revision);
  const reads = guideBlockReads(queryClient);
  const read = async (signal: AbortSignal): Promise<GuideBlock> => {
    const { answer: block } = await reads.limiter.run(
      () =>
        readOfLineup(
          queryClient,
          profileId,
          () =>
            readGuideBlock(
              readTVGuidePage,
              {
                block: spec.block,
                startMs: spec.startMs,
                endMs: spec.endMs,
                collectionId: spec.collectionId,
                favoritesOnly: spec.favoritesOnly,
                includePersonal: spec.includePersonal,
                personalOnly: spec.personalOnly,
                group: spec.group,
                kind: spec.kind,
                q: spec.q,
                summaries: true,
              },
              { signal, artwork: artworkQuery("tvGuide") },
            ),
          (answer) => answer.lineupRevision,
          // An answer kept under another key than this one was asked under
          // (the lineup moved, by this answer, another read or an event) is
          // put there too, before the cache hears of a new lineup: the view
          // reading that key finds it and does not read it twice. Older news
          // is kept under no key.
          (answer, _revision, key) => {
            if (key === null || key === spec.revision) return;
            makeRoomForGuideBlock(queryClient, profileId, keyOf(key));
            queryClient.setQueryData(keyOf(key), answer);
          },
        ),
      { priority, signal, key: hashKey(queryKey) },
    );
    noteServerClockOffset(block.clockOffsetMs);
    // A read stopped meanwhile lands nothing: its answer is let go.
    if (!signal.aborted) makeRoomForGuideBlock(queryClient, profileId, queryKey);
    return block;
  };
  return queryOptions({
    queryKey,
    queryFn: ({ signal }) => read(signal),
    // Programs can enter or leave a search without a lineup or schedule event.
    staleTime: ({ state }) =>
      followsPrograms(spec) ? searchRefreshMs(state.data?.searchPartial) : Infinity,
    refetchOnWindowFocus: ({ state }) => followsPrograms(spec) && state.status === "success",
    refetchInterval: ({ state }) =>
      followsPrograms(spec) && state.status === "success"
        ? searchRefreshMs(state.data?.searchPartial)
        : false,
    retry: retryTVRead,
  });
}

/**
 * Makes room for the rows of the block `queryKey` names before they are put
 * in the cache, so that `GUIDE_BLOCKS_KEPT` holds at every moment.
 */
function makeRoomForGuideBlock(queryClient: QueryClient, profileId: ProfileId, queryKey: QueryKey) {
  const { landing } = guideBlockReads(queryClient);
  const cache = queryClient.getQueryCache();
  // A block whose read ended without its rows landing (stopped, or its query
  // gone) takes no room any more.
  for (const hash of landing.keys()) {
    if (cache.get(hash)?.state.fetchStatus !== "fetching") landing.delete(hash);
  }
  landing.set(hashKey(queryKey), keyProfile(profileId));
  trimGuideBlocks(queryClient, profileId);
}

/**
 * Drops the blocks holding rows used longest ago, past `GUIDE_BLOCKS_KEPT`,
 * counting those about to land; never one on screen, being read or landing.
 */
export function trimGuideBlocks(queryClient: QueryClient, profileId: ProfileId) {
  const reads = guideBlockReads(queryClient);
  const cache = queryClient.getQueryCache();
  // Blocks the cache let go of by itself are forgotten here too.
  for (const hash of reads.used.keys()) {
    if (!cache.get(hash)) reads.used.delete(hash);
  }
  const queries = cache
    .findAll({ queryKey: tvKeys.guideBlocks(profileId) })
    .filter((query) => query.state.data !== undefined);
  let coming = 0;
  for (const [hash, profile] of reads.landing) {
    if (profile === keyProfile(profileId) && cache.get(hash)?.state.data === undefined) coming++;
  }
  const over = queries.length + coming - GUIDE_BLOCKS_KEPT;
  if (over <= 0) return;
  const lastUse = (query: Query) =>
    Math.max(reads.used.get(query.queryHash) ?? 0, query.state.dataUpdatedAt);
  const idle = queries
    .filter(
      (query) =>
        query.getObserversCount() === 0 &&
        query.state.fetchStatus !== "fetching" &&
        !reads.landing.has(query.queryHash),
    )
    .sort((a, b) => lastUse(a) - lastUse(b));
  for (const query of idle.slice(0, over)) {
    reads.used.delete(query.queryHash);
    cache.remove(query);
  }
}

/**
 * Where a channel is in a list: one small read of the channel list opened
 * around it. The guide opens at the channel this device watched last, which
 * can be anywhere in a lineup of thousands. Null when the list does not hold
 * it; undefined while it is read.
 */
export function useTVRowOf(filter: GuideListFilter, channelId: string | null | undefined) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useQuery({
    ...tvRowOfQuery(queryClient, profileId, filter, channelId ?? ""),
    select: (place) => place.index,
    enabled: !!channelId,
    staleTime: 60 * 1000,
  });
}

/** Where a channel is in a list, null when the list does not hold it, and the list's length. */
export function tvRowOfQuery(
  queryClient: QueryClient,
  profileId: ProfileId,
  filter: GuideListFilter,
  channelId: string,
) {
  return {
    queryKey: tvKeys.rowOf(profileId, guideFilterKey(filter), channelId),
    queryFn: async ({
      signal,
    }: {
      signal: AbortSignal;
    }): Promise<{ index: number | null; total?: number }> => {
      try {
        const { answer: list } = await readOfLineup(
          queryClient,
          profileId,
          () =>
            readTVChannels({ limit: 1, around: channelId, ...guideFilterQuery(filter) }, signal),
          (answer) => answer.lineup_revision,
        );
        const at = list.items.findIndex((channel) => channel.id === channelId);
        return {
          index: at < 0 ? null : (list.position?.offset ?? 0) + at,
          total: list.position?.total,
        };
      } catch (error) {
        if (isNotFoundProblem(error)) return { index: null };
        throw error;
      }
    },
    retry: false,
  };
}

/**
 * How many channels a list holds: one read of a page of one channel, whose
 * `position.total` says it. The page's counts never read the whole lineup.
 */
export function useTVListCount(request: GuideListFilter, options?: { enabled?: boolean }) {
  const filter = { ...request, includePersonal: usePersonalLineup() };
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useQuery({
    queryKey: tvKeys.listCount(profileId, guideFilterKey(filter)),
    queryFn: async ({ signal }) => {
      const { answer: list } = await readOfLineup(
        queryClient,
        profileId,
        () => readTVChannels({ limit: 1, ...guideFilterQuery(filter) }, signal),
        (answer) => answer.lineup_revision,
      );
      return list.position?.total ?? 0;
    },
    enabled: options?.enabled ?? true,
    staleTime: 60 * 1000,
    retry: retryTVRead,
  });
}

// ---------------------------------------------------------------------------
// On Now
// ---------------------------------------------------------------------------

/** One block of an On Now list: its items, where it starts and the list's length. */
export interface OnNowBlock {
  items: TVOnNowItem[];
  offset: number;
  total: number;
  searchRevision?: string;
  searchPartial?: boolean;
  /** The lineup it was read under; none when the server did not say. */
  lineupRevision?: string;
}

/** Some blocks of an On Now list, as one (see `useTVOnNowBlocks`). */
export interface OnNowBlocks {
  /** The list's run read so far, in its order; undefined until its first block is in. */
  items: TVOnNowItem[] | undefined;
  /**
   * Every block read of the same lineup, in order, past any not in or that
   * failed: what a search looks through. Undefined until a block is in.
   */
  readItems: TVOnNowItem[] | undefined;
  /** The list's length by the server's count. */
  total: number | undefined;
  /** Rows by their position in the whole list, including past gaps. */
  byPosition: ReadonlyMap<number, TVOnNowItem>;
  /** Blocks came from different search results or repeated a channel. */
  drifted: boolean;
  searchPartial: boolean;
  /** The block each channel read came from. */
  blockOf: ReadonlyMap<string, number>;
  answeredAtMs: number;
  /** Some block is being read. */
  isFetching: boolean;
  /** The first block failed. A failed refresh may still have rows. */
  isError: boolean;
  error: unknown;
  /** A block after the first that failed. */
  failedBlock: number | undefined;
  /** What that block failed with. */
  failedError: unknown;
  /** What is given is of the lineup before: the one now is being read. */
  stale: boolean;
  /** Reads every block asked for again. A read already on its way is kept. */
  refresh: () => void;
  /** Reads these blocks again, and no other. */
  refreshBlocks: (blocks: Iterable<number>) => void;
  /** Reads again the blocks that failed. */
  retryFailed: () => void;
}

/** What one lineup's blocks give, before the lineup before is held in its place. */
interface OnNowRead extends Omit<OnNowBlocks, "stale"> {
  /** How many blocks the run holds. */
  runBlocks: number;
  /** Every block asked for has answered or failed. */
  settled: boolean;
}

/**
 * On Now for some blocks of a list, each one small read opened at the block's
 * offset: the On Now view's cards, a shelf's first ones, and what the Full
 * Guide's search looks through for a short program's title. Never the whole
 * lineup. `size` is the rows of a block (50, the guide's blocks), a shelf's
 * first few for a shelf.
 *
 * Blocks are kept by the lineup they were read under, as the guide's are, so
 * a list never puts two lineups' places side by side. After a change the
 * blocks are read under the new lineup, and the lineup before stays, whole,
 * until as many of the new one's are in (or all have answered): the list does
 * not shrink under the viewer, or jump back to its start.
 *
 * Each block is the answer for the instant it was read; the view reads the
 * ones on screen again when a program on them ends.
 */
export function useTVOnNowBlocks(
  request: OnNowListFilter,
  blocks: readonly number[],
  options?: { enabled?: boolean; size?: number },
): OnNowBlocks {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const includePersonal = usePersonalLineup();
  const filter = useMemo(() => ({ ...request, includePersonal }), [request, includePersonal]);
  const filterKey = onNowFilterKey(filter);
  const lineupKey = useLineupKey();
  const enabled = options?.enabled ?? true;
  const size = options?.size ?? GUIDE_BLOCK_ROWS;
  const asked = useMemo(() => (enabled ? blocks : []), [blocks, enabled]);
  const keyOf = useCallback(
    (lineup: string, block: number) =>
      // Under the On Now root, so every reload of the schedule reaches it.
      [...tvKeys.onNowBlocks(profileId), filterKey, lineup, size, block] as const,
    [filterKey, profileId, size],
  );
  const queries = useMemo(
    () =>
      asked.map((block) => ({
        queryKey: keyOf(lineupKey, block),
        queryFn: ({ signal }: { signal: AbortSignal }) =>
          readOnNowBlock(
            queryClient,
            profileId,
            { filter, block, size, signal },
            // An answer of another lineup than it was asked under is kept under
            // that lineup's key too, before the cache hears of it: the list
            // reading that key does not read it twice.
            (key, answer) => {
              if (key !== lineupKey) queryClient.setQueryData(keyOf(key, block), answer);
            },
          ),
        staleTime: SEARCH_REFRESH_MS,
        gcTime: SEARCH_REFRESH_MS,
        retry: retryTVRead,
      })),
    [asked, filter, keyOf, lineupKey, profileId, queryClient, size],
  );
  // Wrap `combine` in useCallback so TanStack Query skips re-running
  // combineOnNowBlocks (and avoids render-phase setHeld churn) on unrelated renders.
  const combine = useCallback(
    (results: UseQueryResult<OnNowBlock>[]) => combineOnNowBlocks(results, asked),
    [asked],
  );
  const own = useQueries({ queries, combine });

  // The last run given whole, held while the lineup's next one is read.
  const [held, setHeld] = useState<{
    profileId: ProfileId;
    filterKey: string;
    size: number;
    lineupKey: string;
    read: OnNowRead;
  } | null>(null);
  const sameList =
    held !== null &&
    held.profileId === profileId &&
    held.filterKey === filterKey &&
    held.size === size;
  const whole =
    own.items !== undefined &&
    (!sameList ||
      held.lineupKey === lineupKey ||
      own.settled ||
      own.runBlocks >= held.read.runBlocks);
  if (
    enabled &&
    whole &&
    (!sameList || held.lineupKey !== lineupKey || held.read.items !== own.items)
  ) {
    setHeld({ profileId, filterKey, size, lineupKey, read: own });
  }
  if (enabled && sameList && held.lineupKey !== lineupKey && !whole && !own.isError) {
    const before = held.read;
    return {
      ...own,
      items: before.items,
      readItems: before.readItems,
      total: before.total,
      blockOf: before.blockOf,
      byPosition: before.byPosition,
      searchPartial: before.searchPartial,
      stale: true,
    };
  }
  return { ...own, stale: false };
}

/**
 * One block of On Now: one read opened at its offset. A page the server cut
 * short of the block (its size limit) goes on by its cursor to the block's end.
 */
async function readOnNowBlock(
  queryClient: QueryClient,
  profileId: ProfileId,
  {
    filter,
    block,
    size,
    signal,
  }: { filter: OnNowListFilter; block: number; size: number; signal: AbortSignal },
  keep: (lineupKey: string, answer: OnNowBlock) => void,
): Promise<OnNowBlock> {
  const offset = block * size;
  const query = {
    ...guideFilterQuery(filter),
    ...(filter.uncollected ? { uncollected: true } : {}),
    ...artworkQuery("tvOnNow"),
  };
  const asBlock = (page: TVOnNowPage): OnNowBlock => {
    const at = page.position?.offset ?? offset;
    const end = at + page.items.length;
    const more = page.items.length === size && page.page?.has_more !== false;
    const total = page.position?.total ?? end;
    return {
      items: page.items,
      offset: at,
      // The last page ends the list even if its reported count is stale.
      total: more ? total : Math.min(total, end),
      searchRevision: page.search_revision,
      searchPartial: page.search_partial,
      lineupRevision: page.lineup_revision ?? undefined,
    };
  };
  // The server's clock against this one, as the block's first page said it:
  // its rest can take a while, and that is not the clocks being apart.
  let clockOffsetMs = 0;
  const { answer } = await readOfLineup(
    queryClient,
    profileId,
    async () => {
      const first = await readTVOnNowPage(
        { limit: size, ...(offset > 0 ? { offset } : {}), ...query },
        signal,
      );
      clockOffsetMs = Date.parse(first.server_time) - Date.now();
      let items = first.items;
      let page = first;
      const cursors = new Set<string>();
      while (
        page.items.length &&
        items.length < size &&
        page.page?.has_more &&
        page.page.next_cursor
      ) {
        if (cursors.has(page.page.next_cursor)) throw new Error("On Now cursor did not advance.");
        cursors.add(page.page.next_cursor);
        page = await readTVOnNowPage(
          { limit: size - items.length, cursor: page.page.next_cursor, ...query },
          signal,
        );
        if (
          page.lineup_revision !== first.lineup_revision ||
          page.search_revision !== first.search_revision
        )
          throw new LineupMovedError();
        items = [...items, ...page.items];
      }
      return { ...first, items, page: page.page };
    },
    (page) => page.lineup_revision,
    (page, _revision, key) => {
      if (key !== null) keep(key, asBlock(page));
    },
  );
  noteServerClockOffset(clockOffsetMs);
  return asBlock(answer);
}

/**
 * The blocks of an On Now list as one: re-run whenever an answer changes,
 * a star turned in the cache included, which keeps its answer's time.
 *
 * Blocks of one lineup only: the first block's, or with it not in, the first
 * one in.
 */
function combineOnNowBlocks(
  results: UseQueryResult<OnNowBlock>[],
  asked: readonly number[],
): OnNowRead {
  const first = results[0];
  const base = first?.data ?? results.find((result) => result.data)?.data;
  const byPosition = new Map<number, TVOnNowItem>();
  const blockOf = new Map<string, number>();
  const readItems: TVOnNowItem[] | undefined = base ? [] : undefined;
  const items: TVOnNowItem[] | undefined = first?.data ? [] : undefined;
  let runBlocks = 0;
  let drifted = false;
  for (const [at, { data }] of results.entries()) {
    if (!data || !base || data.lineupRevision !== base.lineupRevision) continue;
    if (data.searchRevision !== base.searchRevision) {
      drifted = true;
      continue;
    }
    if (data.total !== base.total) drifted = true;
    // A shelf shows only the uninterrupted run. The viewport and local
    // program matching can use a later page even if an earlier one failed.
    const contiguous = at === runBlocks;
    if (contiguous) runBlocks++;
    for (const [index, item] of data.items.entries()) {
      if (blockOf.has(item.channel.id)) {
        drifted = true;
        continue;
      }
      blockOf.set(item.channel.id, asked[at]!);
      byPosition.set(data.offset + index, item);
      readItems?.push(item);
      if (contiguous) items?.push(item);
    }
  }
  const failedAt = results.findIndex((result, at) => at > 0 && result.isError);
  return {
    items,
    readItems,
    total: base?.total,
    drifted,
    searchPartial: !!base?.searchPartial,
    byPosition,
    blockOf,
    answeredAtMs: Math.max(0, ...results.map((result) => result.dataUpdatedAt)),
    isFetching: results.some((result) => result.isFetching),
    isError: first?.isError === true,
    error: first?.error ?? null,
    failedBlock: failedAt < 0 ? undefined : asked[failedAt],
    failedError: failedAt < 0 ? null : results[failedAt]!.error,
    runBlocks,
    settled: results.every((result) => result.data !== undefined || result.isError),
    refresh: () => {
      for (const result of results) void result.refetch({ cancelRefetch: false });
    },
    refreshBlocks: (which) => {
      const wanted = new Set(which);
      results.forEach((result, at) => {
        if (wanted.has(asked[at]!)) void result.refetch({ cancelRefetch: false });
      });
    },
    retryFailed: () => {
      for (const result of results) {
        if (result.isError) void result.refetch();
      }
    },
  };
}

/** How many programs after the one on air a channel's own On Now read lists: the most. */
const CHANNEL_UPCOMING = 5;

/** One channel's own On Now read, as every reader of `tvKeys.onNowChannel` keeps it. */
async function readChannelOnNow(
  queryClient: QueryClient,
  profileId: ProfileId,
  channelId: string,
  signal?: AbortSignal,
): Promise<{ items: TVOnNowItem[] }> {
  const { answer: page } = await readOfLineup(
    queryClient,
    profileId,
    () =>
      readTVOnNowPage(
        { limit: 1, channel_id: channelId, upcoming: CHANNEL_UPCOMING, ...artworkQuery("tvOnNow") },
        signal,
      ),
    (answer) => answer.lineup_revision,
  );
  // Measured as the answer arrives, like a lineup's: taken before the
  // request it would count the time the request took as the server's lead.
  noteServerClockOffset(Date.parse(page.server_time) - Date.now());
  return { items: page.items };
}

/**
 * What one channel shows now and the programs that follow, by its own read:
 * one small request whatever the size of the lineup, also for a channel the
 * profile unlisted, and never a tune. The answer is for the instant it was
 * read; `playingAt` steps it on by the clock.
 *
 * A channel outside the profile's lineup answers not found, which is final
 * until the lineup changes.
 */
export function useTVChannelOnNow(channelId: string | undefined, options?: { enabled?: boolean }) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const queryKey = useMemo(
    () => tvKeys.onNowChannel(profileId, channelId ?? ""),
    [channelId, profileId],
  );
  const query = useQuery({
    queryKey,
    queryFn: ({ signal }) => readChannelOnNow(queryClient, profileId, channelId!, signal),
    enabled: (options?.enabled ?? true) && channelId !== undefined,
    staleTime: 5 * 1000,
    // One request an asking: whoever watches the answer asks again by
    // itself, after a longer wait each time (see `useTVPlaying`).
    retry: false,
  });
  const { refetch } = query;
  return {
    /** The channel's item; undefined until the first answer, and when the channel is gone. */
    item: query.data?.items[0],
    /** An answer is in. */
    known: query.data !== undefined,
    isError: query.isError,
    error: query.error,
    /** When the last answer, or the failure to get one, arrived (this device's clock); 0 before. */
    answeredAtMs: Math.max(query.dataUpdatedAt, query.errorUpdatedAt),
    /** When the cache last heard, read at the moment of asking. */
    heardAtMs: useCallback(() => {
      const state = queryClient.getQueryState(queryKey);
      return Math.max(state?.dataUpdatedAt ?? 0, state?.errorUpdatedAt ?? 0);
    }, [queryClient, queryKey]),
    /** Reads again. A read already on its way is kept. */
    refresh: useCallback(() => void refetch({ cancelRefetch: false }), [refetch]),
  };
}

/** A program with `media_item_id`, the catalog item its slot plays. */
export function useTVProgram(programId: string | undefined) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useQuery({
    queryKey: tvKeys.program(profileId, programId ?? ""),
    queryFn: ({ signal }) =>
      tvRead(queryClient, profileId, () => readTVProgram(programId!, signal)),
    enabled: !!programId,
    staleTime: 5 * 60 * 1000,
    retry: retryTVRead,
  });
}

/**
 * What a tuned channel tells the cache besides its revision: a tune that
 * answers "not in your lineup" means the lists on screen may still hold the
 * channel, and one that answers "TV channels are off" means the capability
 * changed.
 */
export function useTVTuneOutcome(): {
  tune: (channelId: string, signal: AbortSignal) => ReturnType<typeof tuneTVChannel>;
  channelGone: () => void;
  tuneFailed: (error: unknown) => void;
} {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useMemo(
    () => ({
      tune: (id, signal) => readForPlayback(queryClient, profileId, tuneTVChannel, id, signal),
      channelGone: () => void reloadLineup(queryClient, profileId),
      tuneFailed: (error: unknown) => noteTVReadFailure(queryClient, profileId, error),
    }),
    [profileId, queryClient],
  );
}

/**
 * For a read the TV hooks do not make (a tune): `ticket` as it starts, and
 * `note` with its answer's revision, judged by that ticket.
 */
export function useNoteLineupRevision(): {
  ticket: () => LineupTicket;
  note: (revision: string, ticket: LineupTicket) => RevisionVerdict;
} {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useMemo(
    () => ({
      ticket: () => lineupTicket(queryClient, profileId),
      note: (revision: string, ticket: LineupTicket) =>
        noteLineupRevision(queryClient, profileId, revision, ticket),
    }),
    [profileId, queryClient],
  );
}

// ---------------------------------------------------------------------------
// Writes
// ---------------------------------------------------------------------------

/**
 * A favorite or a hidden collection moves the profile's lineup revision and
 * ends its guide cursors, so every lineup and guide read is taken again, once.
 * The event the server sends this profile about its own write finds the cache
 * already reloaded (see `applyTVFrame`).
 */
export function reloadAfterOwnWrite(queryClient: QueryClient, profileId: ProfileId) {
  const sync = lineupSync(queryClient, profileId);
  const reload = reloadLineupAndGuides(queryClient, profileId)
    .catch(() => {})
    .then(() => {
      if (sync.ownReload === reload) sync.ownReload = null;
    });
  sync.ownReload = reload;
  return reload;
}

/** Marks or unmarks a channel as the acting profile's favorite. */
export function useSetTVFavorite() {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useMutation({
    mutationFn: ({ channelId, favorite }: { channelId: string; favorite: boolean }) =>
      setTVFavorite(channelId, favorite),
    // The star turns at once, and turns back if the server refuses. A lineup
    // or On Now read already on its way is not cancelled (no reload ever
    // cuts a read short), so its older answer can show the star as it was for
    // a moment; the reload after the write settles it.
    onMutate: ({ channelId, favorite }) =>
      patchChannel(queryClient, profileId, channelId, { favorite }),
    onError: (_error, { channelId, favorite }) =>
      patchChannel(queryClient, profileId, channelId, { favorite: !favorite }),
    onSuccess: () => reloadAfterOwnWrite(queryClient, profileId),
  });
}

/** Hides a collection from the acting profile's own lists, or shows it again. */
export function useSetTVCollectionHidden() {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useMutation({
    mutationFn: ({ collectionId, hidden }: { collectionId: string; hidden: boolean }) =>
      setTVCollectionHidden(collectionId, hidden),
    onSuccess: () => reloadAfterOwnWrite(queryClient, profileId),
  });
}

// ---------------------------------------------------------------------------
// Realtime
// ---------------------------------------------------------------------------

/** What a `tv` frame says about a tuned channel. */
export interface TVScheduleChange {
  /**
   * The channel itself may be gone or changed (the lineup revision moved, or
   * the socket reconnected and events may have been missed). False for a
   * schedule rebuild, which leaves the slot on air as it is.
   */
  lineupChanged: boolean;
}

type ScheduleListener = (change: TVScheduleChange) => void;
const scheduleListeners = new Set<ScheduleListener>();

/**
 * Runs `listener` when the schedule or the lineup may have changed under a
 * tuned channel: a `tv.guide_changed` event, any event that carries a new
 * lineup revision, or a subscribe snapshot after a reconnect, which does not
 * say whether a schedule changed while the socket was away.
 */
export function onTVScheduleMayHaveChanged(listener: ScheduleListener): () => void {
  scheduleListeners.add(listener);
  return () => {
    scheduleListeners.delete(listener);
  };
}

interface TVFrame {
  event?: string;
  data?: {
    lineup_revision?: string | null;
    session_id?: string;
    reason?: string;
  } | null;
}

/**
 * Applies one frame of the `tv` events channel to the acting profile's cache.
 *
 * - A frame whose revision differs from the held one, or is null, reloads
 *   channels and collections and the guides.
 * - `tv.guide_changed`, and a snapshot after a reconnect, reload the guides
 *   whatever the revision (a schedule change does not move it), read the
 *   capability again (the on/off switch arrives as this event) and tell a
 *   tuned channel. A tuned channel is also told of any frame that changed
 *   the lineup.
 * - The first snapshot of a tab changes nothing by itself: what it would
 *   reload was read moments ago.
 * - The `tv.collections_changed` for this profile's own write is not a
 *   second change. A `tv.guide_changed` right after it still reloads the
 *   guides: a schedule rebuild may have been folded into it.
 *
 * No reload cuts a read in flight short; see `reloadGuides`.
 */
export function applyTVFrame(
  queryClient: QueryClient,
  profileId: ProfileId,
  kind: "snapshot" | "event",
  frame: TVFrame,
) {
  // About one live session, not the lineup: it carries no revision and is
  // never folded into a reload.
  if (frame.event === "tv.session_ended") {
    const { session_id: sessionId, reason } = frame.data ?? {};
    if (sessionId && reason) tellTVSessionEnded(sessionId, reason);
    return;
  }
  const sync = lineupSync(queryClient, profileId);
  // The reload after an own write is still on its way; it brings the revision
  // this frame has to be compared with.
  if (sync.ownReload) {
    void sync.ownReload.then(() => applyTVFrame(queryClient, profileId, kind, frame));
    return;
  }
  // An empty revision is none.
  const revision = frame.data?.lineup_revision || null;
  const firstSnapshot = kind === "snapshot" && !sync.sawSnapshot;
  if (kind === "snapshot") sync.sawSnapshot = true;
  const held = currentLineupRevision(queryClient, profileId);
  const known = held !== undefined;
  const lineupChanged = revision === null ? !firstSnapshot : known && revision !== held;
  // The echo of the profile's own write is `tv.collections_changed` with the
  // revision the write's reload already holds: nothing below acts on it. A
  // `tv.guide_changed` in the same moments reloads the guides like any other;
  // the server can fold a schedule rebuild into it.
  // The server says the revision outright: it is taken as it comes.
  if (revision !== null) pushLineupRevision(queryClient, keyProfile(profileId), revision);

  const reconnected = kind === "snapshot" && !firstSnapshot;
  const scheduleMayHaveChanged = reconnected || frame.event === "tv.guide_changed";

  if (lineupChanged) void reloadLineup(queryClient, profileId);
  // A schedule change reads the guide's blocks again; a lineup change alone
  // re-keys them (they are read under the new lineup where they are shown).
  // An unknown revision (null) re-keys nothing: the blocks are read again too.
  if (scheduleMayHaveChanged || lineupChanged)
    reloadGuides(queryClient, profileId, scheduleMayHaveChanged || revision === null);
  // The profile may have changed its server-channel switch on another device.
  if (scheduleMayHaveChanged || lineupChanged)
    void queryClient.invalidateQueries({ queryKey: tvKeys.capabilities(profileId) });
  if (scheduleMayHaveChanged) {
    void queryClient.invalidateQueries({ queryKey: tvKeys.programs(profileId) });
    if (!lineupChanged)
      void queryClient.invalidateQueries({ queryKey: tvKeys.personal(profileId) });
  }
  // A tuned channel hears of a lineup change whatever event brought it: a
  // collection edit can take the channel out of this profile's lineup too.
  if (scheduleMayHaveChanged || lineupChanged) {
    const change = { lineupChanged: lineupChanged || reconnected };
    for (const listener of scheduleListeners) listener(change);
  }
}

/**
 * Subscribes the `tv` events channel for the whole app, so the Live TV entry
 * appears when an administrator turns TV channels on and every open guide and
 * tuned channel follows lineup and schedule changes.
 */
export function useTVRealtime() {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const handlers = useMemo(
    () => ({
      onSnapshot: (message: unknown) =>
        applyTVFrame(queryClient, profileId, "snapshot", message as TVFrame),
      onEvent: (message: unknown) =>
        applyTVFrame(queryClient, profileId, "event", message as TVFrame),
    }),
    [profileId, queryClient],
  );
  useEventChannel("tv", handlers);
  useEffect(() => {
    const onVisible = () => {
      if (document.visibilityState === "visible") reloadGuidesOwed(queryClient, profileId);
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, [profileId, queryClient]);
}
