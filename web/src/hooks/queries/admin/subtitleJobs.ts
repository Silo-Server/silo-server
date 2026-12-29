import { type QueryClient, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { captureProfileRequestContext, StaleApiRequestContextError } from "@/api/client";
import { adminAuthorityScope, requireAdminAuthority } from "@/api/v2/adminAuthority";
import {
  isNotFoundProblem,
  isTransientV2Error,
  v2,
  V2ProblemError,
  V2TransportError,
  type V2Result,
  type V2Query,
} from "@/api/v2/request";
import { usePageActivity } from "@/hooks/usePageActivity";
import { t } from "@/i18n";

export type SubtitleJob = V2Result<"GET /api/v2/admin/subtitle-jobs">["items"][number];
export type SubtitlePeriod = NonNullable<
  V2Query<"GET /api/v2/admin/subtitle-jobs/history">["period"]
>;

function monitorKey(context: ReturnType<typeof captureProfileRequestContext>) {
  return ["admin", "subtitleJobs", adminAuthorityScope(context)] as const;
}

function accessDenied(error: unknown) {
  return (
    (error instanceof V2ProblemError || error instanceof V2TransportError) &&
    (error.status === 401 || error.status === 403)
  );
}

function useMonitorAccess() {
  const client = useQueryClient();
  const profileContext = captureProfileRequestContext();
  const key = monitorKey(profileContext);

  function clearPages() {
    client.removeQueries({ queryKey: [...key, "active"] });
    client.removeQueries({ queryKey: [...key, "history"] });
  }

  function onReadError(error: unknown): never {
    if (accessDenied(error)) {
      // Both views share a grant. An older capability request must not
      // reinstate it after a queue or history read was refused.
      const queryKey = [...key, "capabilities"];
      void client.cancelQueries({ queryKey });
      client.setQueryData(queryKey, "denied");
      clearPages();
    }
    throw error;
  }

  return { profileContext, key, clearPages, onReadError };
}

function useSubtitleJobCapability() {
  const { profileContext, key, clearPages } = useMonitorAccess();
  const { canApplyRealtimeUpdates } = usePageActivity();
  const capability = useQuery({
    queryKey: [...key, "capabilities"],
    enabled: !!profileContext,
    queryFn: async () => {
      try {
        const result = await v2("GET /api/v2/admin/subtitle-jobs/capabilities", {
          profileContext: profileContext ?? undefined,
        });
        if (result.state === "available" && result.available === true && result.allowed === true)
          return "available";
        clearPages();
        return "unavailable";
      } catch (error) {
        // Replace the cached grant on a refusal. A later outage must not
        // restore jobs from before access changed.
        if (!isNotFoundProblem(error) && !accessDenied(error)) throw error;
        clearPages();
        return isNotFoundProblem(error) ? "unsupported" : "denied";
      }
    },
    staleTime: ({ state }) =>
      state.data === "denied" || state.data === "unsupported" ? 0 : 5 * 60_000,
    refetchInterval: ({ state }) => (canApplyRealtimeUpdates && state.error ? 30_000 : false),
  });
  const available =
    !!profileContext &&
    capability.data === "available" &&
    (!capability.isError || isTransientV2Error(capability.error));
  return {
    available,
    capabilityError: capability.isError || capability.data === "denied",
    isLoading: capability.isLoading,
  };
}

export function refreshSubtitleJobs(client: QueryClient) {
  return client.invalidateQueries({ queryKey: monitorKey(captureProfileRequestContext()) });
}

// Server Activity and Insights share the first page. Only the expanded
// section in Activity requests history, on a separate, slower timer.
export function useAdminSubtitleJobs(cursor?: string) {
  const { profileContext, key, onReadError } = useMonitorAccess();
  const { available, capabilityError, isLoading } = useSubtitleJobCapability();
  const { canApplyRealtimeUpdates } = usePageActivity();
  const query = useQuery({
    queryKey: [...key, "active", cursor],
    enabled: available,
    queryFn: () =>
      v2("GET /api/v2/admin/subtitle-jobs", {
        profileContext: profileContext ?? undefined,
        query: { cursor, limit: 10 },
      }).catch(onReadError),
    staleTime: 4_000,
    refetchInterval: (query) =>
      !canApplyRealtimeUpdates ? false : query.state.data?.items.length ? 5_000 : 30_000,
  });
  // A disabled query still exposes its last result. Hide its rows and
  // counts in both admin views when the capability changes.
  const data = available ? query.data : undefined;
  return {
    data,
    available,
    capabilityError,
    isLoading: isLoading || query.isLoading,
    isError: query.isError,
    total: data?.total ?? 0,
    jobs: data?.items ?? [],
  };
}

export function useSubtitleHistory(period: SubtitlePeriod) {
  const { profileContext, key, onReadError } = useMonitorAccess();
  const { canApplyRealtimeUpdates } = usePageActivity();
  return useQuery({
    queryKey: [...key, "history", period],
    enabled: !!profileContext,
    queryFn: () =>
      v2("GET /api/v2/admin/subtitle-jobs/history", {
        profileContext: profileContext ?? undefined,
        query: { period },
      }).catch(onReadError),
    staleTime: 55_000,
    refetchInterval: canApplyRealtimeUpdates ? 60_000 : false,
  });
}

export function useCancelSubtitleJob() {
  const client = useQueryClient();
  const profileContext = captureProfileRequestContext();
  return useMutation({
    retry: false,
    mutationFn: async (id: string) => {
      if (!profileContext) throw new StaleApiRequestContextError();
      requireAdminAuthority(profileContext);
      await v2("POST /api/v2/admin/subtitle-jobs/{job_id}/cancel", {
        profileContext,
        path: { job_id: id },
        retryAuthentication: false,
      });
    },
    onError: () => toast.error(t("web.admin.subtitleJobs.cancelError")),
    onSettled: () =>
      client.invalidateQueries({ queryKey: [...monitorKey(profileContext), "active"] }),
  });
}
