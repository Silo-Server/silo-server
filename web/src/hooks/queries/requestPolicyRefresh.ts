import type { QueryClient } from "@tanstack/react-query";

import { requestKeys } from "./keys";

export function cancelPendingRequestStatus(client: QueryClient): void {
  // Invalidating a first read joins its in-flight fetch, which may have
  // captured the previous policy. Cancel it before triggering the refresh.
  void client.cancelQueries({
    queryKey: requestKeys.status(),
    predicate: ({ state }) => state.data === undefined && state.fetchStatus !== "idle",
  });
}

export function invalidateRequestPolicy(client: QueryClient): Promise<void> {
  cancelPendingRequestStatus(client);
  return client.invalidateQueries({ queryKey: requestKeys.all });
}
