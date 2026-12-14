import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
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

// Server Activity and Scheduled Tasks observe the same queue. Only the Tasks
// page requests historical aggregates, on a separate, slower timer.
export function useAdminSubtitleJobs(cursor?: string) {
  const profileContext = captureProfileRequestContext();
  const { canApplyRealtimeUpdates } = usePageActivity();
  const key = monitorKey(profileContext);
  const capability = useQuery({
    queryKey: [...key, "capabilities"],
    enabled: !!profileContext,
    queryFn: async () => {
      try {
        const result = await v2("GET /api/v2/admin/subtitle-jobs/capabilities", {
          profileContext: profileContext ?? undefined,
        });
        return result.state === "available" && result.available === true && result.allowed === true
          ? "available"
          : "unavailable";
      } catch (error) {
        // Replace the cached grant on a refusal. A later outage must not
        // restore jobs from before access changed.
        if (isNotFoundProblem(error)) return "unsupported";
        if (
          (error instanceof V2ProblemError || error instanceof V2TransportError) &&
          (error.status === 401 || error.status === 403)
        )
          return "denied";
        throw error;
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
  const query = useQuery({
    queryKey: [...key, "active", cursor],
    enabled: available,
    queryFn: () =>
      v2("GET /api/v2/admin/subtitle-jobs", {
        profileContext: profileContext ?? undefined,
        query: { cursor, limit: 10 },
      }),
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
    capabilityError: capability.isError || capability.data === "denied",
    isError: query.isError,
    total: data?.total ?? 0,
    jobs: data?.items ?? [],
  };
}

export function useSubtitleHistory(period: SubtitlePeriod, enabled: boolean) {
  const profileContext = captureProfileRequestContext();
  const { canApplyRealtimeUpdates } = usePageActivity();
  return useQuery({
    queryKey: [...monitorKey(profileContext), "history", period],
    enabled: enabled && !!profileContext,
    queryFn: () =>
      v2("GET /api/v2/admin/subtitle-jobs/history", {
        profileContext: profileContext ?? undefined,
        query: { period },
      }),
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
