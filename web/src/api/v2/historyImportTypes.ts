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

// Events and HTTP responses can arrive out of order. Import runs have no
// revision. An uncontested HTTP read can reconcile a checkpoint requeue,
// while a late event or an overlapping read must not undo newer progress.
export function latestImportRun<T extends PersonalImportRun>(
  current: T | undefined,
  incoming: T,
  atRequestStart?: T,
): T {
  if (!current) return incoming;
  if (current.terminal) return current;
  if (incoming.terminal) return incoming;
  if (
    current !== atRequestStart &&
    (incoming.fetched < current.fetched ||
      (incoming.fetched === current.fetched &&
        (incoming.history_created < current.history_created ||
          incoming.progress_updated < current.progress_updated ||
          incoming.skipped < current.skipped)) ||
      (incoming.status === "queued" && current.status !== "queued"))
  )
    return incoming.status === "canceling"
      ? { ...current, status: "canceling", cancelable: false }
      : current;
  // Socket payloads omit the pending cancellation flag.
  if (current.status === "canceling" && incoming.status !== "canceling")
    return { ...incoming, status: "canceling", cancelable: false };
  return incoming;
}
