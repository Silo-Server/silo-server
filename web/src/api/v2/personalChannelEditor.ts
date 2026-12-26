import {
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { API_READ_TIMEOUT_MS } from "@/api/requestDeadline";

import { requiredETag } from "./etag";
import { v2, type V2Body, type V2Query, type V2Result } from "./request";

export type PersonalCreate = V2Body<"POST /api/v2/tv/personal-channels">;
export type PersonalRule = PersonalCreate["schedule_rule"];
export type PersonalOption = V2Result<"GET /api/v2/tv/personal-channels/options">["items"][number];
export type OptionQuery = V2Query<"GET /api/v2/tv/personal-channels/options">;
export type PersonalPreview = V2Result<"POST /api/v2/tv/personal-channels/preview">;
export type PersonalEdit = { id: string; etag: string };

// Keep the same profile through a paged lookup, a delayed preview or a retry.
// A lost write response is recoverable by request_id (create) or If-Match (edit).
function request(profileContext: ProfileRequestContextSnapshot, signal?: AbortSignal) {
  if (!isCapturedProfileAuthorityActive(profileContext)) throw new StaleApiRequestContextError();
  return { profileContext, signal, timeoutMs: API_READ_TIMEOUT_MS };
}

export function personalOptions(
  profile: ProfileRequestContextSnapshot,
  query: OptionQuery,
  signal: AbortSignal,
) {
  return v2("GET /api/v2/tv/personal-channels/options", { ...request(profile, signal), query });
}

/** Only for finite lists the controls show in full, such as a show's seasons. */
export async function allPersonalOptions(
  profile: ProfileRequestContextSnapshot,
  query: OptionQuery,
  signal: AbortSignal,
) {
  const items: PersonalOption[] = [];
  let cursor: string | undefined;
  do {
    const page = await personalOptions(profile, { ...query, limit: 100, cursor }, signal);
    items.push(...page.items);
    cursor = page.page?.next_cursor ?? undefined;
  } while (cursor);
  return items;
}

export function previewPersonalChannel(
  profile: ProfileRequestContextSnapshot,
  draft: PersonalCreate,
  edit: PersonalEdit | undefined,
  signal: AbortSignal,
) {
  const { name, schedule_rule } = draft;
  return v2("POST /api/v2/tv/personal-channels/preview", {
    ...request(profile, signal),
    ...(edit ? { headers: { "If-Match": requiredETag(edit.etag) } } : {}),
    body: edit ? { channel_id: edit.id, name, schedule_rule } : draft,
  });
}

export function savePersonalChannel(
  profile: ProfileRequestContextSnapshot,
  draft: PersonalCreate,
  edit?: PersonalEdit,
) {
  if (!edit) return v2("POST /api/v2/tv/personal-channels", { ...request(profile), body: draft });
  return v2("PUT /api/v2/tv/personal-channels/{id}", {
    ...request(profile),
    path: { id: edit.id },
    headers: { "If-Match": requiredETag(edit.etag) },
    body: { name: draft.name, schedule_rule: draft.schedule_rule },
  });
}

export function bulkPersonalChannels(
  profile: ProfileRequestContextSnapshot,
  items: PersonalCreate[],
  dryRun: boolean,
  signal?: AbortSignal,
) {
  return v2("POST /api/v2/tv/personal-channels/bulk-create", {
    ...request(profile, signal),
    body: { dry_run: dryRun, items },
  });
}
