import { t } from "@/i18n";
import type { IssueCategory, IssueStatus } from "./issues";
import { problemFieldDetail, v2, V2ProblemError, type V2Body } from "./request";
import type { components } from "./schema";

type Schemas = components["schemas"];

export type AdminIssue = Schemas["AdminIssue"];
export type AdminIssueDetail = Schemas["AdminIssueDetail"];
export type AdminIssueFile = Schemas["AdminIssueFile"];
export type AdminIssueReport = Schemas["AdminIssueReport"];
export type AdminIssueActivity = Schemas["AdminIssueActivity"];
export type AdminIssuePlayback = Schemas["AdminIssuePlayback"];
export type AdminIssueCounts = Schemas["AdminIssueCounts"];
export type AdminIssueSettings = Schemas["AdminIssueSettings"];
export type AdminIssueTracker = Schemas["AdminIssueTracker"];
export type AdminIssueTrackerState = AdminIssueTracker["state"];
export type IssueTrackerKind = Schemas["AdminIssueTrackerKind"];
export type IssueTrackerConnection = Schemas["AdminIssueTrackerConnection"];
export type IssueTrackerConnectionCreate = V2Body<"POST /api/v2/admin/issue-trackers">;
export type IssueTrackerConnectionWrite = V2Body<"PATCH /api/v2/admin/issue-trackers/{id}">;

/** Rows per queue page; the server answers at most 50. */
export const ADMIN_ISSUE_PAGE_SIZE = 25;

export interface AdminIssueFilter {
  status: IssueStatus;
  category?: IssueCategory;
  q?: string;
  contentId?: string;
}

export interface AdminIssuePage {
  items: AdminIssue[];
  nextCursor?: string;
}

/** A guarded write needs the validator of the row it read. */
function requireETag(etag: string | undefined): string {
  if (!etag || etag === "*") throw new Error(t("web.admin.issues.errors.reloadFirst"));
  return etag;
}

export async function listAdminIssues(
  filter: AdminIssueFilter,
  cursor: string | undefined,
  signal?: AbortSignal,
): Promise<AdminIssuePage> {
  const page = await v2("GET /api/v2/admin/issues", {
    query: {
      status: filter.status,
      category: filter.category,
      q: filter.q || undefined,
      content_id: filter.contentId,
      cursor,
      limit: ADMIN_ISSUE_PAGE_SIZE,
    },
    signal,
  });
  return {
    items: page.items,
    nextCursor: page.page?.has_more ? page.page.next_cursor : undefined,
  };
}

export function getAdminIssueCounts(): Promise<AdminIssueCounts> {
  return v2("GET /api/v2/admin/issues/counts");
}

export function getAdminIssue(id: string): Promise<AdminIssueDetail> {
  return v2("GET /api/v2/admin/issues/{id}", { path: { id } });
}

export function updateAdminIssue(
  id: string,
  etag: string,
  body: V2Body<"PATCH /api/v2/admin/issues/{id}">,
): Promise<AdminIssue> {
  return v2("PATCH /api/v2/admin/issues/{id}", {
    path: { id },
    headers: { "If-Match": requireETag(etag) },
    body,
    retryAuthentication: false,
  });
}

export function replyAdminIssue(
  id: string,
  body: V2Body<"POST /api/v2/admin/issues/{id}/replies">,
): Promise<AdminIssueActivity> {
  return v2("POST /api/v2/admin/issues/{id}/replies", {
    path: { id },
    body,
    retryAuthentication: false,
  });
}

export function deleteAdminIssue(id: string, etag: string): Promise<void> {
  return v2("DELETE /api/v2/admin/issues/{id}", {
    path: { id },
    headers: { "If-Match": requireETag(etag) },
  }).then(() => undefined);
}

export function forwardAdminIssue(id: string): Promise<void> {
  return v2("POST /api/v2/admin/issues/{id}/forward", { path: { id } }).then(() => undefined);
}

export function getAdminIssueSettings(): Promise<AdminIssueSettings> {
  return v2("GET /api/v2/admin/issue-settings");
}

export function updateAdminIssueSettings(
  etag: string,
  body: V2Body<"PATCH /api/v2/admin/issue-settings">,
): Promise<AdminIssueSettings> {
  return v2("PATCH /api/v2/admin/issue-settings", {
    headers: { "If-Match": requireETag(etag) },
    body,
  });
}

export async function listAvailableIssueTrackers(): Promise<IssueTrackerKind[]> {
  return (await v2("GET /api/v2/admin/issue-trackers/available")).items;
}

export async function listIssueTrackerConnections(): Promise<IssueTrackerConnection[]> {
  return (await v2("GET /api/v2/admin/issue-trackers")).items;
}

export function createIssueTrackerConnection(
  body: IssueTrackerConnectionCreate,
): Promise<IssueTrackerConnection> {
  return v2("POST /api/v2/admin/issue-trackers", { body, retryAuthentication: false });
}

export function updateIssueTrackerConnection(
  id: string,
  etag: string,
  body: IssueTrackerConnectionWrite,
): Promise<IssueTrackerConnection> {
  return v2("PATCH /api/v2/admin/issue-trackers/{id}", {
    path: { id },
    headers: { "If-Match": requireETag(etag) },
    body,
  });
}

export function deleteIssueTrackerConnection(id: string, etag: string): Promise<void> {
  return v2("DELETE /api/v2/admin/issue-trackers/{id}", {
    path: { id },
    headers: { "If-Match": requireETag(etag) },
  }).then(() => undefined);
}

export function testIssueTrackerConnection(id: string) {
  return v2("POST /api/v2/admin/issue-trackers/{id}/test", { path: { id } });
}

/** Another admin changed the row since it was read. */
export function isIssueEditConflict(error: unknown): boolean {
  return error instanceof V2ProblemError && error.status === 412;
}

/**
 * A 422's field errors, keyed by the part after `body.`: `config.<field>` for
 * the plugin's own form, `name`, `base_url` and so on for the server's.
 */
export function issueTrackerFieldErrors(error: unknown): Record<string, string> {
  const out: Record<string, string> = {};
  if (!(error instanceof V2ProblemError)) return out;
  for (const fieldError of error.problem.errors ?? []) {
    const location = fieldError.location ?? "";
    if (!location.startsWith("body.")) continue;
    const key = location.slice("body.".length);
    if (key && !Object.hasOwn(out, key)) out[key] = problemFieldDetail(fieldError);
  }
  return out;
}
