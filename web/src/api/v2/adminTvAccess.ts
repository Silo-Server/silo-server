/**
 * Live TV access: the access mode, the allowances of access groups, accounts
 * and profiles, who can watch a source or a collection, and why a profile does
 * or does not see a channel.
 */
import { requireAdminAuthority, type AdminAuthority } from "./adminAuthority";
import { captureAdminTvAuthority, type AdminTvSettings, type Guarded } from "./adminTv";
import { requiredETag, withETag } from "./etag";
import { v2 } from "./request";
import type { components } from "./schema";

type Schemas = components["schemas"];

export type AdminTvSettingsPatch = Schemas["AdminTVSettingsPatch"];
export type AdminTvAccessTarget = Schemas["AdminTVAccessTarget"];
export type AdminTvAccessTargetKind = AdminTvAccessTarget["kind"];
export type AdminTvAccessAllowances = Schemas["AdminTVAccessAllowances"];
export type AdminTvAccessSubject = Schemas["AdminTVAccessSubject"];
export type AdminTvAccessReach = Schemas["AdminTVAccessReach"];
export type AdminTvAccessExplanation = Schemas["AdminTVAccessExplanation"];
export type AdminTvAccessRule = Schemas["AdminTVAccessRule"];
export type AdminTvAccessGrantRef = Schemas["AdminTVAccessGrantRef"];

/** A subject whose allowances are read and written: an access group, an account or a profile. */
export type AccessSubjectRef =
  | { kind: "group"; groupId: string }
  | { kind: "user"; userId: string }
  | { kind: "profile"; userId: string; profileId: string };

/** The most allowances one subject holds. */
export const TV_ACCESS_MAX_ALLOWANCES = 200;

/** A stable text for a target: two targets are the same allowance when their keys are. */
export function accessTargetKey(target: AdminTvAccessTarget): string {
  return [target.kind, target.source_id ?? "", target.group ?? "", target.collection_id ?? ""].join(
    "\u0000",
  );
}

/** A stable text for a subject, for React keys and query keys. */
export function accessSubjectKey(subject: AccessSubjectRef): string {
  switch (subject.kind) {
    case "group":
      return `group/${subject.groupId}`;
    case "user":
      return `user/${subject.userId}`;
    case "profile":
      return `profile/${subject.userId}/${subject.profileId}`;
  }
}

/** The subject a read answered with, as a reference for the next write. */
export function accessSubjectRefOf(subject: AdminTvAccessSubject): AccessSubjectRef {
  if (subject.kind === "group") return { kind: "group", groupId: subject.group_id ?? "" };
  if (subject.kind === "user") return { kind: "user", userId: subject.user_id ?? "" };
  return { kind: "profile", userId: subject.user_id ?? "", profileId: subject.profile_id ?? "" };
}

async function readAccess(subject: AccessSubjectRef, profileContext: AdminAuthority) {
  switch (subject.kind) {
    case "group":
      return withETag("GET /api/v2/admin/tv/access/groups/{group_id}", {
        path: { group_id: subject.groupId },
        profileContext,
      });
    case "user":
      return withETag("GET /api/v2/admin/tv/access/users/{user_id}", {
        path: { user_id: subject.userId },
        profileContext,
      });
    case "profile":
      return withETag("GET /api/v2/admin/tv/access/users/{user_id}/profiles/{profile_id}", {
        path: { user_id: subject.userId, profile_id: subject.profileId },
        profileContext,
      });
  }
}

async function writeAccess(
  subject: AccessSubjectRef,
  targets: AdminTvAccessTarget[],
  etag: string,
  profileContext: AdminAuthority,
) {
  const write = {
    body: { allowances: targets },
    headers: { "If-Match": requiredETag(etag) },
    profileContext,
    retryAuthentication: false,
  };
  switch (subject.kind) {
    case "group":
      return withETag("PUT /api/v2/admin/tv/access/groups/{group_id}", {
        ...write,
        path: { group_id: subject.groupId },
      });
    case "user":
      return withETag("PUT /api/v2/admin/tv/access/users/{user_id}", {
        ...write,
        path: { user_id: subject.userId },
      });
    case "profile":
      return withETag("PUT /api/v2/admin/tv/access/users/{user_id}/profiles/{profile_id}", {
        ...write,
        path: { user_id: subject.userId, profile_id: subject.profileId },
      });
  }
}

export async function getAdminTvAccess(
  subject: AccessSubjectRef,
  profileContext = captureAdminTvAuthority(),
): Promise<Guarded<AdminTvAccessAllowances>> {
  requireAdminAuthority(profileContext);
  const { body, etag } = await readAccess(subject, profileContext);
  requireAdminAuthority(profileContext);
  return { value: body, etag, profileContext };
}

/** Replaces the subject's whole set of allowances, guarded by the validator its read handed back. */
export async function replaceAdminTvAccess(
  editor: Guarded<AdminTvAccessAllowances>,
  targets: AdminTvAccessTarget[],
): Promise<Guarded<AdminTvAccessAllowances>> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const subject = accessSubjectRefOf(editor.value.subject);
  const { body, etag } = await writeAccess(subject, targets, editor.etag, profileContext);
  requireAdminAuthority(profileContext);
  return { value: body, etag, profileContext };
}

/** Who can watch a live source or a collection, one page at a time. */
export async function getAdminTvAccessReach(
  target: { sourceId: string } | { collectionId: string },
  options: { cursor?: string; limit?: number } = {},
  profileContext: AdminAuthority = captureAdminTvAuthority(),
): Promise<AdminTvAccessReach> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/access/reach", {
    query: {
      source_id: "sourceId" in target ? target.sourceId : undefined,
      collection_id: "collectionId" in target ? target.collectionId : undefined,
      cursor: options.cursor,
      limit: options.limit ?? 50,
    },
    profileContext,
  });
  requireAdminAuthority(profileContext);
  return body;
}

/** Why a profile does or does not see Live TV, and with a channel, that channel. */
export async function explainAdminTvAccess(
  userId: string,
  profileId: string,
  channelId: string | undefined,
  profileContext: AdminAuthority = captureAdminTvAuthority(),
  signal?: AbortSignal,
): Promise<AdminTvAccessExplanation> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/access/explain", {
    query: { user_id: userId, profile_id: profileId, channel_id: channelId || undefined },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  return body;
}

/** Saves only the edited settings under their original validator. */
export async function patchAdminTvSettings(
  settings: Guarded<AdminTvSettings>,
  patch: AdminTvSettingsPatch,
): Promise<Guarded<AdminTvSettings>> {
  const { profileContext } = settings;
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag("PATCH /api/v2/admin/tv/settings", {
    body: patch,
    headers: { "If-Match": requiredETag(settings.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return { value: body, etag, profileContext };
}
