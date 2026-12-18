import {
  captureProfileRequestContext,
  isProfileRequestContextCurrent,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type {
  LoadRequestIntegrationOptionsRequest,
  MediaRequest,
  RequestIntegration,
  RequestMediaType,
  RequestOptionsToSend,
  RequestOptionOffer,
  RequestSettings,
  RequestTarget,
  RequestUserLimit,
} from "@/api/types";
import { v2, type V2Body, type V2Query, problemFieldDetail, V2ProblemError } from "./request";
import { mediaRequestFromV2 } from "./requests";
import type { components } from "./schema";
import { serverText, t, type MessageKey } from "@/i18n";

type Schemas = components["schemas"];

export type RequestRouteMediaType = Schemas["AdminRequestRoute"]["media_type"];
export type RequestRouteConditions = Schemas["AdminRequestRouteConditions"];
export type RequestRouteDestination = Schemas["AdminRequestRouteDestination"];
/** The editable part of a routing rule; `media_type` is read on create only. */
export type RequestRouteBody = Schemas["AdminRequestRouteBody"];
export type RequestRoutePreview = Schemas["AdminRequestRoutePreviewOutputBody"];
export type RequestRoutePreviewTier = Schemas["AdminRequestRoutePreviewTier"];
export type RequestRoutePreviewRule = Schemas["AdminRequestRoutePreviewRule"];
export type RequestRouteFacts = Schemas["AdminRequestRouteFacts"];
export type RequestRouteTitle = Schemas["AdminRequestRouteTitle"];

/**
 * A routing rule, or a media type's fallback, with the validator of the read
 * it came from. A fallback that was never saved still has one: the server
 * answers it at revision zero, and its first save sends that tag.
 */
export type RequestRoute = Schemas["AdminRequestRoute"] & { etag: string };

function requireETag(etag?: string) {
  if (!etag) throw new Error(t("web.admin.errors.requestsEditorReload"));
  return etag;
}
export const isRequestEditorConflict = (error: unknown) =>
  error instanceof V2ProblemError && error.status === 412;

/**
 * Why the server refused to delete a request server, or null for any other
 * failure. English keeps the server's explanation with its request count or
 * rule names; other languages get this screen's message for the status, as
 * the generic problem text says nothing about what to do. The routing
 * refusal carries no field errors, so a 422 with them (a malformed device
 * header, say) is some other failure.
 */
export function requestServerDeleteRefusal(error: unknown): string | null {
  if (!(error instanceof V2ProblemError) || !error.problem.detail) return null;
  const key: MessageKey | undefined =
    error.status === 409 && error.problemType === "conflict"
      ? "web.admin.settings.requests.serverEditor.deleteInProgress"
      : error.status === 422 &&
          error.problemType === "validation_failed" &&
          !error.problem.errors?.length
        ? "web.admin.settings.requests.serverEditor.deleteRouted"
        : undefined;
  return key ? serverText(key, undefined, error.problem.detail) : null;
}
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
    force_dual_quality,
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
      force_dual_quality,
      version_policy: settings.version_policy,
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

/** How requests find their server: Standard, or Advanced with the rules. */
export type RequestRouting = Schemas["AdminRequestRouting"] & { etag: string };
export type RequestRoutingMode = RequestRouting["mode"];
export async function getAdminRequestRoutingV2(): Promise<RequestRouting> {
  let etag = "";
  const body = await v2("GET /api/v2/admin/request-routing", {
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, etag: requireETag(etag) };
}
export async function putAdminRequestRoutingV2(
  mode: RequestRoutingMode,
  current: Pick<RequestRouting, "etag">,
): Promise<RequestRouting> {
  let etag = "";
  const body = await v2("PUT /api/v2/admin/request-routing", {
    headers: { "If-Match": requireETag(current.etag) },
    body: { mode },
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, etag: requireETag(etag) };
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
      version_policy: limit.version_policy,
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
function integrationBody(
  integration: RequestIntegration,
): V2Body<"POST /api/v2/admin/request-integrations"> {
  return {
    name: integration.name,
    enabled: integration.enabled,
    base_url: integration.base_url,
    api_key_ref: integration.api_key_ref,
    capability_id: integration.capability_id ?? "",
    installation_id: String(integration.installation_id ?? ""),
    supported_media_types: integration.supported_media_types ?? [],
    plugin_config: integration.plugin_config ?? {},
    request_options: integration.request_options,
    profile_policies: integration.profile_policies,
  };
}
export async function getAdminRequestIntegrationV2(
  id: string,
  profileContext?: ProfileRequestContextSnapshot,
): Promise<RequestIntegration> {
  let etag = "";
  const body = await v2("GET /api/v2/admin/request-integrations/{id}", {
    profileContext,
    path: { id },
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return {
    ...body,
    installation_id: body.installation_id == null ? undefined : Number(body.installation_id),
    etag: requireETag(etag),
  };
}
export async function saveAdminRequestIntegrationV2(
  integration: RequestIntegration,
  create = false,
): Promise<RequestIntegration> {
  let etag = "";
  const onResponse = (r: Response) => {
    etag = r.headers.get("ETag") ?? "";
  };
  const body = create
    ? await v2("POST /api/v2/admin/request-integrations", {
        body: integrationBody(integration),
        onResponse,
      })
    : await v2("PUT /api/v2/admin/request-integrations/{id}", {
        path: { id: integration.id },
        headers: { "If-Match": requireETag(integration.etag) },
        body: integrationBody(integration),
        onResponse,
      });
  return {
    ...body,
    installation_id: body.installation_id == null ? undefined : Number(body.installation_id),
    etag: requireETag(etag),
  };
}
export function deleteAdminRequestIntegrationV2(
  integration: Pick<RequestIntegration, "id" | "etag">,
) {
  return v2("DELETE /api/v2/admin/request-integrations/{id}", {
    path: { id: integration.id },
    headers: { "If-Match": requireETag(integration.etag) },
  });
}
export async function listAdminRequestIntegrationsV2(): Promise<RequestIntegration[]> {
  const profileContext = captureProfileRequestContext();
  if (!profileContext) throw new StaleApiRequestContextError();
  const seen = new Set<string>();
  const ids: string[] = [];
  let cursor: string | undefined;
  do {
    if (!isProfileRequestContextCurrent(profileContext)) throw new StaleApiRequestContextError();
    const page = await v2("GET /api/v2/admin/request-integrations", {
      profileContext,
      query: { limit: 50, cursor },
    });
    ids.push(...page.items.map((i) => i.id));
    const next = page.page?.has_more ? page.page.next_cursor : undefined;
    if (!page.page?.has_more) break;
    if (!next || seen.has(next)) throw new Error(t("web.admin.errors.integrationPageIncomplete"));
    seen.add(next);
    cursor = next;
  } while (cursor);
  // Editor state must originate from a canonical per-row read with its validator.
  const rows = await Promise.all(
    [...new Set(ids)].map((id) => getAdminRequestIntegrationV2(id, profileContext)),
  );
  if (!isProfileRequestContextCurrent(profileContext)) throw new StaleApiRequestContextError();
  return rows;
}
/** A queue view: what an admin does next with the requests in it. */
export type AdminRequestQueueView = NonNullable<V2Query<"GET /api/v2/admin/requests">["view"]>;
export type AdminRequestCounts = Schemas["AdminRequestCounts"];
export type AdminRequestEvent = Schemas["AdminRequestEvent"];

export interface AdminRequestQueueFilter {
  view: AdminRequestQueueView;
  /** A title substring, or an exact TMDB ID. */
  q?: string;
  mediaType?: RequestMediaType;
  requestedByUserId?: number;
}

export interface AdminRequestQueuePage {
  items: MediaRequest[];
  /** Where the next page starts; absent on the last page. */
  nextCursor?: string;
}

/** One page of the admin queue, newest request first. */
export async function listAdminRequestQueuePageV2(
  filter: AdminRequestQueueFilter,
  options: { limit?: number; cursor?: string; signal?: AbortSignal } = {},
): Promise<AdminRequestQueuePage> {
  const profileContext = captureProfileRequestContext();
  if (!profileContext) throw new StaleApiRequestContextError();
  const q = filter.q?.trim();
  const page = await v2("GET /api/v2/admin/requests", {
    profileContext,
    signal: options.signal,
    query: {
      view: filter.view === "all" ? undefined : filter.view,
      q: q || undefined,
      media_type: filter.mediaType,
      requested_by_user_id:
        filter.requestedByUserId === undefined ? undefined : String(filter.requestedByUserId),
      limit: options.limit,
      cursor: options.cursor,
    },
  });
  if (!isProfileRequestContextCurrent(profileContext)) throw new StaleApiRequestContextError();
  if (page.page?.has_more && !page.page.next_cursor) {
    throw new Error(t("web.admin.errors.requestPageIncomplete"));
  }
  return {
    items: page.items.map(mediaRequestFromV2),
    nextCursor: page.page?.has_more ? page.page.next_cursor : undefined,
  };
}
export function getAdminRequestCountsV2(fulfillment?: boolean): Promise<AdminRequestCounts> {
  return v2("GET /api/v2/admin/requests/counts", {
    query: { fulfillment: fulfillment || undefined },
  });
}
/** A request's history, newest first. */
export function listAdminRequestEventsV2(id: string): Promise<AdminRequestEvent[]> {
  return v2("GET /api/v2/admin/requests/{id}/events", { path: { id } }).then(
    (result) => result.items,
  );
}
export function cancelAdminRequestV2(id: string, reason?: string) {
  return v2("POST /api/v2/admin/requests/{id}/cancel", { path: { id }, body: { reason } }).then(
    mediaRequestFromV2,
  );
}
export function closeAdminQueuedRequestV2(id: string, target?: RequestTarget) {
  return v2("POST /api/v2/admin/requests/{id}/close", {
    path: { id },
    body: target
      ? { confirm: true, scope: "copy", target_id: String(target.id), attempt: target.attempt ?? 0 }
      : { confirm: true, scope: "request" },
  }).then(mediaRequestFromV2);
}
export function listAdminRequestOptionsV2(
  id: string,
  signal: AbortSignal,
): Promise<RequestOptionOffer> {
  return v2("GET /api/v2/admin/requests/{id}/options", { path: { id }, signal });
}
export function approveAdminRequestV2(id: string, chosen?: RequestOptionsToSend) {
  return v2("POST /api/v2/admin/requests/{id}/approve", { path: { id }, body: chosen ?? {} }).then(
    mediaRequestFromV2,
  );
}
export function retryAdminRequestV2(id: string) {
  return v2("POST /api/v2/admin/requests/{id}/retry", { path: { id }, body: {} }).then(
    mediaRequestFromV2,
  );
}
export function declineAdminRequestV2(id: string, reason?: string) {
  return v2("POST /api/v2/admin/requests/{id}/decline", { path: { id }, body: { reason } }).then(
    mediaRequestFromV2,
  );
}
export async function getAdminRequestRouteV2(
  id: string,
  profileContext?: ProfileRequestContextSnapshot,
): Promise<RequestRoute> {
  let etag = "";
  const body = await v2("GET /api/v2/admin/request-routes/{id}", {
    profileContext,
    path: { id },
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...body, etag: requireETag(etag) };
}
/**
 * Every route, in evaluation order per media type, each from its own read so
 * an editor always starts from a row and the validator that read returned.
 */
export async function listAdminRequestRoutesV2(): Promise<RequestRoute[]> {
  const profileContext = captureProfileRequestContext();
  if (!profileContext) throw new StaleApiRequestContextError();
  const list = await v2("GET /api/v2/admin/request-routes", { profileContext });
  const rows = await Promise.all(
    list.items.map((route) => getAdminRequestRouteV2(route.id, profileContext)),
  );
  if (!isProfileRequestContextCurrent(profileContext)) throw new StaleApiRequestContextError();
  return rows;
}
export async function createAdminRequestRouteV2(body: RequestRouteBody): Promise<RequestRoute> {
  let etag = "";
  const saved = await v2("POST /api/v2/admin/request-routes", {
    body,
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...saved, etag: requireETag(etag) };
}
export async function updateAdminRequestRouteV2(
  route: Pick<RequestRoute, "id" | "etag">,
  body: RequestRouteBody,
): Promise<RequestRoute> {
  let etag = "";
  const saved = await v2("PUT /api/v2/admin/request-routes/{id}", {
    path: { id: route.id },
    headers: { "If-Match": requireETag(route.etag) },
    body,
    onResponse: (r) => {
      etag = r.headers.get("ETag") ?? "";
    },
  });
  return { ...saved, etag: requireETag(etag) };
}
export function deleteAdminRequestRouteV2(route: Pick<RequestRoute, "id" | "etag">) {
  return v2("DELETE /api/v2/admin/request-routes/{id}", {
    path: { id: route.id },
    headers: { "If-Match": requireETag(route.etag) },
  });
}
/** Sets the order of a media type's rules; `ids` lists every rule, fallback excluded. */
export function reorderAdminRequestRoutesV2(mediaType: RequestRouteMediaType, ids: string[]) {
  return v2("POST /api/v2/admin/request-routes/order", {
    body: { media_type: mediaType, ids },
  }).then((result) => result.items);
}
/**
 * Where each quality tier of a request for the title would go now. With a
 * requester, rules that match on the account apply as they would to that
 * account's request; without one they are skipped.
 */
export function previewAdminRequestRouteV2(
  mediaType: RequestRouteMediaType,
  tmdbId: number,
  requesterUserId?: number,
): Promise<RequestRoutePreview> {
  return v2("POST /api/v2/admin/request-routes/preview", {
    body: {
      media_type: mediaType,
      tmdb_id: tmdbId,
      requester_user_id: requesterUserId === undefined ? undefined : String(requesterUserId),
    },
  });
}
/**
 * Titles to try the routing rules on, from TMDB. Admin-only, and answers
 * whether or not requests are turned on.
 */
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
export type RequestIntegrationDescription = Schemas["IntegrationDescription"];

export function describeRequestIntegrationV2(
  id: string,
  body: Partial<LoadRequestIntegrationOptionsRequest> = {},
  mediaType?: RequestRouteMediaType,
) {
  return v2("POST /api/v2/admin/request-integrations/{id}/describe", {
    ...integrationProbe(id, body),
    query: { media_type: mediaType },
  });
}
export function loadAdminRequestIntegrationOptionsV2(
  id: string,
  body: LoadRequestIntegrationOptionsRequest,
) {
  return v2(
    "POST /api/v2/admin/request-integrations/{id}/options",
    integrationProbe(id, body),
  ).then((result) => result.options);
}

function integrationProbe(id: string, body: Partial<LoadRequestIntegrationOptionsRequest>) {
  return {
    path: { id },
    body: {
      base_url: body.base_url,
      api_key_ref: body.api_key_ref,
      capability_id: body.capability_id,
      installation_id: body.installation_id == null ? undefined : String(body.installation_id),
      plugin_config: body.plugin_config,
    },
  };
}

export function recheckAdminOrderV2(id: string, targetId: number) {
  return v2("POST /api/v2/admin/requests/{id}/targets/{target_id}/recheck", {
    path: { id, target_id: String(targetId) },
  });
}

export function confirmAdminOrderRejectionV2(id: string, targetId: number, attempt: number) {
  return v2("POST /api/v2/admin/requests/{id}/targets/{target_id}/confirm-rejection", {
    path: { id, target_id: String(targetId) },
    body: { attempt, confirm_not_accepted: true },
  });
}
