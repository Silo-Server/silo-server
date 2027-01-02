/**
 * Live access settings: which live channels an access group, a user or a kids or
 * limited profile has, and who has a channel and why.
 */
import { requireAdminAuthority, type AdminAuthority } from "./adminAuthority";
import { captureAdminTvAuthority, type Guarded } from "./adminTv";
import type { AccessSubjectRef } from "./adminTvAccess";
import { requiredETag, withETag } from "./etag";
import {
  LIVE_ACCESS_REVIEW_HEADER,
  liveAccessReviewOf,
  type LiveAccessReview,
} from "./liveAccessReview";
import { v2, V2ProblemError, type V2Query } from "./request";
import type { components } from "./schema";

type Schemas = components["schemas"];

export type LiveAccessSetting = Schemas["AdminTVLiveAccessSetting"];
export type LiveAccessSettingBody = Schemas["AdminTVLiveAccessSettingBody"];
export type LiveAccessTarget = Schemas["LiveAccessTarget"];
export type LiveAccessMode = LiveAccessSetting["mode"];
export type LiveAccessDraft = Schemas["AdminTVLiveAccessDraft"];
export type LiveAccessDraftCollection = Schemas["AdminTVLiveAccessDraftCollection"];
export type LiveAccessProfileChannel = Schemas["AdminTVLiveAccessProfileChannel"];
export type LiveAccessProfileSummary = Schemas["AdminTVLiveAccessProfileSummary"];
export type LiveAccessGroupSummary = Schemas["AdminTVLiveAccessGroupSummary"];

/** The most targets one save may have, unless the setting has more already. */
export const LIVE_ACCESS_MAX_TARGETS = 200;

/** A stable text for a target: two targets are the same when their keys are. */
export function liveAccessTargetKey(target: LiveAccessTarget): string {
  return [
    target.kind,
    target.source_id ?? "",
    target.group ?? "",
    target.collection_id ?? "",
    target.channel_id ?? "",
  ].join("\u0000");
}

/** Runs an admin request, and discards its answer if the admin has signed out or switched since. */
async function asAdmin<T>(context: AdminAuthority, request: () => Promise<T>): Promise<T> {
  requireAdminAuthority(context);
  const answer = await request();
  requireAdminAuthority(context);
  return answer;
}

/** Whether live access settings decide on this server. */
export function getLiveAccessActive(context: AdminAuthority = captureAdminTvAuthority()) {
  return asAdmin(context, async () => {
    const body = await v2("GET /api/v2/admin/tv/live-access", { profileContext: context });
    return body.active;
  });
}

export function getLiveAccessSetting(
  subject: AccessSubjectRef,
  context: AdminAuthority = captureAdminTvAuthority(),
): Promise<Guarded<LiveAccessSetting>> {
  return asAdmin(context, async () => {
    const { body, etag } = await readSetting(subject, context);
    return { value: body, etag, profileContext: context };
  });
}

function readSetting(subject: AccessSubjectRef, profileContext: AdminAuthority) {
  switch (subject.kind) {
    case "group":
      return withETag("GET /api/v2/admin/tv/live-access/groups/{group_id}", {
        path: { group_id: subject.groupId },
        profileContext,
      });
    case "user":
      return withETag("GET /api/v2/admin/tv/live-access/users/{user_id}", {
        path: { user_id: subject.userId },
        profileContext,
      });
    case "profile":
      return withETag("GET /api/v2/admin/tv/live-access/users/{user_id}/profiles/{profile_id}", {
        path: { user_id: subject.userId, profile_id: subject.profileId },
        profileContext,
      });
  }
}

function writeSetting(
  subject: AccessSubjectRef,
  setting: Guarded<LiveAccessSetting>,
  body: LiveAccessSettingBody,
  review: string,
) {
  const write = {
    body,
    headers: { "If-Match": requiredETag(setting.etag), [LIVE_ACCESS_REVIEW_HEADER]: review },
    profileContext: setting.profileContext,
    retryAuthentication: false,
  };
  switch (subject.kind) {
    case "group":
      return withETag("PUT /api/v2/admin/tv/live-access/groups/{group_id}", {
        ...write,
        path: { group_id: subject.groupId },
      });
    case "user":
      return withETag("PUT /api/v2/admin/tv/live-access/users/{user_id}", {
        ...write,
        path: { user_id: subject.userId },
      });
    case "profile":
      return withETag("PUT /api/v2/admin/tv/live-access/users/{user_id}/profiles/{profile_id}", {
        ...write,
        path: { user_id: subject.userId, profile_id: subject.profileId },
      });
  }
}

/** The review of an error that refused a save for want of one. */
export function reviewOfError(error: unknown): LiveAccessReview | null {
  return error instanceof V2ProblemError
    ? liveAccessReviewOf(error.problemType, error.problem)
    : null;
}

/** What saving would change. Nothing is saved. */
export async function previewLiveAccessSetting(
  subject: AccessSubjectRef,
  setting: Guarded<LiveAccessSetting>,
  body: LiveAccessSettingBody,
): Promise<LiveAccessReview> {
  requireAdminAuthority(setting.profileContext);
  try {
    await writeSetting(subject, setting, body, "preview");
  } catch (error) {
    const review = reviewOfError(error);
    if (review) return review;
    throw error;
  }
  throw new Error("The server saved a preview.");
}

/** Saves what `review` says. A refusal with another review throws it (`reviewOfError`). */
export function saveLiveAccessSetting(
  subject: AccessSubjectRef,
  setting: Guarded<LiveAccessSetting>,
  body: LiveAccessSettingBody,
  review: LiveAccessReview,
) {
  return asAdmin(setting.profileContext, () => writeSetting(subject, setting, body, review.token));
}

/** What a setting would give, while it is made. */
export function draftLiveAccess(
  body: Schemas["AdminTVLiveAccessDraftBody"],
  context: AdminAuthority,
  signal?: AbortSignal,
): Promise<LiveAccessDraft> {
  return asAdmin(context, () =>
    v2("POST /api/v2/admin/tv/live-access/draft", { body, profileContext: context, signal }),
  );
}

export function listLiveAccessGroups(context: AdminAuthority) {
  return asAdmin(context, async () => {
    const body = await v2("GET /api/v2/admin/tv/live-access/groups", { profileContext: context });
    return body.items;
  });
}

export function listLiveAccessProfiles(userId: string, context: AdminAuthority) {
  return asAdmin(context, async () => {
    const body = await v2("GET /api/v2/admin/tv/live-access/users/{user_id}/profiles", {
      path: { user_id: userId },
      profileContext: context,
    });
    return body.items;
  });
}

const PROFILE_CHANNELS =
  "GET /api/v2/admin/tv/live-access/users/{user_id}/profiles/{profile_id}/channels";

/** A page of every channel, each with whether the profile can watch it and why. */
export function listLiveAccessProfileChannels(
  profile: { userId: string; profileId: string },
  query: V2Query<typeof PROFILE_CHANNELS>,
  context: AdminAuthority,
  signal?: AbortSignal,
) {
  return asAdmin(context, () =>
    v2(PROFILE_CHANNELS, {
      path: { user_id: profile.userId, profile_id: profile.profileId },
      query,
      profileContext: context,
      signal,
    }),
  );
}
