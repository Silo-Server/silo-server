/**
 * Issue administration: the queue, one issue's actions, the
 * settings and the tracker connections.
 */
import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";
import { toast } from "sonner";

import {
  createIssueTrackerConnection,
  deleteAdminIssue,
  deleteIssueTrackerConnection,
  forwardAdminIssue,
  getAdminIssue,
  getAdminIssueCounts,
  getAdminIssueSettings,
  listAdminIssues,
  listAvailableIssueTrackers,
  listIssueTrackerConnections,
  replyAdminIssue,
  testIssueTrackerConnection,
  updateAdminIssue,
  updateAdminIssueSettings,
  updateIssueTrackerConnection,
  type AdminIssueFilter,
  type IssueTrackerConnectionCreate,
  type IssueTrackerConnectionWrite,
} from "@/api/v2/adminIssues";
import type { IssueStatus } from "@/api/v2/issues";
import { V2ProblemError } from "@/api/v2/request";
import { t } from "@/i18n";
import { adminKeys, issueKeys } from "../keys";

const ADMIN_ISSUES_STALE_TIME = 10_000;
/** How often the counts (and so the admin nav's badge) are read again. */
export const ADMIN_ISSUE_COUNTS_INTERVAL = 60_000;

export function useAdminIssueQueue(filter: AdminIssueFilter) {
  return useInfiniteQuery({
    queryKey: adminKeys.issueQueue({
      status: filter.status,
      category: filter.category ?? "all",
      q: filter.q?.trim() ?? "",
      contentId: filter.contentId ?? null,
    }),
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) => listAdminIssues(filter, pageParam, signal),
    // A cursor the list already visited would loop; stop there.
    getNextPageParam: (last, _pages, _lastParam, params) =>
      last.nextCursor && !params.includes(last.nextCursor) ? last.nextCursor : undefined,
    // A new search keeps the rows on screen until its first page arrives.
    placeholderData: (previous, previousQuery) =>
      (previousQuery?.queryKey[3] as { status?: string } | undefined)?.status === filter.status
        ? previous
        : undefined,
    staleTime: ADMIN_ISSUES_STALE_TIME,
  });
}

/** Open, resolved and dismissed counts; polled for the admin nav badge. */
export function useAdminIssueCounts(options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: adminKeys.issueCounts(),
    queryFn: getAdminIssueCounts,
    enabled: options.enabled ?? true,
    staleTime: ADMIN_ISSUES_STALE_TIME,
    // A server without issues, or an admin session that lost its
    // rights, answers the same every time.
    refetchInterval: (query) =>
      query.state.error instanceof V2ProblemError && [403, 404].includes(query.state.error.status)
        ? false
        : ADMIN_ISSUE_COUNTS_INTERVAL,
    retry: false,
  });
}

export function useAdminIssue(id: string | undefined) {
  return useQuery({
    queryKey: adminKeys.issue(id ?? ""),
    queryFn: () => getAdminIssue(id!),
    enabled: Boolean(id),
    staleTime: ADMIN_ISSUES_STALE_TIME,
  });
}

function refreshQueue(queryClient: QueryClient) {
  void queryClient.invalidateQueries({ queryKey: adminKeys.issueQueueRoot() });
  void queryClient.invalidateQueries({ queryKey: adminKeys.issueCounts() });
  // The admin's own reports read the issue's status.
  void queryClient.invalidateQueries({ queryKey: issueKeys.all });
}

type AdminIssueAction =
  | { action: "status"; status: IssueStatus; note?: string; etag: string }
  | { action: "reply"; body: string; reportId?: string }
  | { action: "forward" };

/**
 * One issue's actions. The issue is read again after each, refused or
 * not: its timeline and validator change, and another admin may have acted
 * first.
 */
export function useAdminIssueAction(id: string) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (input: AdminIssueAction): Promise<unknown> => {
      switch (input.action) {
        case "status":
          return updateAdminIssue(id, input.etag, { status: input.status, note: input.note });
        case "reply":
          return replyAdminIssue(id, { body: input.body, report_id: input.reportId });
        case "forward":
          return forwardAdminIssue(id);
      }
    },
    onError: (error) =>
      toast.error(error instanceof Error ? error.message : t("web.admin.issues.toast.failed")),
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: adminKeys.issue(id) });
      refreshQueue(queryClient);
    },
  });
}

export function useDeleteAdminIssue() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({ id, etag }: { id: string; etag: string }) => deleteAdminIssue(id, etag),
    onSuccess: (_data, { id }) => {
      queryClient.removeQueries({ queryKey: adminKeys.issue(id), exact: true });
      toast.success(t("web.admin.issues.toast.deleted"));
    },
    onError: (error, { id }) => {
      void queryClient.invalidateQueries({ queryKey: adminKeys.issue(id) });
      toast.error(
        error instanceof Error ? error.message : t("web.admin.issues.toast.deleteFailed"),
      );
    },
    onSettled: () => refreshQueue(queryClient),
  });
}

export function useAdminIssueSettings() {
  return useQuery({
    queryKey: adminKeys.issueSettings(),
    queryFn: getAdminIssueSettings,
    staleTime: ADMIN_ISSUES_STALE_TIME,
  });
}

export function useUpdateAdminIssueSettings() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({
      etag,
      ...body
    }: {
      etag: string;
      enabled?: boolean;
      active_tracker_connection_id?: string;
    }) => updateAdminIssueSettings(etag, body),
    onSuccess: (settings) => {
      queryClient.setQueryData(adminKeys.issueSettings(), settings);
      void queryClient.invalidateQueries({ queryKey: adminKeys.issueCounts() });
      // Turning reporting on or off changes what every viewer is offered.
      void queryClient.invalidateQueries({ queryKey: issueKeys.status() });
    },
  });
}

export function useIssueTrackerKinds(enabled = true) {
  return useQuery({
    queryKey: adminKeys.issueTrackerKinds(),
    queryFn: listAvailableIssueTrackers,
    staleTime: 60_000,
    enabled,
  });
}

export function useIssueTrackerConnections() {
  return useQuery({
    queryKey: adminKeys.issueTrackerConnections(),
    queryFn: listIssueTrackerConnections,
    staleTime: ADMIN_ISSUES_STALE_TIME,
  });
}

function refreshConnections(queryClient: QueryClient) {
  void queryClient.invalidateQueries({ queryKey: adminKeys.issueTrackerConnections() });
  // Deleting the active connection clears it from the settings.
  void queryClient.invalidateQueries({ queryKey: adminKeys.issueSettings() });
}

export function useSaveIssueTrackerConnection() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (
      input:
        | { mode: "create"; body: IssueTrackerConnectionCreate }
        | { mode: "update"; id: string; etag: string; body: IssueTrackerConnectionWrite },
    ) =>
      input.mode === "create"
        ? createIssueTrackerConnection(input.body)
        : updateIssueTrackerConnection(input.id, input.etag, input.body),
    onSuccess: () => toast.success(t("web.admin.issues.trackers.toast.saved")),
    onSettled: () => refreshConnections(queryClient),
  });
}

export function useDeleteIssueTrackerConnection() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({ id, etag }: { id: string; etag: string }) =>
      deleteIssueTrackerConnection(id, etag),
    onSuccess: () => toast.success(t("web.admin.issues.trackers.toast.deleted")),
    onError: (error) =>
      toast.error(
        error instanceof Error ? error.message : t("web.admin.issues.trackers.toast.deleteFailed"),
      ),
    onSettled: () => refreshConnections(queryClient),
  });
}

export function useTestIssueTrackerConnection() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (id: string) => testIssueTrackerConnection(id),
    onSuccess: (result) => {
      if (result.ok) toast.success(t("web.admin.issues.trackers.toast.testPassed"));
      else
        toast.error(
          result.message
            ? t("web.admin.issues.trackers.toast.testFailedReason", { reason: result.message })
            : t("web.admin.issues.trackers.toast.testFailed"),
        );
    },
    onError: (error) =>
      toast.error(
        error instanceof Error ? error.message : t("web.admin.issues.trackers.toast.testFailed"),
      ),
    // The connection records the check's result.
    onSettled: () =>
      void queryClient.invalidateQueries({ queryKey: adminKeys.issueTrackerConnections() }),
  });
}
