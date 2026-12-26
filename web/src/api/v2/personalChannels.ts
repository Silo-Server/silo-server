import {
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
  StaleApiRequestContextError,
} from "@/api/client";
import { API_READ_TIMEOUT_MS } from "@/api/requestDeadline";
import { requiredETag, withETag } from "./etag";
import type { components } from "./schema";
import { v2 } from "./request";

export type PersonalChannel = components["schemas"]["PersonalChannel"];

export async function fetchPersonalChannel(
  id: string,
  signal?: AbortSignal,
): Promise<{ channel: PersonalChannel; etag: string }> {
  const { body, etag } = await withETag("GET /api/v2/tv/personal-channels/{id}", {
    path: { id },
    signal,
  });
  return { channel: body, etag };
}

export function listPersonalChannels(cursor?: string, signal?: AbortSignal) {
  return v2("GET /api/v2/tv/personal-channels", { query: { limit: 50, cursor }, signal });
}

/** Recheck the intent's captured authority when a queued mutation actually starts. */
export function deletePersonalChannel(
  profileContext: ProfileRequestContextSnapshot | null,
  id: string,
  etag: string,
) {
  if (!profileContext || !isCapturedProfileAuthorityActive(profileContext))
    throw new StaleApiRequestContextError();
  return v2("DELETE /api/v2/tv/personal-channels/{id}", {
    path: { id },
    profileContext,
    timeoutMs: API_READ_TIMEOUT_MS,
    headers: { "If-Match": requiredETag(etag) },
    retryAuthentication: false,
  });
}

export type VisibilityChange =
  | { channelId: string; hidden: boolean; undo?: string }
  | { show: boolean };

export async function setChannelVisibility(
  profileContext: ProfileRequestContextSnapshot,
  change: VisibilityChange,
): Promise<string | undefined> {
  if (!isCapturedProfileAuthorityActive(profileContext)) throw new StaleApiRequestContextError();
  if ("show" in change) {
    await v2("PUT /api/v2/tv/server-channels", {
      profileContext,
      timeoutMs: API_READ_TIMEOUT_MS,
      body: { show: change.show },
      headers: { "If-Match": change.show ? '"hidden"' : '"shown"' },
    });
    return;
  }
  const path = { channel_id: change.channelId };
  if (!change.hidden) {
    await v2("DELETE /api/v2/tv/hidden-channels/{channel_id}", {
      profileContext,
      timeoutMs: API_READ_TIMEOUT_MS,
      path,
      headers: { "If-Match": change.undo ?? '"hidden"' },
    });
    return;
  }
  // A show followed by a fresh hide has the same state, but a different mark.
  // Without the exact strong validator, offer recovery through Manage only.
  let mark: string | undefined;
  await v2("PUT /api/v2/tv/hidden-channels/{channel_id}", {
    profileContext,
    timeoutMs: API_READ_TIMEOUT_MS,
    path,
    headers: { "If-Match": '"shown"' },
    onResponse: (response) => {
      const tag = response.headers.get("ETag");
      if (tag && /^"[^"]+"$/.test(tag) && tag !== '"hidden"' && tag !== '"shown"') mark = tag;
    },
  });
  return mark;
}
