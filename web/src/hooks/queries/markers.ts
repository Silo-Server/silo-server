import { type QueryClient, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { t } from "@/i18n";
import type { FileMarkersResponse, SetMarkersRequest } from "@/api/types";
import {
  getFileMarkerHistory,
  getFileMarkers,
  getItemMarkerHistory,
  getItemMarkers,
  resetFileMarkers,
  setFileMarkers,
  setItemMarkers,
} from "@/api/v2/markers";
import { adminKeys, itemKeys } from "@/hooks/queries/keys";

/** Loads the markers + provenance for a catalog item's primary file. */
export function useItemMarkers(itemId: string | undefined, options?: { enabled?: boolean }) {
  return useQuery({
    queryKey: itemKeys.markers(itemId ?? ""),
    queryFn: ({ signal }) => getItemMarkers(itemId ?? "", signal),
    enabled: Boolean(itemId) && (options?.enabled ?? true),
    staleTime: 30_000,
  });
}

/** Sets/clears manual markers on a catalog item's primary file. */
export function useSetItemMarkers(itemId: string | undefined) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (body: SetMarkersRequest) => setItemMarkers(itemId ?? "", body),
    onSuccess: (data) => {
      toast.success(t("web.common.toast.markers.saved"));
      if (itemId) {
        queryClient.setQueryData(itemKeys.markers(itemId), data);
        queryClient.setQueryData(itemKeys.fileMarkers(itemId, data.file_id), data);
        invalidateItemMarkerViews(queryClient, itemId);
      }
    },
    onError: (error: unknown) => {
      toast.error(
        error instanceof Error ? error.message : t("web.common.toast.markers.saveFailed"),
      );
    },
  });
}

/** Loads the markers + provenance for one file (one version of an item). */
export function useFileMarkers(
  itemId: string,
  fileId: number | undefined,
  options?: { enabled?: boolean },
) {
  return useQuery({
    queryKey: itemKeys.fileMarkers(itemId, fileId ?? 0),
    queryFn: ({ signal }) => getFileMarkers(fileId ?? 0, signal),
    enabled: fileId != null && (options?.enabled ?? true),
    staleTime: 30_000,
  });
}

/**
 * Sets/clears manual markers on one file of a catalog item. The file travels
 * with each save, so a save waiting on the network keeps its target.
 */
export function useSetFileMarkers(itemId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ fileId, body }: { fileId: number; body: SetMarkersRequest }) =>
      setFileMarkers(fileId, body),
    onSuccess: (data) => {
      toast.success(t("web.common.toast.markers.saved"));
      storeFileMarkers(queryClient, itemId, data);
    },
    onError: (error: unknown) => {
      toast.error(
        error instanceof Error ? error.message : t("web.common.toast.markers.saveFailed"),
      );
    },
  });
}

/**
 * Hands one file's manually set or removed markers back to automatic
 * detection. The server then refreshes the item's markers in the background.
 */
export function useResetFileMarkers(itemId: string) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (fileId: number) => resetFileMarkers(fileId),
    onSuccess: (data) => {
      toast.success(t("web.common.toast.markers.reset"));
      storeFileMarkers(queryClient, itemId, data);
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
/** Stores one file's markers as a write returned them. */
function storeFileMarkers(queryClient: QueryClient, itemId: string, data: FileMarkersResponse) {
  queryClient.setQueryData(itemKeys.fileMarkers(itemId, data.file_id), data);
  // The item read may name this file, so drop it too; exact, so the file
  // entry just written stays fresh.
  void queryClient.invalidateQueries({ queryKey: itemKeys.markers(itemId), exact: true });
  invalidateItemMarkerViews(queryClient, itemId);
}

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
