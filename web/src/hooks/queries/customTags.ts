import { useQuery } from "@tanstack/react-query";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import { v2 } from "@/api/v2/request";
import { catalogKeys } from "./keys";

export interface CustomTagCount {
  tag: string;
  title_count: number;
}

/**
 * The custom tags on the titles the active profile can see, or the profile
 * profileContext names, most used first: the metadata editor's suggestions
 * and the tags a profile can exclude.
 */
export function useCatalogCustomTags(profileContext?: ProfileRequestContextSnapshot) {
  return useQuery({
    queryKey: [...catalogKeys.customTags, profileContext?.profileId ?? "active"],
    queryFn: async ({ signal }): Promise<CustomTagCount[]> =>
      (await v2("GET /api/v2/catalog/custom-tags", { signal, profileContext })).items,
    staleTime: 60_000,
  });
}
