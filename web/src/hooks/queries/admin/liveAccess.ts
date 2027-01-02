import {
  keepPreviousData,
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import { adminTvScope, captureAdminTvAuthority } from "@/api/v2/adminTv";
import {
  accessSubjectKey,
  dismissLiveAccessUpgrade,
  draftLiveAccess,
  getLiveAccessSetting,
  getLiveAccessUpgrade,
  listLiveAccessCollections,
  listLiveAccessGroups,
  listLiveAccessPeople,
  listLiveAccessProfileChannels,
  listLiveAccessProfiles,
  listLiveAccessSubjects,
  type AccessSubjectRef,
  type LiveAccessTarget,
} from "@/api/v2/adminTvLiveAccess";

const STALE_TIME = 30_000;

const keys = {
  all: (scope = adminTvScope()) => ["admin", "tv", scope, "liveAccess"] as const,
  // Not under `all`: no change of access changes it.
  upgrade: (scope = adminTvScope()) => ["admin", "tv", scope, "liveAccessUpgrade"] as const,
};

/** What the upgrade to live access settings changed, until an administrator puts it away. */
export function useLiveAccessUpgrade() {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: keys.upgrade(adminTvScope(context)),
    queryFn: () => getLiveAccessUpgrade(context ?? captureAdminTvAuthority()),
    enabled: context !== null,
    // A page without the notice says that nothing changed: try again first.
    retry: 2,
    staleTime: STALE_TIME,
  });
}

export function useDismissLiveAccessUpgrade() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: () => dismissLiveAccessUpgrade(),
    onSuccess: async () => {
      // A read started before it would bring the notice back.
      await client.cancelQueries({ queryKey: keys.upgrade() });
      client.setQueryData(keys.upgrade(), null);
    },
  });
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

/** Who was given each collection and how many of its channels wait, by the collection's id. */
export function useLiveAccessCollections(enabled: boolean) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...keys.all(adminTvScope(context)), "collections"],
    queryFn: () => listLiveAccessCollections(context ?? captureAdminTvAuthority()),
    select: (items) => new Map(items.map((item) => [item.collection_id, item])),
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** What someone's access can be asked about. */
export type LiveAccessAsked = { sourceId: string } | { collectionId: string };

/**
 * The groups, users and limited profiles, a page at a time: those that match
 * `search`, or, asked about a source or a collection, those with access or
 * without.
 */
export function useLiveAccessSubjects(
  asked: (LiveAccessAsked & { access: "has" | "none" }) | { search: string },
  enabled = true,
) {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [...keys.all(adminTvScope(context)), "subjects", asked],
    queryFn: ({ pageParam, signal }) =>
      listLiveAccessSubjects(
        {
          ...("search" in asked
            ? { search: asked.search || undefined }
            : {
                access: asked.access,
                ...("sourceId" in asked
                  ? { source_id: asked.sourceId }
                  : { collection_id: asked.collectionId }),
              }),
          cursor: pageParam,
          limit: 50,
        },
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

/** The profiles that can watch a channel, or those that can't, a page at a time. */
export function useLiveAccessPeople(channelId: string, access: "has" | "none", enabled = true) {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [...keys.all(adminTvScope(context)), "people", channelId, access],
    queryFn: ({ pageParam, signal }) =>
      listLiveAccessPeople(
        { channel_id: channelId, access, cursor: pageParam, limit: 50 },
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
