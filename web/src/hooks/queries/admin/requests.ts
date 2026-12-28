import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { v2 } from "@/api/v2/request";
import { t } from "@/i18n";
import {
  getAdminRequestSettingsV2,
  putAdminRequestSettingsV2,
  listAdminRequestIntegrationsV2,
  searchAdminRequestRouteTitlesV2,
  type RequestRouteMediaType,
} from "@/api/v2/adminRequests";
import { adminKeys, requestKeys, sectionKeys } from "../keys";
import { REQUESTS_STALE_TIME, invalidateRequestSurfaces } from "../useRequests";

export {
  useRequestGroupLimit,
  useRequestUserLimit,
  useUpdateRequestGroupLimit,
  useUpdateRequestUserLimit,
} from "./requestLimits";

export function useRequestSettings() {
  return useQuery({
    queryKey: adminKeys.requestSettings(),
    queryFn: getAdminRequestSettingsV2,
    staleTime: REQUESTS_STALE_TIME,
  });
}

export function useUpdateRequestSettings() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: putAdminRequestSettingsV2,
    onSuccess: (saved) => {
      toast.success(t("web.admin.requests.toast.settingsSaved"));
      // The editor adopts the saved record; the cache has to hold it first,
      // or a clean editor would follow the query back to the replaced one.
      queryClient.setQueryData(adminKeys.requestSettings(), saved);
      queryClient.invalidateQueries({ queryKey: requestKeys.status() });
      // The Add row gallery offers the request rows only while requests are
      // on, and Home's request rows empty or fill with the setting.
      queryClient.invalidateQueries({ queryKey: ["recipe-catalog"] });
      queryClient.invalidateQueries({ queryKey: sectionKeys.all });
      invalidateRequestSurfaces(queryClient);
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.requests.toast.settingsSaveFailed"),
      );
      // A refused save (412) means someone else saved; read their version so
      // a discarded draft starts from it.
      queryClient.invalidateQueries({ queryKey: adminKeys.requestSettings() });
    },
  });
}

export function useRequestIntegrations() {
  return useQuery({
    queryKey: adminKeys.requestIntegrations(),
    queryFn: listAdminRequestIntegrationsV2,
    staleTime: REQUESTS_STALE_TIME,
  });
}

/**
 * Titles to try the routing rules on. Admin-only, and it answers while
 * requests are turned off, unlike the requesters' search.
 */
export function useRequestRouteTitles(
  mediaType: RequestRouteMediaType,
  query: string,
  options: { enabled?: boolean } = {},
) {
  const q = query.trim();
  return useQuery({
    queryKey: adminKeys.requestRouteTitles(mediaType, q),
    queryFn: ({ signal }) => searchAdminRequestRouteTitlesV2(mediaType, q, signal),
    enabled: (options.enabled ?? true) && q.length > 1,
    staleTime: 5 * 60 * 1000,
    retry: false,
  });
}

export function useAdminRequestCapabilities() {
  return useQuery({
    queryKey: [...adminKeys.requestsRoot(), "capabilities"],
    queryFn: () => v2("GET /api/v2/admin/requests/capabilities"),
    staleTime: REQUESTS_STALE_TIME,
  });
}
