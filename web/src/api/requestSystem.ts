import { API_READ_TIMEOUT_MS } from "@/api/requestDeadline";
import { v2, type V2Body, type V2Query } from "@/api/v2/request";
import type { components } from "@/api/v2/schema";

// Requests run by a plugin. Everything a plugin says (labels, forms, actions)
// passes through as data: nothing here, or in the screens that use it, may
// depend on which plugin it is.

type Schemas = components["schemas"];

export type RequestSystemStatus = Schemas["RequestSystemStatus"];
export type RequestSystemTitle = Schemas["RequestSystemTitle"];
export type RequestSystemRecord = Schemas["RequestSystemRecord"];
export type RequestSystemPart = Schemas["RequestSystemPart"];
export type RequestSystemAction = Schemas["RequestSystemAction"];
export type RequestSystemForm = Schemas["RequestSystemForm"];
export type RequestSystemField = Schemas["RequestSystemField"];
export type RequestSystemActionResult = Schemas["RequestSystemActionResult"];
export type RequestSystemActionBody = V2Body<"POST /api/v2/request-system/actions">;
export type RequestSystemView = NonNullable<V2Query<"GET /api/v2/request-system/requests">["view"]>;

/** The newest form vocabulary these screens draw. */
export const REQUEST_FORM_VOCABULARY = 1;

/** Titles one queryRequestSystemTitles call takes. */
export const REQUEST_TITLES_PER_CALL = 100;

export interface RequestTitleRef {
  media_type: "movie" | "series";
  tmdb_id: number;
}

export function getRequestSystemStatus(signal?: AbortSignal): Promise<RequestSystemStatus> {
  return v2("GET /api/v2/request-system/status", { signal });
}

/** The requests of up to REQUEST_TITLES_PER_CALL titles, in the order given. */
export function queryRequestSystemTitles(titles: RequestTitleRef[]): Promise<RequestSystemTitle[]> {
  return v2("POST /api/v2/request-system/titles", {
    body: { titles },
    // A read, though sent as a POST: it waits no longer than a GET does.
    timeoutMs: API_READ_TIMEOUT_MS,
  }).then((page) => page.items);
}

export interface RequestSystemRecordPage {
  items: RequestSystemRecord[];
  nextCursor?: string;
}

export function listRequestSystemRecords(
  view: RequestSystemView,
  options: { cursor?: string; limit: number; signal?: AbortSignal },
): Promise<RequestSystemRecordPage> {
  return v2("GET /api/v2/request-system/requests", {
    query: { view, limit: options.limit, cursor: options.cursor },
    signal: options.signal,
  }).then((page) => ({
    items: page.items,
    nextCursor: page.page?.has_more ? page.page.next_cursor || undefined : undefined,
  }));
}

/**
 * How long a submitted action may take. The server gives the plugin less, so
 * past this the answer is lost, and sending the same action again finds out.
 */
const ACTION_TIMEOUT_MS = 60_000;

export function performRequestAction(
  body: RequestSystemActionBody,
  signal?: AbortSignal,
): Promise<RequestSystemActionResult> {
  return v2("POST /api/v2/request-system/actions", {
    body: { ...body, vocabulary: REQUEST_FORM_VOCABULARY },
    timeoutMs: body.preview ? API_READ_TIMEOUT_MS : ACTION_TIMEOUT_MS,
    signal,
  });
}
