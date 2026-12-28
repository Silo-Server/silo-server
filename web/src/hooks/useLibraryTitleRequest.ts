import { useMoreToRequest, usePluginTitle } from "@/hooks/queries/useRequestSystem";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import type { RequestMediaType } from "@/api/types";

/**
 * How the page of a title in the library lets the viewer ask for more of it,
 * such as another version. The plugin's form says what is left to ask for.
 */
export function useLibraryTitleRequest(mediaType: RequestMediaType, tmdbID: number): boolean {
  const { profile } = useCurrentProfile();
  const requests = useRequestFeatureStatus({
    enabled: Boolean(profile?.id) && tmdbID > 0,
    refetchOnMount: false,
  }).data;
  const enabled = Boolean(profile?.id) && Boolean(requests?.requests_enabled && requests.allowed);
  const title = usePluginTitle(
    { media_type: mediaType, tmdb_id: tmdbID, availability: "available" },
    { enabled, refetchStatus: false },
  );
  return useMoreToRequest({ media_type: mediaType, tmdb_id: tmdbID }, title?.requestable === true);
}
