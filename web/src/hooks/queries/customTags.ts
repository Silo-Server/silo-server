import { useQuery } from "@tanstack/react-query";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import { v2 } from "@/api/v2/request";
import { catalogKeys } from "./keys";

export interface CustomTagCount {
  tag: string;
  title_count: number;
}

/** A custom tag in the form the server stores it: trimmed, inner whitespace collapsed, lowercase. */
export function normalizeCustomTag(tag: string) {
  return tag.trim().replace(/\s+/gu, " ").toLowerCase();
}

/**
 * The custom tags on the titles the active profile can see, or the profile
 * profileContext names, most used first.
 */
export function useCatalogCustomTags(
  profileContext?: ProfileRequestContextSnapshot,
  enabled = true,
) {
  return useQuery({
    queryKey: [...catalogKeys.customTags, profileContext?.profileId ?? "active"],
    queryFn: async ({ signal }): Promise<CustomTagCount[]> =>
      (await v2("GET /api/v2/catalog/custom-tags", { signal, profileContext })).items,
    staleTime: 60_000,
    enabled,
  });
}
