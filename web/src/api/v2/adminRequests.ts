import {
  captureProfileRequestContext,
  isProfileRequestContextCurrent,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type {
  RequestIntegration,
  RequestMediaType,
  RequestSettings,
  RequestUserLimit,
} from "@/api/types";
import { v2, problemFieldDetail, V2ProblemError } from "./request";
import type { components } from "./schema";
import { t } from "@/i18n";

type Schemas = components["schemas"];

export type RequestRouteMediaType = RequestRouteTitle["media_type"];
export type RequestRouteConditions = Schemas["AdminRequestRouteConditions"];
export type RequestRouteFacts = Schemas["AdminRequestRouteFacts"];
export type RequestRouteTitle = Schemas["AdminRequestRouteTitle"];

function requireETag(etag?: string) {
  if (!etag) throw new Error(t("web.admin.errors.requestsEditorReload"));
  return etag;
}
export const isRequestEditorConflict = (error: unknown) =>
  error instanceof V2ProblemError && error.status === 412;

export function requestValidationErrors(error: unknown) {
  if (!(error instanceof V2ProblemError) || error.problemType !== "validation_failed") return null;
  const fields: Record<string, string> = {};
  for (const field of error.problem.errors ?? []) {
    if (field.location?.startsWith("body."))
      fields[field.location.slice(5)] = problemFieldDetail(field);
  }
  return { fields, message: error.message };
}
export async function getAdminRequestSettingsV2(): Promise<RequestSettings> {
  let etag = "";
  const body = await v2("GET /api/v2/admin/request-settings", {
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, updated_at: "", etag: requireETag(etag) };
}
export async function putAdminRequestSettingsV2(
  settings: RequestSettings,
): Promise<RequestSettings> {
  const {
    requests_enabled,
    global_max_requests,
    global_window_days,
    global_auto_approval_enabled,
    watchlist_requests,
  } = settings;
  let etag = "";
  const body = await v2("PUT /api/v2/admin/request-settings", {
    headers: { "If-Match": requireETag(settings.etag) },
    body: {
      requests_enabled,
      global_max_requests,
      global_window_days,
      global_auto_approval_enabled,
      // Sent only when read: a server without the setting keeps its own.
      ...(watchlist_requests !== undefined && { watchlist_requests }),
    },
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, updated_at: "", etag: requireETag(etag) };
}
/** The Requests Discover page's layout, with the validator of the read it came from. */
export type DiscoverLayout = Schemas["AdminDiscoverLayout"] & { etag: string };
export type DiscoverRow = Schemas["AdminDiscoverRow"];
/** One row as the editor sends it: a row without its stored list's status. */
export type DiscoverRowBody = Schemas["AdminDiscoverRowBody"];
export type DiscoverRowType = DiscoverRowBody["type"];
export type DiscoverChart = Schemas["AdminDiscoverChart"];
export type DiscoverFilter = Schemas["AdminDiscoverFilter"];
export type DiscoverWatchProvider = Schemas["AdminWatchProvider"];

export async function getAdminDiscoverLayoutV2(): Promise<DiscoverLayout> {
  let etag = "";
  const body = await v2("GET /api/v2/admin/request-discover/layout", {
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, etag: requireETag(etag) };
}
export async function putAdminDiscoverLayoutV2(
  rows: DiscoverRowBody[],
  current: Pick<DiscoverLayout, "etag">,
): Promise<DiscoverLayout> {
  let etag = "";
  const body = await v2("PUT /api/v2/admin/request-discover/layout", {
    headers: { "If-Match": requireETag(current.etag) },
    body: { rows },
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, etag: requireETag(etag) };
}
/** Drops the stored layout so the default one applies again. */
export async function resetAdminDiscoverLayoutV2(
  current: Pick<DiscoverLayout, "etag">,
): Promise<void> {
  await v2("DELETE /api/v2/admin/request-discover/layout", {
    headers: { "If-Match": requireETag(current.etag) },
  });
}
export function previewAdminDiscoverRowV2(row: DiscoverRowBody) {
  return v2("POST /api/v2/admin/request-discover/preview", { body: row });
}
export function listAdminWatchProvidersV2(
  mediaType: RequestMediaType,
  region: string,
): Promise<DiscoverWatchProvider[]> {
  return v2("GET /api/v2/admin/request-discover/watch-providers", {
    query: { media_type: mediaType, region },
  }).then((c) => c.items);
}

export async function getAdminRequestUserLimitV2(userId: number): Promise<RequestUserLimit> {
  let etag = "";
  const body = await v2("GET /api/v2/admin/request-users/{user_id}/limit", {
    path: { user_id: String(userId) },
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, user_id: Number(body.user_id), etag: requireETag(etag) };
}
export async function putAdminRequestUserLimitV2(
  userId: number,
  limit: RequestUserLimit,
): Promise<RequestUserLimit> {
  let etag = "";
  const body = await v2("PUT /api/v2/admin/request-users/{user_id}/limit", {
    path: { user_id: String(userId) },
    headers: { "If-Match": requireETag(limit.etag) },
    body: {
      limit_mode: limit.limit_mode,
      approval_mode: limit.approval_mode,
      max_requests: limit.max_requests ?? null,
      window_days: limit.window_days ?? null,
    },
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, user_id: Number(body.user_id), etag: requireETag(etag) };
}

/**
 * An access group's request approval and limit, with the validator of the
 * read it came from. A group with nothing saved reads as inherit at revision
 * zero, and its first save sends that tag.
 */
export type RequestGroupLimit = Omit<Schemas["AdminRequestGroupLimit"], "group_id"> & {
  group_id: number;
  etag: string;
};
export type RequestGroupLimitBody = Schemas["AdminRequestGroupLimitBody"];

/**
 * The validator names the profile that read it, so the limit is read and
 * saved under one captured authority.
 */
export async function getAdminRequestGroupLimitV2(
  groupId: number,
  profileContext?: ProfileRequestContextSnapshot,
): Promise<RequestGroupLimit> {
  let etag = "";
  const body = await v2("GET /api/v2/admin/request-groups/{group_id}/limit", {
    path: { group_id: String(groupId) },
    profileContext,
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, group_id: Number(body.group_id), etag: requireETag(etag) };
}
export async function putAdminRequestGroupLimitV2(
  limit: Pick<RequestGroupLimit, "group_id" | "etag">,
  body: RequestGroupLimitBody,
  profileContext?: ProfileRequestContextSnapshot,
): Promise<RequestGroupLimit> {
  let etag = "";
  const saved = await v2("PUT /api/v2/admin/request-groups/{group_id}/limit", {
    path: { group_id: String(limit.group_id) },
    headers: { "If-Match": requireETag(limit.etag) },
    body,
    profileContext,
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...saved, group_id: Number(saved.group_id), etag: requireETag(etag) };
}

export async function listAdminRequestIntegrationsV2(): Promise<RequestIntegration[]> {
  const profileContext = captureProfileRequestContext();
  if (!profileContext) throw new StaleApiRequestContextError();
  const seen = new Set<string>();
  const rows: RequestIntegration[] = [];
  let cursor: string | undefined;
  do {
    if (!isProfileRequestContextCurrent(profileContext)) throw new StaleApiRequestContextError();
    const page = await v2("GET /api/v2/admin/request-integrations", {
      profileContext,
      query: { limit: 50, cursor },
    });
    rows.push(...page.items);
    const next = page.page?.has_more ? page.page.next_cursor : undefined;
    if (!page.page?.has_more) break;
    if (!next || seen.has(next)) throw new Error(t("web.admin.errors.integrationPageIncomplete"));
    seen.add(next);
    cursor = next;
  } while (cursor);
  if (!isProfileRequestContextCurrent(profileContext)) throw new StaleApiRequestContextError();
  return rows;
}

export function searchAdminRequestRouteTitlesV2(
  mediaType: RequestRouteMediaType,
  q: string,
  signal?: AbortSignal,
): Promise<RequestRouteTitle[]> {
  return v2("GET /api/v2/admin/request-routes/titles", {
    signal,
    query: { media_type: mediaType, q },
  }).then((result) => result.items);
}
