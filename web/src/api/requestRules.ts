import type { RequestRouteConditions } from "@/api/v2/adminRequests";
import { withETag } from "@/api/v2/etag";
import { v2 } from "@/api/v2/request";
import type { components } from "@/api/v2/schema";
import type { RequestFormValues } from "@/lib/requestForm";

// An administrator's rules for the request plugin that runs. Silo keeps them
// and matches them; what a rule sets is the plugin's own, by the fields of its
// form.

/** The plugin may ask its own servers before it answers, so this outlasts a plain read. */
const PLUGIN_TIMEOUT_MS = 60_000;

type Schemas = components["schemas"];

export type RequestRuleList = Schemas["AdminRequestRuleList"];
export type RequestRuleMediaType = Schemas["AdminRequestRuleMediaType"];
export type RequestRuleListing = Schemas["AdminRequestRuleListing"];
export type RequestRuleForm = Schemas["AdminRequestRuleForm"];
export type RequestRulePreview = Schemas["AdminRequestRulePreview"];
/** A rule as it is edited, with the validator its save needs. */
export type RequestRule = Schemas["AdminRequestRule"] & { etag: string };

export interface RequestRuleBody {
  name: string;
  enabled: boolean;
  conditions: RequestRouteConditions;
  values: Record<string, unknown>;
}

export function listRequestRules(): Promise<RequestRuleList> {
  return v2("GET /api/v2/admin/request-system/rules");
}

export async function getRequestRule(id: string): Promise<RequestRule> {
  const { body, etag } = await withETag("GET /api/v2/admin/request-system/rules/{id}", {
    path: { id },
  });
  return { ...body, etag };
}

export function createRequestRule(mediaType: string, body: RequestRuleBody) {
  return v2("POST /api/v2/admin/request-system/rules", {
    body: { media_type: mediaType, ...body },
  });
}

export function updateRequestRule(
  rule: Pick<RequestRule, "id" | "etag">,
  { name, enabled, conditions, values }: RequestRuleBody,
) {
  return v2("PUT /api/v2/admin/request-system/rules/{id}", {
    path: { id: rule.id },
    headers: { "If-Match": rule.etag },
    body: { name, enabled, conditions, values },
  });
}

export function deleteRequestRule(rule: Pick<RequestRule, "id" | "etag">) {
  return v2("DELETE /api/v2/admin/request-system/rules/{id}", {
    path: { id: rule.id },
    headers: { "If-Match": rule.etag },
  });
}

/** Sets the order of a media type's rules; `ids` lists every one. */
export function reorderRequestRules(mediaType: string, ids: string[]) {
  return v2("POST /api/v2/admin/request-system/rules/order", {
    body: { media_type: mediaType, ids },
  });
}

/** What a rule can set, given the values so far. */
export function getRequestRuleForm(
  mediaType: string,
  values: RequestFormValues,
  signal?: AbortSignal,
): Promise<RequestRuleForm> {
  return v2("POST /api/v2/admin/request-system/rules/form", {
    body: { media_type: mediaType, values },
    timeoutMs: PLUGIN_TIMEOUT_MS,
    signal,
  });
}

/** What the saved rules make of a title. Without a requester, rules for certain accounts don't match. */
export function previewRequestRules(
  mediaType: string,
  tmdbId: number,
  requesterUserId?: number,
): Promise<RequestRulePreview> {
  return v2("POST /api/v2/admin/request-system/rules/preview", {
    body: {
      media_type: mediaType,
      tmdb_id: tmdbId,
      requester_user_id: requesterUserId === undefined ? undefined : String(requesterUserId),
    },
    timeoutMs: PLUGIN_TIMEOUT_MS,
  });
}
