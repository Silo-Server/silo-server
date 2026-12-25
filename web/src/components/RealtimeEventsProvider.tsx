import { recordEarlyImportEvent } from "@/hooks/queries/history-import-start";
import { adminImportScope, type AdminImportRun } from "@/api/v2/adminHistoryImports";
import { latestImportRun, type PersonalImportRun } from "@/api/v2/historyImportTypes";
import { jellyfinCompatStatusKey } from "@/api/v2/jellyfinStatusCache";
import { fetchAdminTaskJob } from "@/api/v2/adminTasks";
import type { Query, QueryClient, QueryFilters } from "@tanstack/react-query";
import { useQueryClient } from "@tanstack/react-query";
import type {
  AdminJob,
  AppNotification,
  EventChannel,
  EventsEventMessage,
  EventsSnapshotMessage,
  EventsStreamMessage,
  HistoryImportRun,
  JellyfinCompatOperationStatus,
  JellyfinCompatStatus,
  NotificationReadEventPayload,
  ScanRun,
  TaskInfo,
} from "@/api/types";
import {
  captureSessionIdentity,
  isCapturedProfileAuthorityActive,
  isSessionIdentityCurrent,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
  type SessionIdentitySnapshot,
} from "@/api/client";
import { isTransientV2Error, v2RetryDelayMs } from "@/api/v2/request";
import {
  mintEventsSocketTicket,
  captureEventsAuthority,
  isEventsAuthorityActive,
} from "@/api/v2/eventsSocket";
import {
  applyNotificationCreated,
  applyNotificationRead,
  applyNotificationsSnapshot,
  notificationToast,
} from "@/hooks/queries/notifications";
import { toast } from "sonner";
import {
  RealtimeConnectionStateContext,
  RealtimeEventsActionsContext,
  type EventChannelHandlers,
  type RealtimeConnectionState,
  type RealtimeEventsActionsContextValue,
} from "@/components/realtimeEventsContext";
import {
  createCatalogInvalidationScheduler,
  invalidateAccessDependentState,
  resetWatchCompanionText,
  invalidateCatalogState,
  rereadSeasonStates,
  userStateChangeAffectsSectionMembership,
} from "@/components/realtimeCatalogInvalidation";
import { jobCancelledError, jobFailedError } from "@/lib/adminJobErrors";
import { bumpHomeRefreshSignal } from "@/pages/homeSurfaceRefresh";
import { createRealtimeQueryRefreshScheduler } from "@/components/realtimeQueryRefresh";
import { adminSessionsKey, applyAdminSessionPauseEvent } from "@/api/v2/adminSessionsCache";
import {
  adminDownloadPreparationsKey,
  applyDownloadPreparationProgress,
  isDownloadPreparationProgressEvent,
  type AdminDownloadPreparationList,
} from "@/api/v2/adminDownloadPreparations";
import { adminDownloadStorageRootKey } from "@/api/v2/adminDownloadStorageCache";
import { adminImportRunsPollInterval } from "@/hooks/queries/admin/history-import-admin";
import { useAuth } from "@/hooks/useAuth";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { usePageActivity } from "@/hooks/usePageActivity";
import {
  adminKeys,
  historyImportKeys,
  libraryKeys,
  notInterestedKeys,
  recKeys,
  requestKeys,
  sectionKeys,
} from "@/hooks/queries/keys";
import {
  dropInactiveWatchDetail,
  scheduleMediaSurfaceInvalidation,
  updateCatalogItemDetail,
} from "@/hooks/queries/mediaSurfaceRefresh";
import {
  mayHaveChanged,
  mergeChangedTitles,
  titlesChangedByPlay,
  type ChangedTitles,
} from "@/hooks/queries/homeRowRefresh";
import type { ReactNode } from "react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useLocation } from "react-router";

interface JobWaiter {
  timeoutId: number;
  resolve: (job: AdminJob) => void;
  reject: (error: Error) => void;
  /** Stops waiting on a socket event and polls the job instead. */
  poll: () => void;
}

interface UserStatePayload {
  profile_id: string;
  content_id?: string;
  series_id?: string;
  playback_stopped?: boolean;
  change:
    | "progress"
    | "favorite"
    | "watchlist"
    | "history"
    | "watched"
    | "home_dismissal"
    | "not_interested";
  played?: boolean;
  is_favorite?: boolean;
  in_watchlist?: boolean;
  not_interested?: boolean;
}

/**
 * How long after one event-driven read of the admin stats the next may start.
 * Reading them recounts the whole library, which takes seconds on a large one,
 * and a scan or metadata refresh sends events for as long as it runs.
 */
export const ADMIN_STATS_REFRESH_GAP_MS = 30_000;

const CATALOG_ITEM_CHANGED_EVENTS = new Set([
  "catalog.item.changed",
  "library.item_added",
  "metadata.updated",
]);

// Everything that shows a title's request state: the request list, title
// pages, season pages, Discover, and request search results. The feature
// status and brand lists don't depend on it.
const REQUEST_STATE_QUERIES: QueryFilters[] = [
  { queryKey: requestKeys.mineAll() },
  { queryKey: requestKeys.seasonStateAll() },
  { queryKey: requestKeys.detailAll() },
  { queryKey: requestKeys.discovery() },
  { queryKey: requestKeys.discoverBrowseAll() },
  { queryKey: requestKeys.searchAll() },
];

function isRequestNotification(notification: Pick<AppNotification, "type">) {
  return notification.type?.startsWith("request.") ?? false;
}

/**
 * Close code the server ends the events socket with after an access_changed
 * frame. The client refetches access-dependent data and reconnects at once.
 */
export const EVENTS_ACCESS_CHANGED_CLOSE_CODE = 4001;

/**
 * Close code for a login session, account or profile that is gone or
 * disabled. Reconnecting with it cannot succeed: refresh the account (which
 * signs out a revoked session) and wait before trying again.
 */
export const EVENTS_CREDENTIAL_INVALID_CLOSE_CODE = 4002;

/** Close code for a server that could not recheck the credential: back off. */
export const EVENTS_AUTHORITY_UNAVAILABLE_CLOSE_CODE = 4004;

const CREDENTIAL_INVALID_RECONNECT_DELAY_MS = 30_000;
const AUTHORITY_UNAVAILABLE_RECONNECT_DELAY_MS = 5_000;

/** The first reconnect wait; it doubles with each failure in a row. */
const RECONNECT_BASE_DELAY_MS = 1_000;
/** The longest reconnect wait; with jitter, a long outage costs two to four requests a minute. */
const RECONNECT_MAX_DELAY_MS = 30_000;
/** The longest a refused mint's Retry-After holds back the next one. */
const RECONNECT_MAX_RETRY_AFTER_MS = 60_000;

/**
 * How long to wait before reconnecting after `failures` failed attempts in a
 * row: 1, 2, 4, 8, 16, then 30 seconds, each less up to half at random so
 * the tabs a restart dropped do not all come back in the same second. Never
 * sooner than `retryAfterMs`, capped at a minute.
 */
function reconnectDelayMs(failures: number, retryAfterMs: number) {
  const step = Math.min(RECONNECT_BASE_DELAY_MS * 2 ** failures, RECONNECT_MAX_DELAY_MS);
  const jittered = step * (1 - Math.random() / 2);
  return Math.max(jittered, Math.min(retryAfterMs, RECONNECT_MAX_RETRY_AFTER_MS));
}

/**
 * How long the events socket stays open after the page is hidden. Its frames
 * keep the cache current meanwhile, so a quick tab switch costs no requests. A
 * longer absence closes the socket, and the return refetches active queries
 * once to cover the frames it missed.
 */
export const HIDDEN_EVENTS_SOCKET_GRACE_MS = 60_000;

function buildEventsUrl(location: Pick<Location, "protocol" | "host">) {
  const protocol = location.protocol === "https:" ? "wss:" : "ws:";
  return `${protocol}//${location.host}/api/v2/events/ws`;
}

function parseEventsMessage(value: unknown): EventsStreamMessage | null {
  if (typeof value !== "string") {
    return null;
  }

  try {
    const parsed = JSON.parse(value) as EventsStreamMessage;
    if (!parsed || typeof parsed.type !== "string") {
      return null;
    }
    return parsed;
  } catch {
    return null;
  }
}

function isTerminalJob(job: AdminJob) {
  return job.status === "completed" || job.status === "failed" || job.status === "cancelled";
}

function delay(ms: number) {
  return new Promise((resolve) => window.setTimeout(resolve, ms));
}

/** The longest a job wait backs off after failed reads; a longer Retry-After still holds. */
const JOB_POLL_MAX_BACKOFF_MS = 30_000;
/** setTimeout's limit; a longer delay would fire at once. */
const MAX_TIMEOUT_MS = 2_147_483_647;

/**
 * Reads the job until it finishes. A read that may succeed later does not end
 * the wait, since the job is still running on the server; it backs off while
 * reads keep failing. Signing out or switching account or server ends it.
 */
async function pollAdminJobUntilTerminal(
  jobId: string,
  session: SessionIdentitySnapshot,
): Promise<AdminJob> {
  let failures = 0;
  for (;;) {
    if (!isSessionIdentityCurrent(session)) {
      throw new StaleApiRequestContextError();
    }
    const read = await fetchAdminTaskJob(jobId).then(
      (job) => ({ job }),
      (error: unknown) => ({ error }),
    );
    // A read that finished after a sign-out or account switch, either way, is the old session's.
    if (!isSessionIdentityCurrent(session)) {
      throw new StaleApiRequestContextError();
    }
    if ("error" in read) {
      if (!isTransientV2Error(read.error)) {
        throw read.error;
      }
      failures += 1;
      const backoff = Math.min(1_000 * 2 ** failures, JOB_POLL_MAX_BACKOFF_MS);
      await delay(Math.min(v2RetryDelayMs(read.error, backoff), MAX_TIMEOUT_MS));
      continue;
    }
    failures = 0;
    const { job } = read;
    if (job.status === "completed") {
      return job;
    }
    if (job.status === "failed") {
      throw jobFailedError(job);
    }
    if (job.status === "cancelled") {
      throw jobCancelledError(job);
    }
    await delay(1_000);
  }
}

function sortJobs(jobs: AdminJob[]) {
  return [...jobs].sort((left, right) => {
    const leftTime = Date.parse(left.requested_at);
    const rightTime = Date.parse(right.requested_at);
    if (Number.isNaN(leftTime) || Number.isNaN(rightTime)) {
      const leftID = left.id ?? "";
      const rightID = right.id ?? "";
      return rightID.localeCompare(leftID);
    }
    return rightTime - leftTime;
  });
}

function upsertJob(existing: AdminJob[] | undefined, nextJob: AdminJob, limit = 50) {
  if (!nextJob || !nextJob.id) {
    return existing ?? [];
  }
  const jobs = existing ? [...existing] : [];
  const index = jobs.findIndex((job) => job.id === nextJob.id);
  if (index >= 0) {
    jobs[index] = nextJob;
  } else {
    jobs.push(nextJob);
  }
  return sortJobs(jobs).slice(0, limit);
}

function applyJellyfinCompatOperationUpdate(
  queryClient: QueryClient,
  operation: JellyfinCompatOperationStatus,
  authority: ProfileRequestContextSnapshot | null,
) {
  if (!authority || !isCapturedProfileAuthorityActive(authority)) return;
  const key = jellyfinCompatStatusKey(authority);
  if (!operation?.id) {
    void queryClient.invalidateQueries({ queryKey: key, exact: true });
    return;
  }

  queryClient.setQueryData<JellyfinCompatStatus>(key, (existing) => {
    if (!existing) {
      return existing;
    }
    return {
      ...existing,
      web_state: jellyfinCompatOperationWebState(operation),
      operation,
    };
  });

  if (operation.state !== "running") {
    void queryClient.invalidateQueries({ queryKey: key, exact: true });
  }
}

function jellyfinCompatOperationWebState(
  operation: JellyfinCompatOperationStatus,
): JellyfinCompatStatus["web_state"] {
  if (operation.state === "running") {
    return operation.kind === "remove" ? "removing" : "installing";
  }
  if (operation.state === "failed") {
    return "failed";
  }
  if (operation.kind === "remove") {
    return "missing";
  }
  return "installed";
}

function hydrateAdminJobSnapshot(queryClient: QueryClient, jobs: AdminJob[]) {
  void queryClient.invalidateQueries({ queryKey: adminKeys.jobs("__all") });
  const sorted = sortJobs(jobs);
  queryClient.setQueryData<AdminJob[]>(adminKeys.jobs("__all"), sorted);

  const jobsByType = new Map<string, AdminJob[]>();
  for (const job of sorted) {
    const list = jobsByType.get(job.job_type) ?? [];
    list.push(job);
    jobsByType.set(job.job_type, list);
  }
  for (const [jobType, entries] of jobsByType) {
    void queryClient.invalidateQueries({ queryKey: adminKeys.jobs(jobType) });
    queryClient.setQueryData<AdminJob[]>(adminKeys.jobs(jobType), entries);
  }
}

function applyAdminJobUpdate(queryClient: QueryClient, job: AdminJob) {
  void queryClient.invalidateQueries({ queryKey: adminKeys.jobs(job.job_type) });
  void queryClient.invalidateQueries({ queryKey: adminKeys.jobs("__all") });
  queryClient.setQueryData<AdminJob[]>(adminKeys.jobs(job.job_type), (existing) =>
    upsertJob(existing, job, 50),
  );
  queryClient.setQueryData<AdminJob[]>(adminKeys.jobs("__all"), (existing) =>
    upsertJob(existing, job, 50),
  );
}

function findCachedAdminJob(queryClient: QueryClient, jobId: string) {
  const matches = queryClient.getQueryCache().findAll({
    predicate: (query) =>
      Array.isArray(query.queryKey) &&
      query.queryKey[0] === "admin" &&
      query.queryKey[1] === "jobs",
  });

  for (const query of matches) {
    const jobs = query.state.data as AdminJob[] | undefined;
    if (!Array.isArray(jobs)) continue;
    const job = jobs?.find((entry) => entry.id === jobId);
    if (job) {
      return job;
    }
  }

  return null;
}

function catalogEventLibraryID(data: unknown) {
  if (!data || typeof data !== "object" || !("library_id" in data)) {
    return undefined;
  }
  // The server sends v2 string IDs; the query keys hold the library's number.
  // A node still on an older build sends the number itself.
  const value = (data as { library_id?: unknown }).library_id;
  let id = NaN;
  if (typeof value === "number") id = value;
  else if (typeof value === "string" && /^[1-9][0-9]*$/.test(value)) id = Number(value);
  return Number.isSafeInteger(id) && id > 0 ? id : undefined;
}

function catalogEventContentID(data: unknown) {
  if (!data || typeof data !== "object" || !("content_id" in data)) {
    return undefined;
  }
  const value = (data as { content_id?: unknown }).content_id;
  return typeof value === "string" && value ? value : undefined;
}

function handleJobSideEffects(
  queryClient: QueryClient,
  job: AdminJob,
  eventName: string,
  allowDashboardRefetch: boolean,
) {
  if (job.job_type === "delete_library") {
    void queryClient.invalidateQueries({
      queryKey: adminKeys.libraries(),
      refetchType: allowDashboardRefetch ? "active" : "none",
    });
    void queryClient.invalidateQueries({ queryKey: libraryKeys.all });
  }

  if (eventName === "job.completed" && job.job_type === "catalog_import") {
    // An overwrite can replace external IDs without naming the changed series.
    void rereadSeasonStates(queryClient);
    invalidateCatalogState(queryClient, { allowDashboardRefetch });
  }

  if (eventName === "job.completed" && job.job_type === "delete_library") {
    invalidateCatalogState(queryClient, { allowDashboardRefetch });
  }
}

function hydrateScans(queryClient: QueryClient, scans: ScanRun[]) {
  queryClient.setQueryData(adminKeys.activeScans(), scans);
}

function applyScanUpdate(queryClient: QueryClient, scan: ScanRun, eventName: string) {
  queryClient.setQueryData<ScanRun[]>(adminKeys.activeScans(), (existing) => {
    const scans = existing ? [...existing] : [];
    const index = scans.findIndex((entry) => entry.id === scan.id);
    const active = scan.status === "accepted" || scan.status === "running";
    if (index >= 0 && !active) {
      scans.splice(index, 1);
    } else if (index >= 0) {
      scans[index] = scan;
    } else if (active) {
      scans.push(scan);
    }
    return scans;
  });

  if (
    eventName === "scan.completed" ||
    eventName === "scan.failed" ||
    eventName === "scan.cancelled"
  ) {
    void queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    void queryClient.invalidateQueries({ queryKey: adminKeys.libraryMatchQueueStatuses() });
  }
}

/**
 * Refreshes the history import run lists after a run event. A bulk import
 * sends many events a second and the admin runs list reads each active run,
 * so the lists go through the coalescing refresh (one read now, then at
 * most one per window), not one refetch per event. The per-run entries the
 * admin list caches are skipped, and the scheduler leaves a list that is
 * polling its active runs to that poll. Mappings carry no run state, so a
 * run event leaves them alone (#5261).
 */
function updateHistoryImportCaches(
  queryClient: QueryClient,
  refreshQueries: (...filters: QueryFilters[]) => void,
  authority: ProfileRequestContextSnapshot,
  run?: HistoryImportRun,
) {
  if (run?.id && authority.profileId) {
    const scope = adminImportScope(authority);
    const terminal = ["completed", "failed", "cancelled"].includes(run.status);
    const event = {
      ...run,
      terminal,
      error_message: run.status === "cancelled" ? undefined : run.error_message,
      warnings: run.warnings ?? [],
      unmatched_samples: run.unmatched_samples ?? [],
    };
    recordEarlyImportEvent(queryClient, scope, { ...event, cancelable: false });
    const update = (previous?: AdminImportRun) => {
      if (
        !previous ||
        previous.id !== run.id ||
        previous.user_id !== run.user_id ||
        previous.profile_id !== run.profile_id
      )
        return;
      const latest = latestImportRun(previous, {
        ...previous,
        ...event,
        cancelable: previous.cancelable && !terminal,
      });
      // Even writing the same object restarts the monitor's poll timer.
      return latest === previous ? undefined : latest;
    };
    queryClient.setQueryData<PersonalImportRun>([...historyImportKeys.run(run.id), scope], update);
    queryClient.setQueriesData<PersonalImportRun[]>(
      {
        queryKey: historyImportKeys.runs().slice(0, 2),
        predicate: ({ queryKey }) => queryKey[3] === scope,
      },
      (items) =>
        items?.some((item) => item.id === run.id)
          ? items.map((item) => update(item) ?? item)
          : undefined,
    );
    queryClient.setQueryData<AdminImportRun>(
      [...adminKeys.historyImportAdminRun(run.id), scope],
      update,
    );
  }

  refreshQueries(
    {
      predicate: (query) =>
        Array.isArray(query.queryKey) &&
        query.queryKey[0] === historyImportKeys.all[0] &&
        query.queryKey[1] === "runs",
    },
    {
      predicate: (query) =>
        Array.isArray(query.queryKey) &&
        query.queryKey[0] === adminKeys.historyImportAdminRuns({})[0] &&
        query.queryKey[1] === adminKeys.historyImportAdminRuns({})[1] &&
        query.queryKey[2] !== "detail",
    },
  );
}

/**
 * The titles whose Home cards a user_state event changed, or undefined when it
 * may have changed any row: a kind of change added later, removed history, or a
 * cleared mark, which can bring a title back to a row that left it out.
 */
function titlesChangedByEvent(queryClient: QueryClient, payload: UserStatePayload): ChangedTitles {
  const { change, content_id, series_id } = payload;
  if (!content_id) return undefined;
  if (
    change === "favorite" ||
    change === "watchlist" ||
    change === "home_dismissal" ||
    (change === "not_interested" && payload.not_interested)
  ) {
    return new Set([content_id]);
  }
  // Progress on a video never clears its watched state.
  if (change === "progress" || (change === "watched" && payload.played)) {
    return titlesChangedByPlay(queryClient, { content_id, series_id });
  }
  return undefined;
}

function handleUserStateEvent(
  queryClient: QueryClient,
  payload: UserStatePayload,
  activeProfileID: string | null | undefined,
  scheduleHomeProgress: (playbackStopped: boolean, homeTitles: ChangedTitles) => void,
) {
  if (payload.profile_id && activeProfileID && payload.profile_id !== activeProfileID) {
    return;
  }
  // Before the watch detail that may name the item's series is dropped below.
  const homeTitles = titlesChangedByEvent(queryClient, payload);

  if (payload.content_id) {
    updateCatalogItemDetail(queryClient, payload.content_id, (detail) => {
      const played =
        payload.played ?? detail.user_state?.played ?? detail.user_data?.played ?? false;
      const isFavorite = payload.is_favorite ?? detail.user_state?.is_favorite ?? false;
      const inWatchlist = payload.in_watchlist ?? detail.user_state?.in_watchlist ?? false;
      const notInterested = payload.not_interested ?? detail.user_state?.not_interested ?? false;
      if (
        played === (detail.user_data?.played ?? false) &&
        played === (detail.user_state?.played ?? false) &&
        isFavorite === (detail.user_state?.is_favorite ?? false) &&
        inWatchlist === (detail.user_state?.in_watchlist ?? false) &&
        notInterested === (detail.user_state?.not_interested ?? false)
      ) {
        return detail;
      }
      return {
        ...detail,
        user_data:
          payload.played == null
            ? detail.user_data
            : { ...detail.user_data, played: payload.played },
        user_state: {
          played,
          is_favorite: isFavorite,
          in_watchlist: inWatchlist,
          not_interested: notInterested,
        },
      };
    });
  }

  // The patch above only carries played/favourite/watchlist/not-interested,
  // which is the whole of what a favorite, watchlist or not-interested event
  // changes. Every other change — progress
  // above all, which arrives with no state at all — also moves fields the patch
  // cannot reconstruct (position_seconds, is_in_progress, season counts), so the
  // detail query still has to be refreshed for those.
  const detailFullyPatched =
    payload.change === "favorite" ||
    payload.change === "watchlist" ||
    payload.change === "not_interested";
  if (payload.change === "not_interested") {
    void queryClient.invalidateQueries({ queryKey: notInterestedKeys.all });
  }
  // A closed player would start from its cached watch detail's resume
  // position, so drop it now rather than after the coalesced refresh; the
  // refresh still reaches the series it led to.
  const knownRelatedIds =
    payload.content_id && (payload.change === "progress" || payload.change === "watched")
      ? dropInactiveWatchDetail(queryClient, payload.content_id)
      : undefined;
  scheduleMediaSurfaceInvalidation(
    queryClient,
    payload.content_id
      ? {
          itemId: payload.content_id,
          seriesId: payload.series_id,
          skipItemDetail: detailFullyPatched,
          // A mark changes which titles More like this lists.
          skipSimilarItems: payload.change !== "not_interested",
          knownRelatedIds,
          progressOnly: payload.change === "progress",
          homeTitles,
        }
      : { skipSimilarItems: true, progressOnly: payload.change === "progress" },
  );
  // Bulk progress sync can emit one event per title. Keep one Home refresh
  // for the whole burst, while finalized playback can advance its deadline.
  if (payload.change === "progress") {
    scheduleHomeProgress(payload.playback_stopped === true, homeTitles);
  } else if (userStateChangeAffectsSectionMembership(payload.change)) {
    void queryClient
      .invalidateQueries({
        queryKey: sectionKeys.home(),
        refetchType: "none",
        predicate: (query) => mayHaveChanged(query, homeTitles),
      })
      .then(() => bumpHomeRefreshSignal(queryClient));
  }
}

export function RealtimeEventsProvider({ children }: { children: ReactNode }) {
  const queryClient = useQueryClient();
  const { user, profile, refreshAccount } = useAuth();
  const actingAdmin = useIsActingAdmin();
  const pageActivity = usePageActivity();
  const location = useLocation();
  const authenticatedUserID = user?.id ?? null;
  const renderedAuthority = captureEventsAuthority();
  const isForegroundPlaybackRoute = location.pathname.startsWith("/watch/");
  const isDashboardRoute = location.pathname === "/admin" || location.pathname === "/admin/";
  const allowDashboardRealtimeUpdates = !isDashboardRoute || pageActivity.canPollDashboard;
  const [connectionState, setConnectionState] = useState<RealtimeConnectionState>("connecting");
  const connectionStateRef = useRef<RealtimeConnectionState>(connectionState);
  const catalogInvalidation = useMemo(
    () => createCatalogInvalidationScheduler(queryClient),
    [queryClient],
  );
  const reconnectTimerRef = useRef<number | undefined>(undefined);
  const profileRebindAttemptsRef = useRef(0);
  const nextReconnectDelayRef = useRef<number | null>(null);
  const socketRef = useRef<WebSocket | null>(null);
  const helloReceivedRef = useRef(false);
  const requestCounterRef = useRef(0);
  const channelRefsRef = useRef(new Map<EventChannel, number>());
  const channelHandlersRef = useRef(new Map<EventChannel, Map<number, EventChannelHandlers>>());
  const nextHandlerIDRef = useRef(1);
  const waitersRef = useRef(new Map<string, JobWaiter>());
  const activeProfileIDRef = useRef<string | null | undefined>(profile?.id);
  const allowDashboardRealtimeUpdatesRef = useRef(allowDashboardRealtimeUpdates);
  const shouldCatchUpOnFocusRef = useRef(false);
  const hiddenAtRef = useRef<number | null>(null);
  const hideCountRef = useRef(0);
  // An unexpected drop on a visible page is not caught up at once, but the
  // next return from a hide catches up the frames it lost.
  const droppedSinceCatchUpRef = useRef(false);
  const watchStateCatchUpRef = useRef<ProfileRequestContextSnapshot | null>(null);
  const homeProgressRefreshRef = useRef<{
    timer: number;
    authority: ProfileRequestContextSnapshot;
    playbackStopped: boolean;
    titles: ChangedTitles;
    // Its wait is over; a player or a hidden page can still hold it back.
    due: boolean;
  } | null>(null);
  const watchStateScopeRef = useRef<ProfileRequestContextSnapshot | null>(null);
  // A focus read can land before a connection comes back. It cannot see a
  // stop later in that gap, so only the subscription clears this obligation.
  const watchStateMissedFramesRef = useRef(false);
  // The authority of the last socket that opened: another one for it follows a gap.
  const openedScopeRef = useRef<ProfileRequestContextSnapshot | null>(null);
  const [hiddenGraceExpired, setHiddenGraceExpired] = useState(false);
  // Bumping these replaces the socket, or runs a catch-up while the page is visible.
  const [socketGeneration, setSocketGeneration] = useState(0);
  const [catchUpSignal, setCatchUpSignal] = useState(0);
  // A frozen page runs no timers or socket handlers, so it gets no grace.
  const keepSocketOpen =
    pageActivity.canApplyRealtimeUpdates || (!pageActivity.isFrozen && !hiddenGraceExpired);

  activeProfileIDRef.current = profile?.id;
  allowDashboardRealtimeUpdatesRef.current = allowDashboardRealtimeUpdates;

  useEffect(() => () => catalogInvalidation.cancel(), [catalogInvalidation]);

  const settleWaiterRef = useRef<(job: AdminJob) => void>(() => {});
  settleWaiterRef.current = (job: AdminJob) => {
    const waiter = waitersRef.current.get(job.id);
    if (!waiter || !isTerminalJob(job)) {
      return;
    }
    waitersRef.current.delete(job.id);
    window.clearTimeout(waiter.timeoutId);
    if (job.status === "completed") {
      waiter.resolve(job);
      return;
    }
    if (job.status === "cancelled") {
      waiter.reject(jobCancelledError(job));
      return;
    }
    waiter.reject(jobFailedError(job));
  };

  const currentChannels = useCallback(() => {
    return Array.from(channelRefsRef.current.entries())
      .filter(([, count]) => count > 0)
      .map(([channel]) => channel);
  }, []);

  const sendSubscribe = useCallback(() => {
    const socket = socketRef.current;
    if (!socket || socket.readyState !== WebSocket.OPEN || !helloReceivedRef.current) {
      return;
    }
    requestCounterRef.current += 1;
    socket.send(
      JSON.stringify({
        type: "subscribe",
        request_id: `req-${requestCounterRef.current}`,
        channels: currentChannels(),
      }),
    );
  }, [currentChannels]);

  const subscribeChannel = useCallback(
    (channel: EventChannel, handlers?: EventChannelHandlers) => {
      channelRefsRef.current.set(channel, (channelRefsRef.current.get(channel) ?? 0) + 1);

      let handlerID: number | null = null;
      if (handlers) {
        handlerID = nextHandlerIDRef.current++;
        const channelHandlers =
          channelHandlersRef.current.get(channel) ?? new Map<number, EventChannelHandlers>();
        channelHandlers.set(handlerID, handlers);
        channelHandlersRef.current.set(channel, channelHandlers);
      }

      sendSubscribe();

      return () => {
        const current = channelRefsRef.current.get(channel) ?? 0;
        if (current <= 1) {
          channelRefsRef.current.delete(channel);
        } else {
          channelRefsRef.current.set(channel, current - 1);
        }

        if (handlerID != null) {
          const channelHandlers = channelHandlersRef.current.get(channel);
          channelHandlers?.delete(handlerID);
          if (channelHandlers && channelHandlers.size === 0) {
            channelHandlersRef.current.delete(channel);
          }
        }

        sendSubscribe();
      };
    },
    [sendSubscribe],
  );

  function dispatchChannelMessage(
    channel: EventChannel,
    kind: "snapshot" | "event",
    message: EventsSnapshotMessage | EventsEventMessage,
  ) {
    const handlers = channelHandlersRef.current.get(channel);
    if (!handlers) {
      return;
    }
    for (const entry of handlers.values()) {
      if (kind === "snapshot") {
        entry.onSnapshot?.(message);
      } else {
        entry.onEvent?.(message);
      }
    }
  }

  /** Patches a progress reading into the cached list; false when a re-read is needed. */
  function applyDownloadPreparationProgressToCache(
    authority: ProfileRequestContextSnapshot | null,
    event: Parameters<typeof applyDownloadPreparationProgress>[1],
  ) {
    const key = adminDownloadPreparationsKey(authority);
    const cached = queryClient.getQueryData<AdminDownloadPreparationList>(key);
    if (!cached) return true; // nothing is showing the list; nothing to refresh
    const next = applyDownloadPreparationProgress(cached, event);
    if (!next) return false;
    queryClient.setQueryData(key, next);
    return true;
  }

  function handleSnapshot(
    message: EventsSnapshotMessage,
    refreshSessions: () => void,
    refreshAdminStats: () => void,
    refreshQueries: (...filters: QueryFilters[]) => void,
    refreshHistoryImports: (run?: HistoryImportRun) => void,
    refreshDownloadPreparations: () => void,
    refreshDownloadStorage: () => void,
  ) {
    switch (message.channel) {
      case "download_preparations":
        // The channel sends no snapshot body; a (re)subscription means events
        // may have been missed, so re-read the list and the storage views.
        refreshDownloadPreparations();
        refreshDownloadStorage();
        break;
      case "downloads":
        // A null snapshot: events may have been missed, so re-read the
        // device copies and entries the storage views list.
        refreshDownloadStorage();
        break;
      case "jobs":
        if (Array.isArray(message.data)) {
          hydrateAdminJobSnapshot(queryClient, message.data as AdminJob[]);
          for (const job of message.data as AdminJob[]) {
            settleWaiterRef.current(job);
          }
        }
        break;
      case "sessions":
        refreshSessions();
        // Catalog changes may have been missed while disconnected. The live
        // session events below leave the stats alone.
        refreshAdminStats();
        break;
      case "tasks":
        // Reconnect must also catch up history/metrics for tasks that finished
        // while disconnected. One sweep avoids refetching each detail twice.
        // A plugin update check that finished meanwhile may have changed the
        // installations too.
        refreshQueries(
          { queryKey: adminKeys.tasks() },
          { queryKey: adminKeys.pluginInstallations() },
        );
        break;
      case "scans":
        hydrateScans(queryClient, (message.data as ScanRun[]) ?? []);
        break;
      case "history_import":
        refreshHistoryImports();
        break;
      case "notifications":
        if (Array.isArray(message.data)) {
          const rows = message.data as AppNotification[];
          applyNotificationsSnapshot(queryClient, rows);
          // A reconnect sends request changes made while the socket was down
          // as unread rows here, not as notification.created events.
          if (rows.some(isRequestNotification)) {
            refreshQueries(...REQUEST_STATE_QUERIES);
          }
        }
        break;
      default:
        break;
    }
    dispatchChannelMessage(message.channel, "snapshot", message);
  }

  function handleNotificationEvent(
    message: EventsEventMessage,
    refreshQueries: (...filters: QueryFilters[]) => void,
  ) {
    if (message.event === "notification.created") {
      const notification = message.data as AppNotification;
      // A request changed state (approved, declined, arrived). The scheduler
      // batches a burst (a scan fulfilling many requests) into one refetch.
      if (isRequestNotification(notification)) {
        refreshQueries(...REQUEST_STATE_QUERIES);
      }
      if (
        notification.profile_id &&
        activeProfileIDRef.current &&
        notification.profile_id !== activeProfileIDRef.current
      ) {
        return;
      }
      applyNotificationCreated(queryClient, notification);
      const content = notificationToast(notification);
      if (content) toast(content.title, { description: content.description });
      return;
    }
    if (message.event === "notification.read") {
      applyNotificationRead(queryClient, message.data as NotificationReadEventPayload);
    }
  }

  function handleEvent(
    message: EventsEventMessage,
    realtimeAuthority: ProfileRequestContextSnapshot | null,
    refreshSessions: () => void,
    refreshAdminStats: () => void,
    refreshQueries: (...filters: QueryFilters[]) => void,
    refreshHistoryImports: (run?: HistoryImportRun) => void,
    refreshDownloadPreparations: () => void,
    refreshDownloadStorage: () => void,
  ) {
    switch (message.channel) {
      case "download_preparations":
        if (message.event === "download_storage.changed") {
          // Clean-up or a revoke changed what the storage views show.
          refreshDownloadStorage();
          break;
        }
        if (
          message.event === "download_preparation.progress" &&
          isDownloadPreparationProgressEvent(message.data) &&
          applyDownloadPreparationProgressToCache(realtimeAuthority, message.data)
        ) {
          break;
        }
        refreshDownloadPreparations();
        break;
      case "downloads":
        // A device download was registered, changed status or was removed.
        refreshDownloadStorage();
        break;
      case "catalog":
        {
          const isItemChange = CATALOG_ITEM_CHANGED_EVENTS.has(message.event);
          catalogInvalidation.schedule({
            itemId: isItemChange ? catalogEventContentID(message.data) : undefined,
            libraryId: catalogEventLibraryID(message.data),
            allowDashboardRefetch: allowDashboardRealtimeUpdatesRef.current,
            // An item changing inside a library does not change the set of
            // libraries, so the admin library lists stay untouched.
            includeLibraryLists: !isItemChange,
          });
          refreshAdminStats();
        }
        break;
      case "jobs":
        applyAdminJobUpdate(queryClient, message.data as AdminJob);
        handleJobSideEffects(
          queryClient,
          message.data as AdminJob,
          message.event,
          allowDashboardRealtimeUpdatesRef.current,
        );
        settleWaiterRef.current(message.data as AdminJob);
        break;
      case "sessions":
        if (message.event === "sessions.replaced") {
          refreshSessions();
        } else if (message.event === "session.paused" || message.event === "session.resumed") {
          applyAdminSessionPauseEvent(queryClient, realtimeAuthority, message.data);
        }
        break;
      case "tasks":
        if (message.event === "task.updated") {
          // Task frames fan out across nodes without source identity, while HTTP
          // task execution state belongs to the serving process.
          const task = message.data as Pick<TaskInfo, "key" | "state">;
          const filters: QueryFilters[] = [
            { queryKey: adminKeys.tasks(), exact: true },
            { queryKey: adminKeys.tasksIncludingHidden(), exact: true },
            { queryKey: adminKeys.task(task.key), exact: true },
          ];
          if (task.state === "idle") {
            filters.push(
              { queryKey: adminKeys.taskHistory(task.key) },
              { queryKey: adminKeys.taskMetrics(task.key) },
            );
            // A finished plugin update check may have updated plugins or
            // recorded a refused update on them.
            if (task.key === "check_plugin_updates") {
              filters.push({ queryKey: adminKeys.pluginInstallations() });
            }
          }
          refreshQueries(...filters);
        }
        break;
      case "scans":
        applyScanUpdate(queryClient, message.data as ScanRun, message.event);
        break;
      case "history_import":
        refreshHistoryImports(message.data as HistoryImportRun);
        break;
      case "settings":
        if (message.event === "jellyfin_compat.web_operation.updated") {
          applyJellyfinCompatOperationUpdate(
            queryClient,
            message.data as JellyfinCompatOperationStatus,
            realtimeAuthority,
          );
        }
        break;
      case "user_state":
        handleUserStateEvent(
          queryClient,
          message.data as UserStatePayload,
          activeProfileIDRef.current,
          (playbackStopped, homeTitles) => {
            if (!realtimeAuthority?.profileId) return;
            const pending = homeProgressRefreshRef.current;
            let titles = homeTitles;
            if (pending) {
              if (isEventsAuthorityActive(pending.authority)) {
                titles = mergeChangedTitles(pending.titles, titles);
                if (pending.due || !playbackStopped || pending.playbackStopped) {
                  pending.titles = titles;
                  return;
                }
              }
              window.clearTimeout(pending.timer);
            }
            const refresh = {
              authority: realtimeAuthority,
              playbackStopped,
              titles,
              due: false,
              timer: window.setTimeout(
                () => {
                  refresh.due = true;
                  setCatchUpSignal((signal) => signal + 1);
                },
                playbackStopped ? 600 : 30_000,
              ),
            };
            homeProgressRefreshRef.current = refresh;
          },
        );
        break;
      case "notifications":
        handleNotificationEvent(message, refreshQueries);
        break;
      default:
        break;
    }
    dispatchChannelMessage(message.channel, "event", message);
  }

  useEffect(() => {
    if (pageActivity.canApplyRealtimeUpdates) {
      setHiddenGraceExpired(false);
      return;
    }
    const timer = window.setTimeout(
      () => setHiddenGraceExpired(true),
      HIDDEN_EVENTS_SOCKET_GRACE_MS,
    );
    return () => window.clearTimeout(timer);
  }, [pageActivity.canApplyRealtimeUpdates]);

  useEffect(() => {
    if (!pageActivity.canApplyRealtimeUpdates) {
      if (hiddenAtRef.current === null) {
        hiddenAtRef.current = Date.now();
        hideCountRef.current += 1;
      }
      return;
    }
    const hiddenAt = hiddenAtRef.current;
    hiddenAtRef.current = null;
    if (!authenticatedUserID) {
      shouldCatchUpOnFocusRef.current = false;
      watchStateCatchUpRef.current = null;
      watchStateScopeRef.current = null;
      watchStateMissedFramesRef.current = false;
      return;
    }
    // A suspended page (a phone browser in the background) runs no timers, so
    // the grace timer may not have closed the socket. Frames were probably
    // missed, and the socket may have died without a close event: replace it.
    if (hiddenAt !== null && Date.now() - hiddenAt >= HIDDEN_EVENTS_SOCKET_GRACE_MS) {
      shouldCatchUpOnFocusRef.current = true;
      if (socketRef.current) {
        watchStateMissedFramesRef.current = true;
        setSocketGeneration((generation) => generation + 1);
      }
    }
    if (hiddenAt !== null && droppedSinceCatchUpRef.current) {
      shouldCatchUpOnFocusRef.current = true;
    }
    const watchStateAuthority = watchStateCatchUpRef.current;
    const catchUpWatchState =
      watchStateAuthority !== null && isEventsAuthorityActive(watchStateAuthority);
    const catchUpOnFocus = shouldCatchUpOnFocusRef.current;
    const progress = homeProgressRefreshRef.current;
    const progressDue =
      progress !== null && progress.due && isEventsAuthorityActive(progress.authority);
    if (!catchUpOnFocus && !catchUpWatchState && !progressDue) {
      return;
    }
    // The foreground player covers the routed app and owns everything it
    // needs for uninterrupted playback. Refetching every active query here
    // used to reload profiles, capabilities, theme/settings, branding, and
    // watch detail together whenever a hidden playback tab became visible.
    // Keep the catch-up pending until the watch route exits; the underlying
    // screen will then refresh before it becomes useful again.
    if (isForegroundPlaybackRoute) {
      return;
    }

    const homeAuthority = catchUpWatchState ? watchStateAuthority : captureEventsAuthority();
    watchStateCatchUpRef.current = null;
    if (homeAuthority?.profileId) {
      // After missed frames nothing says what changed, so every row is read again.
      const titles = catchUpOnFocus || catchUpWatchState ? undefined : progress?.titles;
      if (progress) {
        window.clearTimeout(progress.timer);
        homeProgressRefreshRef.current = null;
      }
      watchStateScopeRef.current = homeAuthority;
      // Home's row queries have no live observers. Mark them stale before
      // restarting its load queue, including a first read that raced the gap.
      // Chosen once: cancelling a read puts its row back as it was before.
      const changed = new Set(
        queryClient.getQueryCache().findAll({
          queryKey: sectionKeys.home(),
          predicate: (query) => mayHaveChanged(query, titles),
        }),
      );
      const homeQueries = { predicate: (query: Query) => changed.has(query) };
      void queryClient
        .cancelQueries(homeQueries)
        .then(() => {
          if (isEventsAuthorityActive(homeAuthority)) {
            // The focus catch-up already refetches the active layout query.
            return queryClient.invalidateQueries({
              ...homeQueries,
              refetchType: catchUpOnFocus ? "none" : "active",
            });
          }
        })
        .then(() => {
          if (isEventsAuthorityActive(homeAuthority)) bumpHomeRefreshSignal(queryClient);
        });
    }
    if (!catchUpOnFocus) {
      return;
    }
    shouldCatchUpOnFocusRef.current = false;
    droppedSinceCatchUpRef.current = false;
    void queryClient.refetchQueries({
      type: "active",
      predicate: (query) => !isDashboardQueryKey(query.queryKey),
    });
    // The account record is not a query. An access change made while the
    // socket was down never sends access_changed: the reconnect's ticket
    // already carries the new access.
    void refreshAccount().catch(() => {});
  }, [
    authenticatedUserID,
    catchUpSignal,
    isForegroundPlaybackRoute,
    pageActivity.canApplyRealtimeUpdates,
    queryClient,
    refreshAccount,
  ]);

  useEffect(
    () => () => {
      const pending = homeProgressRefreshRef.current;
      if (pending) window.clearTimeout(pending.timer);
    },
    [],
  );

  useEffect(() => {
    const updateConnectionState = (next: RealtimeConnectionState) => {
      // An access change can be missed while disconnected. Discard
      // offscreen picker pages on either side of the gap, including
      // in-flight prefetches. Leave a mounted draft with its observer.
      if (next === "disconnected" || next === "live") {
        queryClient.removeQueries({
          queryKey: recKeys.tasteSeedItems(),
          predicate: (query) => query.getObserversCount() === 0,
        });
      }
      connectionStateRef.current = next;
      setConnectionState(next);
    };

    if (!authenticatedUserID) {
      updateConnectionState("disconnected");
      return;
    }
    if (!keepSocketOpen) {
      // Frames sent from now on are missed; catch up when the page returns.
      shouldCatchUpOnFocusRef.current = true;
      watchStateMissedFramesRef.current = true;
      updateConnectionState("disconnected");
      return;
    }

    const authority = captureEventsAuthority();
    if (!authority) {
      updateConnectionState("disconnected");
      return;
    }
    const authorityActive = () => isEventsAuthorityActive(authority);
    const adminRefresh = createRealtimeQueryRefreshScheduler(
      queryClient,
      authorityActive,
      (queryKey) => !isDashboardQueryKey(queryKey) || allowDashboardRealtimeUpdatesRef.current,
    );
    // History imports get their own window: a bulk import's runs list reads
    // one run per request, and that read must not hold back the session,
    // task and request refreshes sharing adminRefresh. A runs list polling
    // its active runs is left to that poll, checked when the refresh runs;
    // one that is mid-read is still caught up after it, in case it fails.
    const historyImportRefresh = createRealtimeQueryRefreshScheduler(
      queryClient,
      authorityActive,
      (queryKey) => {
        const state = queryClient.getQueryState(queryKey);
        return (
          !state ||
          state.fetchStatus === "fetching" ||
          adminImportRunsPollInterval(
            state as Parameters<typeof adminImportRunsPollInterval>[0],
          ) === false
        );
      },
    );
    const adminStatsRefresh = createRealtimeQueryRefreshScheduler(
      queryClient,
      authorityActive,
      () => allowDashboardRealtimeUpdatesRef.current,
      ADMIN_STATS_REFRESH_GAP_MS,
    );
    const refreshAdminStats = () => {
      const stats = { queryKey: adminKeys.stats() };
      // Stale at once, so a dashboard opened during the gap reads them again.
      void queryClient.invalidateQueries({ ...stats, refetchType: "none" });
      adminStatsRefresh.schedule(stats);
    };
    const refreshHistoryImports = (run?: HistoryImportRun) =>
      updateHistoryImportCaches(queryClient, historyImportRefresh.schedule, authority, run);
    const refreshSessions = () => {
      if (!authority.profileId) return;
      // Not the admin stats: reading them recounts the whole library, and the
      // active stream counts on screen come from the sessions list.
      adminRefresh.schedule({ queryKey: adminSessionsKey(authority), exact: true });
    };
    const refreshDownloadPreparations = () => {
      if (!authority.profileId) return;
      adminRefresh.schedule({ queryKey: adminDownloadPreparationsKey(authority), exact: true });
    };
    const refreshDownloadStorage = () => {
      if (!authority.profileId) return;
      adminRefresh.schedule({ queryKey: adminDownloadStorageRootKey(authority) });
    };
    let closedByEffect = false;
    let activeSocket: WebSocket | null = null;
    let reconnectingAfterAccessChange = false;
    // Reconnects since a socket last got its hello; the wait grows with it.
    let reconnectFailures = 0;

    const clearReconnect = () => {
      if (reconnectTimerRef.current !== undefined) {
        window.clearTimeout(reconnectTimerRef.current);
        reconnectTimerRef.current = undefined;
      }
    };

    // retryAfterMs is a refused mint's Retry-After, when it sent one.
    const scheduleReconnect = (retryAfterMs = 0) => {
      if (reconnectFailures > 0) reconnectingAfterAccessChange = false;
      if (closedByEffect || reconnectTimerRef.current !== undefined) {
        return;
      }
      // A close code that says how long to wait (an access change, a revoked
      // credential, a profile rebind) sets the delay; otherwise it backs off.
      const delay =
        nextReconnectDelayRef.current ?? reconnectDelayMs(reconnectFailures, retryAfterMs);
      nextReconnectDelayRef.current = null;
      reconnectFailures += 1;
      reconnectTimerRef.current = window.setTimeout(() => {
        reconnectTimerRef.current = undefined;
        if (closedByEffect) {
          return;
        }
        connect();
      }, delay);
    };

    const connect = () => {
      if (closedByEffect) {
        return;
      }
      updateConnectionState("connecting");
      helloReceivedRef.current = false;

      void mintEventsSocketTicket(authority)
        .then((ticket) => {
          if (closedByEffect || !authorityActive()) return;
          openSocket(ticket.ticket);
        })
        .catch((error: unknown) => {
          if (closedByEffect || !authorityActive()) return;
          updateConnectionState("disconnected");
          scheduleReconnect(v2RetryDelayMs(error, 0));
        });
    };

    const openSocket = (ticket: string) => {
      let socket: WebSocket;
      try {
        if (!authorityActive()) return;
        socket = new WebSocket(buildEventsUrl(window.location), [
          "silo.events.v2",
          `silo.ticket.${ticket}`,
        ]);
      } catch {
        updateConnectionState("disconnected");
        scheduleReconnect();
        return;
      }

      activeSocket = socket;
      socketRef.current = socket;
      const hideCountAtOpen = hideCountRef.current;
      // The server sends access_changed and then closes with
      // EVENTS_ACCESS_CHANGED_CLOSE_CODE; whichever arrives first refreshes.
      let accessChangeHandled = false;
      let watchStateSubscribed = false;
      const handleAccessChanged = () => {
        if (accessChangeHandled) return;
        accessChangeHandled = true;
        reconnectingAfterAccessChange = true;
        invalidateAccessDependentState(queryClient, {
          allowDashboardRefetch: allowDashboardRealtimeUpdatesRef.current,
        });
        void refreshAccount().catch(() => {});
        // The new access applies to the next ticket, so reconnect at once.
        nextReconnectDelayRef.current = 0;
      };

      socket.onopen = () => {
        if (closedByEffect || socketRef.current !== socket || !authorityActive()) {
          return;
        }
        // An access change already discarded the old rows and started a read.
        // Let that first read finish. Other reconnects can have missed a change.
        const openedBefore = openedScopeRef.current;
        openedScopeRef.current = authority;
        if (
          openedBefore &&
          isEventsAuthorityActive(openedBefore) &&
          !reconnectingAfterAccessChange
        ) {
          resetWatchCompanionText(queryClient);
        }
        void queryClient.resetQueries({
          queryKey: recKeys.discover(),
          predicate: (query) =>
            !reconnectingAfterAccessChange ||
            query.state.fetchStatus !== "fetching" ||
            query.state.data !== undefined,
        });
        reconnectingAfterAccessChange = false;
        updateConnectionState("live");
      };

      socket.onmessage = (event) => {
        if (closedByEffect || socketRef.current !== socket || !authorityActive()) {
          return;
        }
        const message = parseEventsMessage(event.data);
        if (!message) {
          return;
        }

        switch (message.type) {
          case "hello":
            helloReceivedRef.current = true;
            reconnectFailures = 0;
            sendSubscribe();
            return;
          case "subscribed": {
            if (
              !watchStateSubscribed &&
              authority.profileId &&
              Array.isArray(message.channels) &&
              message.channels.includes("user_state")
            ) {
              watchStateSubscribed = true;
              const priorScope = watchStateScopeRef.current;
              watchStateScopeRef.current = authority;
              const firstSubscription = !priorScope || !isEventsAuthorityActive(priorScope);
              const cachedHome = queryClient
                .getQueriesData({ queryKey: sectionKeys.home() })
                .some(([, data]) => data !== undefined);
              if (watchStateMissedFramesRef.current || (firstSubscription && cachedHome)) {
                watchStateMissedFramesRef.current = false;
                watchStateCatchUpRef.current = authority;
                setCatchUpSignal((signal) => signal + 1);
              }
            }
            // A profile_required rejection means the profile binding was lost
            // (the ticket mint failed or the ticket was not honored). Left
            // alone, this socket would stay healthy for hours while silently
            // delivering no notifications — reconnect with backoff to re-mint.
            const profileRequired = (message.rejected ?? []).some(
              (entry) => entry.channel === "notifications" && entry.code === "profile_required",
            );
            if (profileRequired && activeProfileIDRef.current) {
              // Rebinding requires a fresh handshake (tickets are consumed at
              // upgrade time), so the shared socket must close. The backoff
              // grows to 5 minutes so a persistent notifications-only outage
              // costs the catalog/user_state channels one brief flap per
              // cycle instead of a permanent fast reconnect loop.
              profileRebindAttemptsRef.current += 1;
              nextReconnectDelayRef.current = Math.min(
                300_000,
                1_000 * 2 ** Math.min(profileRebindAttemptsRef.current, 9),
              );
              socket.close();
            } else {
              profileRebindAttemptsRef.current = 0;
            }
            return;
          }
          case "snapshot":
            handleSnapshot(
              message,
              refreshSessions,
              refreshAdminStats,
              adminRefresh.schedule,
              refreshHistoryImports,
              refreshDownloadPreparations,
              refreshDownloadStorage,
            );
            return;
          case "event":
            handleEvent(
              message,
              authority,
              refreshSessions,
              refreshAdminStats,
              adminRefresh.schedule,
              refreshHistoryImports,
              refreshDownloadPreparations,
              refreshDownloadStorage,
            );
            return;
          case "access_changed":
            handleAccessChanged();
            return;
          case "error":
            return;
        }
      };

      socket.onerror = () => {
        if (closedByEffect || socketRef.current !== socket || !authorityActive()) {
          return;
        }
        updateConnectionState("disconnected");
      };

      socket.onclose = (event: CloseEvent) => {
        if (socketRef.current !== socket) {
          return;
        }
        if (
          event.code === EVENTS_ACCESS_CHANGED_CLOSE_CODE &&
          !closedByEffect &&
          authorityActive()
        ) {
          handleAccessChanged();
        } else if (!closedByEffect) {
          droppedSinceCatchUpRef.current = true;
          watchStateMissedFramesRef.current = true;
        }
        if (!closedByEffect && event.code === EVENTS_CREDENTIAL_INVALID_CLOSE_CODE) {
          // A revoked session fails the refresh and signs out, which ends
          // this effect; the long delay keeps a lingering one from looping.
          void refreshAccount().catch(() => {});
          nextReconnectDelayRef.current = CREDENTIAL_INVALID_RECONNECT_DELAY_MS;
        } else if (!closedByEffect && event.code === EVENTS_AUTHORITY_UNAVAILABLE_CLOSE_CODE) {
          nextReconnectDelayRef.current = AUTHORITY_UNAVAILABLE_RECONNECT_DELAY_MS;
        }
        if (
          event.code !== EVENTS_ACCESS_CHANGED_CLOSE_CODE &&
          !closedByEffect &&
          (hiddenAtRef.current !== null || hideCountRef.current !== hideCountAtOpen)
        ) {
          // The socket was up while the page was hidden, and a phone browser
          // may have been suspended then, so frames could have been lost
          // without notice. Catalog and user-state channels send no snapshot
          // on reconnect: catch up now, or when the page returns.
          shouldCatchUpOnFocusRef.current = true;
          setCatchUpSignal((signal) => signal + 1);
        }
        socketRef.current = null;
        activeSocket = null;
        helloReceivedRef.current = false;
        updateConnectionState("disconnected");
        if (!closedByEffect) {
          scheduleReconnect();
        }
      };
    };

    connect();

    return () => {
      closedByEffect = true;
      connectionStateRef.current = "disconnected";
      adminRefresh.cancel();
      adminStatsRefresh.cancel();
      historyImportRefresh.cancel();
      clearReconnect();
      // The server job outlives this socket: keep waiting on it by polling.
      for (const waiter of waitersRef.current.values()) {
        window.clearTimeout(waiter.timeoutId);
        waiter.poll();
      }
      waitersRef.current.clear();
      const socket = activeSocket;
      if (socket && socketRef.current === socket) {
        socketRef.current = null;
      }
      activeSocket = null;
      if (
        socket &&
        (socket.readyState === WebSocket.OPEN || socket.readyState === WebSocket.CONNECTING)
      ) {
        socket.close();
      }
    };
    // Rebind on authority changes, including a replacement PIN proof for the
    // same profile. Ordinary access-token refresh preserves this authority.
  }, [
    authenticatedUserID,
    profile?.id,
    renderedAuthority?.authContextVersion,
    renderedAuthority?.serverOrigin,
    renderedAuthority?.profileId,
    renderedAuthority?.profileToken,
    keepSocketOpen,
    socketGeneration,
    queryClient,
    refreshAccount,
    sendSubscribe,
  ]);

  const awaitAdminJob = useCallback(
    (jobId: string) => {
      const session = captureSessionIdentity();
      const cachedJob = findCachedAdminJob(queryClient, jobId);
      if (cachedJob) {
        if (cachedJob.status === "completed") {
          return Promise.resolve(cachedJob);
        }
        if (cachedJob.status === "failed") {
          return Promise.reject(jobFailedError(cachedJob));
        }
        if (cachedJob.status === "cancelled") {
          return Promise.reject(jobCancelledError(cachedJob));
        }
      }

      // Must match the gate on AdminRealtimeEventChannels: when the jobs
      // channel isn't subscribed (not acting as admin), waiting on a live
      // event would hang until the fallback timeout — poll instead.
      if (!actingAdmin || connectionStateRef.current !== "live") {
        return pollAdminJobUntilTerminal(jobId, session);
      }

      return new Promise<AdminJob>((resolve, reject) => {
        const existing = waitersRef.current.get(jobId);
        if (existing) {
          window.clearTimeout(existing.timeoutId);
        }

        const poll = () => void pollAdminJobUntilTerminal(jobId, session).then(resolve, reject);
        const timeoutId = window.setTimeout(() => {
          waitersRef.current.delete(jobId);
          poll();
        }, 60_000);

        waitersRef.current.set(jobId, { timeoutId, resolve, reject, poll });
      });
    },
    [actingAdmin, queryClient],
  );

  const actionsValue = useMemo<RealtimeEventsActionsContextValue>(
    () => ({
      awaitAdminJob,
      subscribeChannel,
    }),
    [awaitAdminJob, subscribeChannel],
  );

  return (
    <RealtimeEventsActionsContext.Provider value={actionsValue}>
      <RealtimeConnectionStateContext.Provider value={connectionState}>
        {children}
      </RealtimeConnectionStateContext.Provider>
    </RealtimeEventsActionsContext.Provider>
  );
}

export { buildEventsUrl };

function isDashboardQueryKey(queryKey: unknown) {
  return (
    Array.isArray(queryKey) &&
    queryKey[0] === "admin" &&
    (queryKey[1] === "stats" ||
      queryKey[1] === "sessions" ||
      queryKey[1] === "libraries" ||
      queryKey[1] === "users")
  );
}
