import { useInfiniteQuery, useQueries, useQuery } from "@tanstack/react-query";
import type { ProfileRequestContextSnapshot as Profile } from "@/api/client";
import {
  allPersonalOptions,
  personalOptions,
  type OptionQuery,
} from "@/api/v2/personalChannelEditor";
import { RequestLimiter } from "@/lib/requestLimiter";
import type { RuleDraft } from "@/pages/admin-tv/channelRule";
import { collectionSource } from "./personalChannelDraft";

export const optionKey = (profile: Profile, kind: OptionQuery["kind"]) =>
  ["tv", profile.profileId, "personalOptions", kind] as const;
export const pickedKey = (profile: Profile, kind: OptionQuery["kind"], id: string) =>
  [...optionKey(profile, kind), "picked", id] as const;
const labels = new RequestLimiter(4);

export function useAllOptions(profile: Profile, kind: "library" | "decade", enabled = true) {
  return useQuery({
    enabled,
    queryKey: [...optionKey(profile, kind), "all"],
    queryFn: ({ signal }) => allPersonalOptions(profile, { kind }, signal),
    staleTime: 60_000,
    retry: false,
    gcTime: 0,
  });
}

/** Resolve only the sources actually in the saved rule, including picks beyond page one. */
export function usePersonalSources(profile: Profile, draft: RuleDraft, enabled: boolean) {
  const libraries = useAllOptions(profile, "library", enabled);
  const picked = [
    ...draft.seriesIds.map((id) => ({ kind: "series" as const, id })),
    ...draft.collectionIds.map(collectionSource),
  ];
  const reads = useQueries({
    queries: picked.map(({ kind, id }) => ({
      enabled,
      queryKey: pickedKey(profile, kind, id),
      queryFn: ({ signal }: { signal: AbortSignal }) =>
        labels.run(
          async () => {
            const result = await personalOptions(profile, { kind, q: id, limit: 1 }, signal);
            return result.items.find((item) => item.id === id) ?? null;
          },
          { signal },
        ),
      staleTime: Infinity,
      gcTime: 0,
      retry: false,
    })),
  });
  const collection = (id: string) =>
    reads[draft.seriesIds.length + draft.collectionIds.indexOf(id)]?.data;
  const type =
    draft.collectionIds.length === 1
      ? collection(draft.collectionIds[0]!)?.collection_type
      : undefined;
  const one = draft.collectionIds.length === 1 && !draft.seriesIds.length;
  const listed = (libraries.data ?? []).map((item) => ({ id: Number(item.id), name: item.label }));
  return {
    libraries: listed,
    /** Libraries the rule names that were deleted or that the profile may no longer use. */
    goneLibraries: libraries.isSuccess
      ? draft.filter.library_ids.filter((id) => !listed.some((library) => library.id === id))
      : [],
    collectionOrder:
      one && reads[0]?.isPending ? undefined : one && (type === "manual" || type === "synced"),
    series: (index: number) => reads[index]?.data,
    collection,
    error: [libraries, ...reads].some((q) => q.isError),
    retry: () =>
      [libraries, ...reads].forEach((q) => {
        if (q.isError) void q.refetch();
      }),
  };
}

/** The two collection namespaces page independently but appear in one picker. */
export function useSourceResults(profile: Profile, series: boolean, q: string, enabled: boolean) {
  const first: OptionQuery[] = series
    ? [{ kind: "series" }]
    : [{ kind: "personal_collection" }, { kind: "library_collection" }];
  return useInfiniteQuery({
    queryKey: [
      "tv",
      profile.profileId,
      "personalOptions",
      series ? "series" : "collections",
      "search",
      q,
    ],
    initialPageParam: first,
    queryFn: async ({ signal, pageParam }) => {
      const pages = await Promise.all(
        pageParam.map((query) =>
          personalOptions(profile, { ...query, q: q || undefined, limit: 25 }, signal),
        ),
      );
      const next = pages.flatMap(({ page }, index) =>
        page?.next_cursor ? [{ kind: pageParam[index]!.kind, cursor: page.next_cursor }] : [],
      );
      return { items: pages.flatMap((page) => page.items), next };
    },
    getNextPageParam: (page) => (page.next.length ? page.next : undefined),
    enabled,
    retry: false,
    gcTime: 0,
  });
}
