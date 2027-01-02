import {
  keepPreviousData,
  useInfiniteQuery,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import { adminTvScope, captureAdminTvAuthority } from "@/api/v2/adminTv";
import { accessSubjectKey, type AccessSubjectRef } from "@/api/v2/adminTvAccess";
import {
  draftLiveAccess,
  getLiveAccessActive,
  getLiveAccessSetting,
  listLiveAccessGroups,
  listLiveAccessProfileChannels,
  listLiveAccessProfiles,
  type LiveAccessTarget,
} from "@/api/v2/adminTvLiveAccess";

const STALE_TIME = 30_000;

const keys = {
  all: (scope = adminTvScope()) => ["admin", "tv", scope, "liveAccess"] as const,
  // Not under `all`: saving a setting doesn't change it.
  active: (scope = adminTvScope()) => ["admin", "tv", scope, "liveAccessActive"] as const,
};

/** Whether live access settings decide. False until the server says so. */
export function useLiveAccessActive(): boolean {
  const context = captureProfileRequestContext();
  return (
    useQuery({
      queryKey: keys.active(adminTvScope(context)),
      queryFn: () => getLiveAccessActive(context ?? captureAdminTvAuthority()),
      enabled: context !== null,
      retry: false,
      staleTime: 5 * 60_000,
    }).data ?? false
  );
}

export function useLiveAccessSetting(subject: AccessSubjectRef, enabled = true) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...keys.all(adminTvScope(context)), "setting", accessSubjectKey(subject)],
    queryFn: () => getLiveAccessSetting(subject, context ?? captureAdminTvAuthority()),
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** How many channels each access group has, by its id. */
export function useLiveAccessGroups(enabled: boolean) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...keys.all(adminTvScope(context)), "groups"],
    queryFn: () => listLiveAccessGroups(context ?? captureAdminTvAuthority()),
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** How many channels each profile of a user has. */
export function useLiveAccessProfiles(userId: string, enabled: boolean) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...keys.all(adminTvScope(context)), "profiles", userId],
    queryFn: () => listLiveAccessProfiles(userId, context ?? captureAdminTvAuthority()),
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** What a draft would give. The last answer stays while the next is worked out. */
export function useLiveAccessDraft(
  draft: {
    mode: "all" | "chosen" | "none";
    targets: LiveAccessTarget[];
    profile?: { userId: string; profileId: string };
  },
  enabled: boolean,
) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...keys.all(adminTvScope(context)), "draft", draft],
    queryFn: ({ signal }) =>
      draftLiveAccess(
        {
          mode: draft.mode,
          targets: draft.targets,
          user_id: draft.profile?.userId,
          profile_id: draft.profile?.profileId,
        },
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    enabled: enabled && context !== null,
    placeholderData: keepPreviousData,
    retry: false,
    gcTime: 60_000,
  });
}

/** Every channel for one profile, a page at a time, those that match `search`. */
export function useLiveAccessProfileChannels(
  profile: { userId: string; profileId: string },
  search: string,
  enabled: boolean,
) {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [...keys.all(adminTvScope(context)), "channels", profile, search],
    queryFn: ({ pageParam, signal }) =>
      listLiveAccessProfileChannels(
        profile,
        { search: search || undefined, cursor: pageParam, limit: 100 },
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) =>
      last.page?.has_more ? (last.page.next_cursor ?? undefined) : undefined,
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** Reads everything live access shows again, after any save that can change who has what. */
export function invalidateLiveAccess(client: QueryClient) {
  return client.invalidateQueries({
    predicate: ({ queryKey: [area, part, , what] }) =>
      area === "admin" && part === "tv" && what === "liveAccess",
  });
}

export function useRefreshLiveAccess() {
  const client = useQueryClient();
  return () => invalidateLiveAccess(client);
}
