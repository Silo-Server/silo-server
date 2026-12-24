import { type QueryClient, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { t } from "@/i18n";
import type { FileMarkersResponse, MarkerKind, SetMarkersRequest } from "@/api/types";
import {
  getFileMarkerHistory,
  getFileMarkers,
  getItemMarkerHistory,
  getItemMarkers,
  setFileMarkers,
} from "@/api/v2/markers";
import { v2 } from "@/api/v2/request";
import { adminKeys, itemKeys } from "@/hooks/queries/keys";

// The editor fills its fields once, from the first read it gets. Keeping no
// copy after it closes makes every opening start from the server's markers,
// which detection and providers change on their own.
const EDITOR_READ = { staleTime: 30_000, gcTime: 0 };

/** Loads the markers + provenance for a catalog item's primary file. */
export function useItemMarkers(itemId: string | undefined, options?: { enabled?: boolean }) {
  return useQuery({
    queryKey: itemKeys.markers(itemId ?? ""),
    queryFn: ({ signal }) => getItemMarkers(itemId ?? "", signal),
    enabled: Boolean(itemId) && (options?.enabled ?? true),
    ...EDITOR_READ,
  });
}

/** Loads the markers + provenance for one file (one version of an item). */
export function useFileMarkers(
  itemId: string,
  fileId: number | undefined,
  options?: { enabled?: boolean },
) {
  const id = String(fileId ?? 0);
  return useQuery({
    queryKey: itemKeys.fileMarkers(itemId, id),
    queryFn: ({ signal }) => getFileMarkers(id, signal),
    enabled: fileId != null && (options?.enabled ?? true),
    ...EDITOR_READ,
  });
}

/**
 * Sets/clears manual markers on one file of a catalog item. The file travels
 * with each save, so a save waiting on the network keeps its target.
 */
export function useSetFileMarkers(itemId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ fileId, body }: { fileId: string; body: SetMarkersRequest }) =>
      setFileMarkers(fileId, body),
    onSuccess: (data) => {
      toast.success(t("web.common.toast.markers.saved"));
      queryClient.setQueryData(itemKeys.fileMarkers(itemId, data.file_id), data);
      // A reopened form takes its initial values from the cache before the
      // refetch can tell us whether the primary file changed.
      const itemKey = itemKeys.markers(itemId);
      queryClient.setQueryData<FileMarkersResponse>(itemKey, (current) =>
        current?.file_id === data.file_id ? data : undefined,
      );
      void queryClient.invalidateQueries({ queryKey: itemKey, exact: true });
      invalidateItemMarkerViews(queryClient, itemId);
    },
    onError: (error: unknown) => {
      toast.error(
        error instanceof Error ? error.message : t("web.common.toast.markers.saveFailed"),
      );
    },
  });
}

/**
 * Whether this server can hand manual markers back to detection and providers.
 * The web app can be newer than the server that answers, which would refuse
 * the request.
 */
export function useManualMarkerReset(enabled: boolean) {
  const { data } = useQuery({
    queryKey: ["playback", "connection-capabilities"],
    queryFn: () => v2("GET /api/v2/playback/capabilities"),
    enabled,
  });
  return data?.features.includes("manual_marker_reset_v1") === true;
}

/**
 * Hands the named manual markers of one file back to detection and providers.
 * They fill in later, so there is no result to keep.
 */
export function useResetFileMarkers(itemId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ fileId, kinds }: { fileId: string; kinds: MarkerKind[] }) =>
      setFileMarkers(fileId, Object.fromEntries(kinds.map((kind) => [kind, "automatic"]))),
    onSuccess: () => {
      toast.success(t("web.common.toast.markers.reset"));
      invalidateItemMarkerViews(queryClient, itemId);
    },
    onError: (error: unknown) => {
      toast.error(
        error instanceof Error ? error.message : t("web.common.toast.markers.resetFailed"),
      );
    },
  });
}

export function useFileMarkerHistory(
  fileId: number | undefined,
  options?: { enabled?: boolean; limit?: number },
) {
  const limit = options?.limit ?? 25;
  return useQuery({
    queryKey: [...adminKeys.markerFileHistory(fileId ?? 0), limit],
    queryFn: ({ signal }) => getFileMarkerHistory(fileId ?? 0, limit, signal),
    enabled: fileId != null && (options?.enabled ?? true),
    staleTime: 30_000,
  });
}

/**
 * Detail/watch responses embed markers, and the history lists every save, so
 * refresh them after a save. Invalidate by the item-scoped prefix (without the
 * trailing libraryId/fileId discriminators) so every cached variant is
 * refreshed. The marker history root covers the item and file histories.
 */
function invalidateItemMarkerViews(queryClient: QueryClient, itemId: string) {
  void queryClient.invalidateQueries({ queryKey: ["items", "detail", itemId] });
  void queryClient.invalidateQueries({ queryKey: ["items", "watchDetail", itemId] });
  void queryClient.invalidateQueries({ queryKey: adminKeys.markerHistoryRoot() });
}

export function useItemMarkerHistory(
  itemId: string | undefined,
  options?: { enabled?: boolean; limit?: number },
) {
  const limit = options?.limit ?? 25;
  const historyKey = itemId ? adminKeys.markerItemHistory(itemId) : adminKeys.markerItemHistory("");
  return useQuery({
    queryKey: [...historyKey, limit],
    queryFn: ({ signal }) => getItemMarkerHistory(itemId ?? "", limit, signal),
    enabled: Boolean(itemId) && (options?.enabled ?? true),
    staleTime: 30_000,
  });
}
