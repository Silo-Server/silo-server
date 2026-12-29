/**
 * Issues, as the viewer sees them: whether they can report, their own
 * reports, and what they can do with one. Administration lives in
 * admin/issues.ts so the launch bundle carries none of it.
 */
import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";

import {
  addIssueReportComment,
  createIssueReport,
  getIssueReport,
  getIssueStatus,
  listIssueReports,
  reopenIssueReport,
  resolveIssueReport,
  withdrawIssueReport,
  type IssueReport,
  type IssueReportCreateBody,
  type IssueStatus,
} from "@/api/v2/issues";
import { adminKeys, issueKeys } from "./keys";

const ISSUES_STALE_TIME = 30_000;

/** The capability: read before showing "Report a problem". */
export function useIssueStatus(options: { enabled?: boolean; refetchOnMount?: "always" } = {}) {
  return useQuery({
    queryKey: issueKeys.status(),
    queryFn: getIssueStatus,
    staleTime: 5 * 60_000,
    enabled: options.enabled ?? true,
    refetchOnMount: options.refetchOnMount ?? true,
    retry: false,
  });
}

/** The viewer's reports, newest first, a page at a time. */
export function useMyIssueReports(status: IssueStatus | undefined) {
  return useInfiniteQuery({
    queryKey: issueKeys.list({ status: status ?? "all" }),
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) => listIssueReports({ status, cursor: pageParam }, signal),
    // A cursor the list already visited would loop; stop there.
    getNextPageParam: (last, _pages, _lastParam, params) =>
      last.nextCursor && !params.includes(last.nextCursor) ? last.nextCursor : undefined,
    staleTime: ISSUES_STALE_TIME,
  });
}

export function useIssueReport(id: string | undefined) {
  return useQuery({
    queryKey: issueKeys.one(id ?? ""),
    queryFn: () => getIssueReport(id!),
    enabled: Boolean(id),
    staleTime: ISSUES_STALE_TIME,
  });
}

function refreshIssueLists(queryClient: QueryClient) {
  void queryClient.invalidateQueries({ queryKey: issueKeys.listRoot() });
  // An admin reporting a problem sees it in the queue too.
  void queryClient.invalidateQueries({ queryKey: adminKeys.issuesRoot() });
}

export function useCreateIssueReport() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (body: IssueReportCreateBody) => createIssueReport(body),
    onSuccess: (report) => {
      queryClient.setQueryData(issueKeys.one(report.id), report);
      refreshIssueLists(queryClient);
    },
  });
}

type IssueAction =
  | { action: "comment"; body: string; sharingShown?: boolean }
  | { action: "resolve" }
  | { action: "reopen" }
  | { action: "withdraw" };

/**
 * One report's actions. A resolve or reopen answers with the report, which
 * replaces the cached copy; a comment answers with the new entry, so the
 * report is read again; a withdrawal removes it.
 */
export function useIssueReportAction(id: string) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: async (input: IssueAction): Promise<IssueReport | "refetch" | null> => {
      switch (input.action) {
        case "comment":
          await addIssueReportComment(id, input.body, input.sharingShown);
          return "refetch";
        case "resolve":
          return resolveIssueReport(id);
        case "reopen":
          return reopenIssueReport(id);
        case "withdraw":
          await withdrawIssueReport(id);
          return null;
      }
    },
    onSuccess: (result) => {
      if (result === null) queryClient.removeQueries({ queryKey: issueKeys.one(id), exact: true });
      else if (result !== "refetch") queryClient.setQueryData(issueKeys.one(id), result);
    },
    // A refused action still refreshes: an administrator may have acted first.
    onSettled: (result, error) => {
      // The timeline may not ride on the answer; read the report again.
      if (error || result !== null) {
        void queryClient.invalidateQueries({ queryKey: issueKeys.one(id) });
      }
      refreshIssueLists(queryClient);
    },
  });
}
