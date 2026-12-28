import { useQuery, useQueryClient } from "@tanstack/react-query";

import { readTVGroups } from "@/api/v2/tv";
import { loadGroups } from "@/lib/tv/groups";

import { readOfLineup, retryTVRead, tvKeys, useTVProfileId } from "./tv";

/**
 * The groups of the profile's channels, by name with their counts: every
 * page. It is a list of the lineup's, so it is read again whenever the
 * lineup changes. Empty for a profile whose channels are in no group.
 */
export function useTVGroups(options?: { enabled?: boolean }) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  return useQuery({
    queryKey: [...tvKeys.lineup(profileId), "groups"] as const,
    queryFn: async ({ signal }) => {
      // Judged by the revision rule: a late answer of an older lineup is read again.
      const { answer: list } = await readOfLineup(
        queryClient,
        profileId,
        () => loadGroups(readTVGroups, signal),
        (answer) => answer.lineupRevision,
      );
      return list.items;
    },
    enabled: options?.enabled ?? true,
    staleTime: 60 * 1000,
    retry: retryTVRead,
  });
}
