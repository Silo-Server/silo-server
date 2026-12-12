import type { HistoryImportRun, HistoryImportSource } from "@/api/types";
import type { components } from "./schema";

/** Run shape used by personal history import screens, including polling state. */
export type PersonalImportRun = Omit<HistoryImportRun, "status"> & {
  status: HistoryImportRun["status"] | "canceling";
  terminal: boolean;
  cancelable: boolean;
  location?: string;
  retryAfterMs?: number;
};

export function historyImportSourceFromV2(
  source: components["schemas"]["HistoryImportSource"],
): HistoryImportSource {
  return { ...source, id: Number(source.id) };
}

/** Convert the opaque identifiers in the v2 wire response to UI identifiers. */
export function historyImportRunFromV2(
  run: components["schemas"]["HistoryImportRun"],
): PersonalImportRun {
  return {
    ...run,
    status: run.status as PersonalImportRun["status"],
    user_id: Number(run.user_id),
    mapping_id: run.mapping_id === undefined ? undefined : Number(run.mapping_id),
  };
}

// Favorites and ratings for previously counted watches can advance without
// increasing fetched.
const importCounters = [
  "matched",
  "unmatched",
  "history_created",
  "progress_updated",
  "skipped",
  "watchlist_added",
  "favorites_imported",
  "ratings_imported",
] as const;

// Events and HTTP responses can arrive out of order. Import runs have no
// revision. An uncontested HTTP read can reconcile a checkpoint requeue,
// while a late event or an overlapping read must not undo newer progress.
export function latestImportRun<T extends PersonalImportRun>(
  current: T | undefined,
  incoming: T,
  atRequestStart?: T,
): T {
  if (!current) return incoming;
  if (current.terminal) return atRequestStart && incoming.terminal ? incoming : current;
  if (incoming.terminal) return incoming;
  // A requeued run keeps its start time. An old running event can be
  // indistinguishable from a restart until a counter advances or HTTP confirms it.
  if (
    !atRequestStart &&
    current.status === "queued" &&
    current.started_at &&
    incoming.status === "running" &&
    incoming.fetched === current.fetched &&
    importCounters.every((key) => incoming[key] === current[key])
  )
    return current;
  if (
    current !== atRequestStart &&
    (incoming.fetched < current.fetched ||
      (incoming.fetched === current.fetched &&
        importCounters.some((key) => incoming[key] < current[key])) ||
      (incoming.status === "queued" && current.status !== "queued"))
  )
    return incoming.status === "canceling"
      ? { ...current, status: "canceling", cancelable: incoming.cancelable }
      : current;
  // Socket payloads omit the pending cancellation flag.
  if (current.status === "canceling" && incoming.status !== "canceling")
    return { ...incoming, status: "canceling", cancelable: current.cancelable };
  return incoming;
}
