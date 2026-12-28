import { useQuery } from "@tanstack/react-query";

import { readTVHomeRows } from "@/api/v2/tvHomeRows";
import { useTVProfileId } from "@/hooks/queries/tv";
import { tvKeys } from "@/hooks/queries/tvKeys";

/** The cache key of a profile's On Now rows, Home's or the editor's. */
export function tvHomeRowsKey(profileId: ReturnType<typeof useTVProfileId>, editing: boolean) {
  return [...tvKeys.homeRows(profileId), editing ? "editing" : "home"] as const;
}

/** The acting profile's On Now rows on Home, and their validator; `editing` reads the editor's list. */
export function useTVHomeRows({
  editing = false,
  enabled = true,
}: { editing?: boolean; enabled?: boolean } = {}) {
  const profileId = useTVProfileId();
  return useQuery({
    queryKey: tvHomeRowsKey(profileId, editing),
    queryFn: ({ signal }) => readTVHomeRows(editing, signal),
    enabled: enabled && profileId !== null,
    staleTime: 60 * 1000,
    retry: false,
  });
}
