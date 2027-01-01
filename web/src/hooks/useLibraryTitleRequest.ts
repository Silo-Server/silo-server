import {
  useMoreToRequest,
  usePluginTitle,
  useRequestSystemStatus,
} from "@/hooks/queries/useRequestSystem";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import type { RequestMediaType } from "@/api/types";

/**
 * How the page of a title in the library lets the viewer ask for more of it,
 * such as another version. Only a request plugin can take that, and its form
 * says what is left to ask for. Like the season picker's own check, this reads
 * a status it has rather than fetching it again on every page.
 */
export function useLibraryTitleRequest(
  mediaType: RequestMediaType,
  tmdbID: number,
): {
  /** A plugin runs requests, so the built-in season picker does not apply. */
  plugin: boolean;
  requestable: boolean;
} {
  const { profile } = useCurrentProfile();
  const requests = useRequestFeatureStatus({
    enabled: Boolean(profile?.id) && tmdbID > 0,
    refetchOnMount: false,
  }).data;
  const enabled = Boolean(profile?.id) && Boolean(requests?.requests_enabled && requests.allowed);
  const status = useRequestSystemStatus({ enabled, refetchOnMount: false });
  const title = usePluginTitle(
    { media_type: mediaType, tmdb_id: tmdbID, availability: "available" },
    { enabled, refetchStatus: false },
  );
  const requestable = useMoreToRequest(
    { media_type: mediaType, tmdb_id: tmdbID },
    title?.requestable === true,
  );
  return { plugin: enabled && status.data?.active === true, requestable };
}
