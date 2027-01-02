import { useInfiniteQuery, useQueries, useQuery, useQueryClient } from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import {
  adminTvScope,
  captureAdminTvAuthority,
  listAdminTvChannelPage,
  type Guarded,
} from "@/api/v2/adminTv";
import { listAdminTvSourceGroups } from "@/api/v2/adminTvLive";
import { adminTvKeys, useAdminTvSettings } from "@/hooks/queries/admin/tv";
import {
  accessSubjectKey,
  accessSubjectRefOf,
  type AdminTvAccessAllowances,
  explainAdminTvAccess,
  getAdminTvAccess,
  getAdminTvAccessReach,
  type AccessSubjectRef,
} from "@/api/v2/adminTvAccess";

const STALE_TIME = 30_000;

export const adminTvAccessKeys = {
  all: (scope = adminTvScope()) => ["admin", "tv", scope, "access"] as const,
  subject: (subject: AccessSubjectRef, scope = adminTvScope()) =>
    ["admin", "tv", scope, "access", "subject", accessSubjectKey(subject)] as const,
  summaries: (scope = adminTvScope()) => ["admin", "tv", scope, "access", "summaries"] as const,
  explanations: (scope = adminTvScope()) => ["admin", "tv", scope, "explanations"] as const,
};

function accessQuery(
  subject: AccessSubjectRef,
  context: ReturnType<typeof captureProfileRequestContext>,
) {
  return {
    queryKey: adminTvAccessKeys.subject(subject, adminTvScope(context)),
    queryFn: () => getAdminTvAccess(subject, context ?? captureAdminTvAuthority()),
    retry: false,
  };
}

/** One subject's allowances with the validator its next write sends. */
export function useAdminTvAccess(subject: AccessSubjectRef) {
  const context = captureProfileRequestContext();
  return useQuery({
    ...accessQuery(subject, context),
    enabled: context !== null,
    // A different editor or admin may have changed the target since it was last opened.
    staleTime: 0,
  });
}

/** What an access group gives its members of Live TV: every channel, or what this many allowances reach. */
export type GroupTvAccess = "all" | number;

/**
 * What each of these access groups gives its members. Undefined for one it is
 * not known of, and for all while Live TV is off or not in the build: there is
 * nothing to say then.
 */
export function useGroupTvAccess(
  groupIds: readonly string[],
): (groupId: string) => GroupTvAccess | undefined {
  const context = captureProfileRequestContext();
  const settings = useAdminTvSettings().data?.value;
  const restricted = settings?.enabled === true && settings.access_mode === "restricted";
  const held = useQueries({
    queries: groupIds.map((groupId) => ({
      ...accessQuery({ kind: "group", groupId }, context),
      enabled: context !== null && restricted,
      staleTime: STALE_TIME,
    })),
  });
  return (groupId) => {
    if (!settings?.enabled) return undefined;
    if (settings.access_mode === "everyone") return "all";
    const allowances = held[groupIds.indexOf(groupId)]?.data?.value.allowances;
    return allowances?.some((allowance) => allowance.target.kind === "all")
      ? "all"
      : allowances?.length;
  };
}

/** Allowances covering a source or collection before profile rules apply. */
export function useAdminTvAccessReach(target: { sourceId: string } | { collectionId: string }) {
  const context = captureProfileRequestContext();
  const key =
    "sourceId" in target ? `source/${target.sourceId}` : `collection/${target.collectionId}`;
  return useInfiniteQuery({
    queryKey: [...adminTvAccessKeys.summaries(adminTvScope(context)), "reach", key],
    queryFn: ({ pageParam }) =>
      getAdminTvAccessReach(target, { cursor: pageParam }, context ?? captureAdminTvAuthority()),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) =>
      last.page?.has_more ? (last.page.next_cursor ?? undefined) : undefined,
    enabled: context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** Keep an explanation only while the admin is viewing that question. */
export function useAdminTvAccessExplanation(question: {
  userId: string;
  profileId: string;
  channelId?: string;
}) {
  const context = captureProfileRequestContext();
  return useQuery({
    queryKey: [...adminTvAccessKeys.explanations(adminTvScope(context)), question],
    queryFn: ({ signal }) =>
      explainAdminTvAccess(
        question.userId,
        question.profileId,
        question.channelId,
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    enabled: context !== null,
    retry: false,
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
}

/** Collections and Users share the saved permissions and the validator for the next edit. */
export function useAdoptAdminTvAccess() {
  const queryClient = useQueryClient();
  return (record: Guarded<AdminTvAccessAllowances>) => {
    const subject = accessSubjectRefOf(record.value.subject);
    const scope = adminTvScope(record.profileContext);
    const queryKey = adminTvAccessKeys.subject(subject, scope);
    void queryClient.cancelQueries({ queryKey });
    queryClient.setQueryData(queryKey, record);
    void queryClient.invalidateQueries({ queryKey: adminTvAccessKeys.summaries(scope) });
    void queryClient.invalidateQueries({ queryKey: adminTvKeys.settings(scope) });
    // Reset cancels even a pending first answer and repeats the open question.
    void queryClient.resetQueries({ queryKey: adminTvAccessKeys.explanations(scope) });
    // A profile collection allowance is also a grant counted on the collection.
    if (subject.kind === "profile") {
      void queryClient.invalidateQueries({ queryKey: adminTvKeys.collections(scope) });
    }
  };
}

/** A live source's groups whose name holds `search`, fifty at a time. */
export function useAccessSourceGroups(sourceId: string, search: string, enabled: boolean) {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [
      "admin",
      "tv",
      adminTvScope(context),
      "picker",
      "sourceGroups",
      sourceId,
      search,
    ] as const,
    queryFn: ({ pageParam, signal }) =>
      listAdminTvSourceGroups(
        sourceId,
        { q: search || undefined, cursor: pageParam },
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextCursor,
    enabled: enabled && context !== null && sourceId !== "",
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** The channels whose name or number holds `search`, twenty at a time, in lineup order. */
export function useAccessChannels(
  search: string,
  enabled: boolean,
  /** Only the channels of a collection, or of a source's group. */
  inside?: { collectionId: string } | { sourceId: string; group: string },
) {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [
      "admin",
      "tv",
      adminTvScope(context),
      "picker",
      "channels",
      search,
      inside ?? null,
    ] as const,
    queryFn: ({ pageParam, signal }) =>
      listAdminTvChannelPage(
        {
          q: search || undefined,
          sort: "number",
          limit: 20,
          cursor: pageParam,
          ...(inside === undefined
            ? {}
            : "collectionId" in inside
              ? { collection_id: inside.collectionId }
              : { source_id: inside.sourceId, source_group: inside.group }),
        },
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextCursor,
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}
