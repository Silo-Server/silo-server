import { usePluginTitle } from "@/hooks/queries/useRequestSystem";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import type { RequestMediaType } from "@/api/types";

/**
 * Whether the page of a title in the library offers a request for more of it,
 * such as another version. Only a request plugin can take one, and its form
 * says what is left to ask for. Like the season picker's own check, this reads
 * a status it has rather than fetching it again on every page.
 */
export function useLibraryTitleRequestable(mediaType: RequestMediaType, tmdbID: number): boolean {
  const { profile } = useCurrentProfile();
  const requests = useRequestFeatureStatus({
    enabled: Boolean(profile?.id) && tmdbID > 0,
    refetchOnMount: false,
  }).data;
  const plugin = usePluginTitle(
    { media_type: mediaType, tmdb_id: tmdbID, availability: "available" },
    {
      enabled: Boolean(profile?.id) && Boolean(requests?.requests_enabled && requests.allowed),
      refetchStatus: false,
    },
  );
  return plugin?.requestable === true;
}
