import type { QueryClient } from "@tanstack/react-query";
import { latestImportRun, type PersonalImportRun } from "@/api/v2/historyImportTypes";

// A start request learns its run IDs only from the response. Hold early
// events on the pending mutation, never in an unverified monitor entry.
class PendingImportStart {
  private events = new Map<string, PersonalImportRun>();

  record(event: PersonalImportRun) {
    this.events.set(event.id, latestImportRun(this.events.get(event.id), event));
  }

  reconcile<T extends PersonalImportRun>(run: T): T {
    const event = this.events.get(run.id);
    if (!event || event.user_id !== run.user_id || event.profile_id !== run.profile_id) return run;
    return latestImportRun(run, {
      ...run,
      ...event,
      cancelable: run.cancelable && !event.terminal,
    });
  }

  clear() {
    this.events.clear();
  }
}

const startKey = (scope: string) => ["history-imports", "start", scope] as const;

export function importStartOptions(scope: string) {
  return {
    mutationKey: startKey(scope),
    onMutate: () => new PendingImportStart(),
    onSettled: (
      _data: unknown,
      _error: Error | null,
      _variables: unknown,
      start?: PendingImportStart,
    ) => start?.clear(),
  };
}

export function recordEarlyImportEvent(
  client: QueryClient,
  scope: string,
  event: PersonalImportRun,
) {
  const starts = client.getMutationCache().findAll({
    mutationKey: startKey(scope),
    status: "pending",
  });
  for (const { state } of starts) {
    if (state.context instanceof PendingImportStart) state.context.record(event);
  }
}
