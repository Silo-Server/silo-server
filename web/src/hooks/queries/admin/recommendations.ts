import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { v2 } from "@/api/v2/request";
import { usePageActivity } from "@/hooks/usePageActivity";
import { t } from "@/i18n";
import { adminKeys } from "../keys";
import { toast } from "sonner";

export function useRecommendationsStatus() {
  const pageActivity = usePageActivity();
  return useQuery({
    queryKey: adminKeys.recommendationsStatus(),
    queryFn: () => v2("GET /api/v2/admin/recommendations/status"),
    refetchInterval: (query) => {
      if (!pageActivity.canApplyRealtimeUpdates) return false;
      const data = query.state.data;
      const hasActiveJob =
        Boolean(data?.embeddings.running) ||
        Boolean(data?.taste_profiles.running) ||
        Boolean(data?.cowatch.running) ||
        Boolean(data?.recommendations.running) ||
        (data?.stale_sweep.pending ?? 0) > 0;
      return hasActiveJob ? 5_000 : false;
    },
    refetchIntervalInBackground: false,
  });
}

export function useTriggerEmbeddings() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: () =>
      v2("POST /api/v2/admin/recommendations/trigger/embeddings", { retryAuthentication: false }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: adminKeys.recommendationsStatus() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error
          ? err.message
          : t("web.admin.recommendations.jobs.triggerEmbeddingsFailed"),
      );
    },
  });
}

export function useTriggerTasteProfiles() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: () =>
      v2("POST /api/v2/admin/recommendations/trigger/taste-profiles", {
        retryAuthentication: false,
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: adminKeys.recommendationsStatus() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error
          ? err.message
          : t("web.admin.recommendations.jobs.triggerTasteProfilesFailed"),
      );
    },
  });
}

export function useTriggerCowatch() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: () =>
      v2("POST /api/v2/admin/recommendations/trigger/cowatch", { retryAuthentication: false }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: adminKeys.recommendationsStatus() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error
          ? err.message
          : t("web.admin.recommendations.jobs.triggerCowatchFailed"),
      );
    },
  });
}

export function useTriggerRecommendations() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: () =>
      v2("POST /api/v2/admin/recommendations/trigger/recommendations", {
        retryAuthentication: false,
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: adminKeys.recommendationsStatus() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error
          ? err.message
          : t("web.admin.recommendations.jobs.triggerRecommendationsFailed"),
      );
    },
  });
}

/**
 * Deletes the embedding lock, every item embedding, taste profiles and
 * per-profile cached rows. Not retried: a later replay would also delete what
 * the embedding job built since. The caller reports success and failure.
 */
export function useResetEmbeddings() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: () =>
      v2("POST /api/v2/admin/recommendations/embeddings/reset", { retryAuthentication: false }),
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: adminKeys.recommendationsStatus() });
      // The lock card reads the lock from the stored settings.
      queryClient.invalidateQueries({ queryKey: adminKeys.serverSettings() });
    },
  });
}
