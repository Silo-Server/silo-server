import { v2, V2ProblemError, type V2Body, type V2Result } from "./request";
import type { components } from "./schema";

type Schemas = components["schemas"];

/** Issues: the capability, a viewer's own issues, and their actions. */
export type IssueFeatureStatus = Schemas["IssueFeatureStatus"];
export type IssueReport = Schemas["IssueReport"];
export type IssueActivityEntry = Schemas["IssueActivityEntry"];
export type IssueTarget = Schemas["IssueTarget"];
export type IssueVersion = Schemas["IssueVersion"];
export type IssueClientObservations = Schemas["IssueClientObservations"];
export type IssueStatus = IssueReport["status"];
export type IssueTargetKind = Schemas["IssueTargetRef"]["kind"];
export type IssueCategory = Schemas["IssueReportCreateBody"]["category"];
export type IssueReportCreateBody = V2Body<"POST /api/v2/issues">;

/** Categories in the server's display order; an unknown one renders as other. */
export const ISSUE_CATEGORIES: readonly IssueCategory[] = [
  "video",
  "audio",
  "subtitles",
  "metadata",
  "version",
  "other",
];

export function knownIssueCategory(value: string): IssueCategory {
  return (ISSUE_CATEGORIES as readonly string[]).includes(value)
    ? (value as IssueCategory)
    : "other";
}

/** Longest description a report may carry. */
export const ISSUE_DESCRIPTION_MAX = 2000;

/** Rows per page of the viewer's list; the server answers at most 50. */
export const ISSUE_PAGE_SIZE = 25;

export interface IssueReportPage {
  items: IssueReport[];
  nextCursor?: string;
}

export function getIssueStatus(): Promise<IssueFeatureStatus> {
  return v2("GET /api/v2/issues/status");
}

/** Whether the viewer can report issues on this server now. */
export function canReportIssues(status: IssueFeatureStatus | undefined): boolean {
  return status?.state === "available" && status.allowed;
}

export async function listIssueReports(
  params: { status?: IssueStatus; contentId?: string; cursor?: string },
  signal?: AbortSignal,
): Promise<IssueReportPage> {
  const page = await v2("GET /api/v2/issues", {
    query: {
      status: params.status,
      content_id: params.contentId,
      cursor: params.cursor,
      limit: ISSUE_PAGE_SIZE,
    },
    signal,
  });
  return {
    items: page.items,
    nextCursor: page.page?.has_more ? page.page.next_cursor : undefined,
  };
}

export function getIssueReport(id: string): Promise<IssueReport> {
  return v2("GET /api/v2/issues/{id}", { path: { id } });
}

/**
 * Sends one report. Repeating it with the same `submission_id` answers with
 * the report the first try made, so a retry after a lost answer is safe.
 */
export function createIssueReport(
  body: IssueReportCreateBody,
): Promise<V2Result<"POST /api/v2/issues">> {
  return v2("POST /api/v2/issues", { body });
}

/**
 * Adds a comment. `sharingShown` says the form told the viewer that comments
 * go to the server's outside issue tracker; without it the comment stays on
 * the server.
 */
export function addIssueReportComment(
  id: string,
  body: string,
  sharingShown = false,
): Promise<IssueActivityEntry> {
  return v2("POST /api/v2/issues/{id}/comments", {
    path: { id },
    body: sharingShown ? { body, tracker_disclosure_shown: true } : { body },
  });
}

/** "It's fixed for me": the answer reads the same whether it resolved or left a note. */
export function resolveIssueReport(id: string): Promise<IssueReport> {
  return v2("POST /api/v2/issues/{id}/resolve", { path: { id } });
}

export function reopenIssueReport(id: string): Promise<IssueReport> {
  return v2("POST /api/v2/issues/{id}/reopen", { path: { id } });
}

export function withdrawIssueReport(id: string): Promise<void> {
  return v2("DELETE /api/v2/issues/{id}", { path: { id } }).then(() => undefined);
}

/**
 * The ways a report create can be refused that the dialog explains itself.
 * A 429 with a retry time clears with time (the daily limit, or request
 * throttling); one without is the open-report limit, which clears only as
 * issues are resolved.
 */
export type IssueCreateRefusal = "unavailable" | "disabled" | "quota" | "later";

export function issueCreateRefusal(error: unknown): IssueCreateRefusal | null {
  if (!(error instanceof V2ProblemError)) return null;
  if (error.status === 404) return "unavailable";
  if (error.problemType === "capability_disabled") return "disabled";
  if (error.status === 429) return error.retryAfterSeconds != null ? "later" : "quota";
  return null;
}

/** A reopen another open report already covers. */
export function isIssueReopenConflict(error: unknown): boolean {
  return error instanceof V2ProblemError && error.status === 409;
}
