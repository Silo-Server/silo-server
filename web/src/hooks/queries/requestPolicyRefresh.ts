import type { QueryClient } from "@tanstack/react-query";

import { profileKeys, requestKeys } from "./keys";

const policyReadOrders = new WeakMap<QueryClient, number>();

export interface RequestPolicyRead {
  started: number;
  completed: number;
}

// Order reads when they start and local writes when the server confirms them.
// Profile timestamps have second precision and responses can arrive out of order.
export function nextRequestPolicyOrder(client: QueryClient): number {
  const order = (policyReadOrders.get(client) ?? 0) + 1;
  policyReadOrders.set(client, order);
  return order;
}

export function cancelHouseholdProfileRead(client: QueryClient): void {
  void client.cancelQueries({ queryKey: profileKeys.list(), exact: true });
}

export function invalidateHouseholdProfiles(client: QueryClient): Promise<void> {
  cancelHouseholdProfileRead(client);
  return client.invalidateQueries({ queryKey: profileKeys.list() });
}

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
