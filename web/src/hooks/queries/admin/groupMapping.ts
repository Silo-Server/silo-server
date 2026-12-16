// Access groups from a sign-in provider's groups: the mapping editor on the
// Sign-in settings page and the access group status of an account. The rules
// are in docs/architecture/external-sign-in.md ("Access groups from provider
// groups").
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { v2, type V2Body, type V2Result } from "@/api/v2/request";

import { adminKeys } from "../keys";

export type GroupMapping = V2Result<"GET /api/v2/admin/plugins/installations/{id}/group-mapping">;
export type GroupMappingWrite =
  V2Body<"PUT /api/v2/admin/plugins/installations/{id}/group-mapping">;
export type GroupMappingRule = GroupMapping["rules"][number];
export type GroupMappingAccount =
  V2Result<"GET /api/v2/admin/plugins/installations/{id}/group-mapping/accounts">["items"][number];
export type AccountGroupManagement =
  V2Result<"GET /api/v2/admin/users/{id}/access-group-management">;

/** A mapping read with the ETag its save must send. */
export interface GroupMappingEditor {
  mapping: GroupMapping;
  etag: string;
}

export const groupMappingKeys = {
  // Under the admin users prefix: a mapping save moves accounts between
  // groups, and an account write can pin one.
  mapping: (installationId: number) =>
    [...adminKeys.users(), "group-mapping", installationId] as const,
  accounts: (installationId: number, pinned: boolean) =>
    [...adminKeys.users(), "group-mapping", installationId, "accounts", pinned] as const,
  account: (userId: number) => [...adminKeys.users(), "access-group-management", userId] as const,
};

async function readMapping(installationId: number): Promise<GroupMappingEditor> {
  let etag = "";
  const mapping = await v2("GET /api/v2/admin/plugins/installations/{id}/group-mapping", {
    path: { id: String(installationId) },
    onResponse: (response) => {
      etag = response.headers.get("ETag") ?? "";
    },
  });
  return { mapping, etag };
}

/** One sign-in provider's group mapping; off while installationId is null. */
export function useGroupMapping(installationId: number | null) {
  return useQuery({
    queryKey: groupMappingKeys.mapping(installationId ?? 0),
    queryFn: () => readMapping(installationId as number),
    enabled: installationId !== null,
    staleTime: 0,
    retry: false,
  });
}

/**
 * Saves a mapping. Turning it off answers once every account it placed is in
 * the fallback group, so the page waits on it.
 */
export function useSaveGroupMapping(installationId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({ etag, body }: { etag: string; body: GroupMappingWrite }) => {
      let next = "";
      const mapping = await v2("PUT /api/v2/admin/plugins/installations/{id}/group-mapping", {
        path: { id: String(installationId) },
        body,
        headers: { "If-Match": etag },
        retryAuthentication: false,
        onResponse: (response) => {
          next = response.headers.get("ETag") ?? "";
        },
      });
      return { mapping, etag: next } satisfies GroupMappingEditor;
    },
    retry: false,
    onSuccess: (saved) => {
      queryClient.setQueryData(groupMappingKeys.mapping(installationId), saved);
      void queryClient.invalidateQueries({ queryKey: adminKeys.users() });
    },
  });
}

/** Linked accounts an administrator keeps (pinned) or the rules place, a page at a time. */
export function useGroupMappingAccounts(installationId: number, pinned: boolean, enabled: boolean) {
  return useInfiniteQuery({
    queryKey: groupMappingKeys.accounts(installationId, pinned),
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) =>
      v2("GET /api/v2/admin/plugins/installations/{id}/group-mapping/accounts", {
        path: { id: String(installationId) },
        query: {
          pinned: pinned ? "true" : "false",
          limit: 50,
          ...(pageParam ? { cursor: pageParam } : {}),
        },
      }),
    getNextPageParam: (page) => (page.page?.has_more ? page.page.next_cursor : undefined),
    enabled,
    staleTime: 0,
    retry: false,
  });
}

/** Hands the chosen linked accounts to the provider's rules. */
export function useAdoptGroupMappingAccounts(installationId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (userIds: number[]) =>
      v2("POST /api/v2/admin/plugins/installations/{id}/group-mapping/adopt", {
        path: { id: String(installationId) },
        body: { user_ids: userIds.map(String) },
        retryAuthentication: false,
      }),
    retry: false,
    onSuccess: () => void queryClient.invalidateQueries({ queryKey: adminKeys.users() }),
  });
}

/** Who owns an account's access group: an administrator or a provider's rules. */
export function useAccountGroupManagement(userId: number, enabled: boolean) {
  return useQuery({
    queryKey: groupMappingKeys.account(userId),
    queryFn: () =>
      v2("GET /api/v2/admin/users/{id}/access-group-management", { path: { id: String(userId) } }),
    enabled,
    staleTime: 30_000,
    retry: false,
  });
}

/** Pins an account's access group, or hands it back to its provider's rules. */
export function useSetAccessGroupPinned(userId: number) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (pinned: boolean) =>
      v2("PUT /api/v2/admin/users/{id}/access-group-management", {
        path: { id: String(userId) },
        body: { pinned },
        retryAuthentication: false,
      }),
    retry: false,
    onSuccess: (state) => {
      queryClient.setQueryData(groupMappingKeys.account(userId), state);
      void queryClient.invalidateQueries({ queryKey: adminKeys.users() });
    },
  });
}
