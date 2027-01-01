import {
  LIVE_ACCESS_REVIEW_HEADER,
  liveAccessReviewOf,
  type LiveAccessReview,
} from "./liveAccessReview";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import type {
  AdminPolicyDefaultLayer,
  AdminPolicyDefaults,
  AdminUser,
  CreateUserRequest,
  UpdateUserRequest,
} from "@/api/types";
import { v2, V2ProblemError, type V2Body, type V2Result } from "./request";
import { sessionFromTokenPair } from "./account";
import {
  captureAdminAuthority,
  adminAuthorityScope,
  requireAdminAuthority,
} from "./adminAuthority";
import { t } from "@/i18n";
export type AdminUserEditor = {
  user: AdminUser;
  etag: string;
  profileContext: ProfileRequestContextSnapshot;
};
export const captureAdminUserAuthority = captureAdminAuthority;
export const adminUserScope = adminAuthorityScope;
export const requireAdminUserAuthority = requireAdminAuthority;
function numericID(value: string) {
  const id = Number(value);
  if (!Number.isSafeInteger(id) || id <= 0) throw new Error("Unsupported user ID.");
  return id;
}
/** Whether a response validator can guard an If-Match write. */
export function isStrongTag(value: string | null): value is string {
  return Boolean(value && /^"[\x21\x23-\x7e\x80-\xff]*"$/.test(value));
}
function strongTag(value: string | null) {
  if (!isStrongTag(value)) throw new Error(t("web.admin.errors.userReloadBeforeSaving"));
  return value;
}
type AdminUserV2 = V2Result<"GET /api/v2/admin/users">["items"][number];

/** Projects canonical and list rows onto the numeric shape used by existing
 * admin pages and account pickers. IDs that cannot be represented exactly fail
 * before they can be used to address another account. */
export function adminUserFromV2(user: AdminUserV2): AdminUser {
  return {
    id: numericID(user.id),
    username: user.username,
    email: user.email,
    role: user.role,
    permissions: user.permissions,
    enabled: user.enabled,
    library_ids: user.library_ids === null ? null : user.library_ids.map(numericID),
    access_group_id: user.access_group_id === null ? null : numericID(user.access_group_id),
    max_playback_quality: user.max_playback_quality,
    max_streams: user.max_streams,
    reserved_live_streams: user.reserved_live_streams ?? 0,
    conditional_live_streams: user.conditional_live_streams ?? null,
    live_stream_priority: user.live_stream_priority ?? 50,
    max_transcodes: user.max_transcodes,
    max_remote_stream_bitrate_kbps: user.max_remote_stream_bitrate_kbps,
    max_local_stream_bitrate_kbps: user.max_local_stream_bitrate_kbps,
    transcode_allowed: user.transcode_allowed,
    audio_transcode_allowed: user.audio_transcode_allowed,
    max_profiles: user.max_profiles,
    download_allowed: user.download_allowed,
    download_transcode_allowed: user.download_transcode_allowed,
    requests_allowed: user.requests_allowed,
    password_login: user.password_login,
    password_change_required: user.password_change_required,
    is_owner: user.is_owner,
    break_glass: user.break_glass,
    local_password_allowed: user.local_password_allowed,
    effective_policy: {
      library_ids:
        user.effective_policy.library_ids === null
          ? null
          : user.effective_policy.library_ids.map(numericID),
      max_playback_quality: user.effective_policy.max_playback_quality,
      max_streams: user.effective_policy.max_streams,
      conditional_live_streams: user.effective_policy.conditional_live_streams ?? -1,
      max_transcodes: user.effective_policy.max_transcodes,
      max_remote_stream_bitrate_kbps: user.effective_policy.max_remote_stream_bitrate_kbps,
      max_local_stream_bitrate_kbps: user.effective_policy.max_local_stream_bitrate_kbps,
      max_profiles: user.effective_policy.max_profiles,
      transcode_allowed: user.effective_policy.transcode_allowed,
      audio_transcode_allowed: user.effective_policy.audio_transcode_allowed,
      download_allowed: user.effective_policy.download_allowed,
      download_transcode_allowed: user.effective_policy.download_transcode_allowed,
      requests_allowed: user.effective_policy.requests_allowed,
      permissions: user.effective_policy.permissions,
    },
    created_at: user.created_at,
    updated_at: user.updated_at,
    ...(user.last_active_at === null ? {} : { last_active_at: user.last_active_at }),
  };
}

// Existing admin account pickers require a complete array. Keep one authority
// for the bounded page walk and reject incomplete traversals instead of caching a subset.
export async function listAdminUsers(
  profileContext = captureAdminUserAuthority(),
  signal?: AbortSignal,
): Promise<AdminUser[]> {
  const users: AdminUser[] = [];
  const seen = new Set<string>();
  let cursor: string | undefined;
  do {
    requireAdminUserAuthority(profileContext);
    const body = await v2("GET /api/v2/admin/users", {
      query: { limit: 200, cursor },
      profileContext,
      signal,
    });
    requireAdminUserAuthority(profileContext);
    if (!Array.isArray(body.items) || !body.page || typeof body.page.has_more !== "boolean")
      throw new Error(t("web.admin.errors.userPaginationInvalid"));
    users.push(...body.items.map(adminUserFromV2));
    if (!body.page.has_more) {
      if (body.page.next_cursor) throw new Error(t("web.admin.errors.userPaginationInvalid"));
      return users;
    }
    const next = body.page.next_cursor;
    if (typeof next !== "string" || !next || seen.has(next))
      throw new Error(t("web.admin.errors.userPaginationInvalid"));
    seen.add(next);
    cursor = next;
  } while (cursor !== undefined);
  return users;
}
export async function getAdminUser(
  id: number,
  profileContext = captureAdminUserAuthority(),
): Promise<AdminUserEditor> {
  const snapshot = await getAdminUserSnapshot(id, profileContext);
  return { ...snapshot, etag: strongTag(snapshot.etag) };
}

/** Reading an account remains possible when a proxy omits its validator.
 * Guarded edits still require the server's strong ETag. */
export async function getAdminUserSnapshot(
  id: number,
  profileContext = captureAdminUserAuthority(),
): Promise<AdminUserEditor> {
  requireAdminUserAuthority(profileContext);
  let etag: string | null = null;
  const user = await v2("GET /api/v2/admin/users/{id}", {
    path: { id: String(id) },
    profileContext,
    onResponse: (response) => {
      etag = response.headers.get("ETag");
    },
  });
  requireAdminUserAuthority(profileContext);
  return { user: adminUserFromV2(user), etag: etag ?? "", profileContext };
}
function policyWire(body: UpdateUserRequest) {
  return {
    ...body,
    library_ids: body.library_ids == null ? body.library_ids : body.library_ids.map(String),
    access_group_id:
      body.access_group_id == null ? body.access_group_id : String(body.access_group_id),
  };
}
export async function createAdminUser(
  input: CreateUserRequest,
  profileContext = captureAdminUserAuthority(),
) {
  requireAdminUserAuthority(profileContext);
  const body = {
    ...policyWire(input),
    username: input.username,
    email: input.email,
    password: input.password,
    role: input.role as "admin" | "user",
    create_default_profile: input.create_default_profile ?? true,
  } satisfies V2Body<"POST /api/v2/admin/users">;
  const created = await v2("POST /api/v2/admin/users", {
    body,
    profileContext,
    retryAuthentication: false,
  });
  requireAdminUserAuthority(profileContext);
  return { id: numericID(created.id) };
}
export async function updateAdminUser(
  editor: AdminUserEditor,
  input: UpdateUserRequest,
  /** The token of the live access review the page has shown, if any. */
  liveAccessReview?: string,
) {
  requireAdminUserAuthority(editor.profileContext);
  const body = {
    ...policyWire(input),
    role: input.role as "admin" | "user" | undefined,
  } satisfies V2Body<"PUT /api/v2/admin/users/{id}">;
  await v2("PUT /api/v2/admin/users/{id}", {
    path: { id: String(editor.user.id) },
    body,
    headers: { "If-Match": strongTag(editor.etag) },
    profileContext: editor.profileContext,
    retryAuthentication: false,
    liveAccessReview,
  });
  requireAdminUserAuthority(editor.profileContext);
}

/** What moving a user to another access group does to live channels. Nothing is saved. */
export async function previewAdminUserGroup(
  editor: AdminUserEditor,
  accessGroupId: number,
): Promise<LiveAccessReview | null> {
  requireAdminUserAuthority(editor.profileContext);
  try {
    await v2("PUT /api/v2/admin/users/{id}", {
      path: { id: String(editor.user.id) },
      body: policyWire({
        access_group_id: accessGroupId,
      }) as V2Body<"PUT /api/v2/admin/users/{id}">,
      headers: { "If-Match": strongTag(editor.etag), [LIVE_ACCESS_REVIEW_HEADER]: "preview" },
      profileContext: editor.profileContext,
      retryAuthentication: false,
    });
  } catch (error) {
    const review =
      error instanceof V2ProblemError ? liveAccessReviewOf(error.problemType, error.problem) : null;
    if (review) return review;
    throw error;
  }
  throw new Error("The server saved a preview.");
}
export async function deleteAdminUser(editor: AdminUserEditor) {
  requireAdminUserAuthority(editor.profileContext);
  await v2("DELETE /api/v2/admin/users/{id}", {
    path: { id: String(editor.user.id) },
    headers: { "If-Match": strongTag(editor.etag) },
    profileContext: editor.profileContext,
    retryAuthentication: false,
  });
  requireAdminUserAuthority(editor.profileContext);
}
export async function impersonateAdminUser(
  id: number,
  profileContext = captureAdminUserAuthority(),
) {
  requireAdminUserAuthority(profileContext);
  const pair = await v2("POST /api/v2/admin/users/{id}/impersonate", {
    path: { id: String(id) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminUserAuthority(profileContext);
  return { session: sessionFromTokenPair(pair), profileContext };
}
/** Makes another enabled admin the server Owner; the caller stays an admin. */
export async function transferAdminUserOwnership(
  id: number,
  profileContext = captureAdminUserAuthority(),
) {
  requireAdminUserAuthority(profileContext);
  await v2("POST /api/v2/admin/users/{id}/transfer-ownership", {
    path: { id: String(id) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminUserAuthority(profileContext);
}
export type AdminPasswordReset = V2Result<"POST /api/v2/admin/users/{id}/password-reset">;

/** Issues a password reset link for an account, replacing any earlier link.
 * `email` sends it to the account's address; `link` returns it to share. */
export async function issueAdminPasswordReset(
  id: number,
  delivery: "email" | "link",
  profileContext = captureAdminUserAuthority(),
): Promise<AdminPasswordReset> {
  requireAdminUserAuthority(profileContext);
  const result = await v2("POST /api/v2/admin/users/{id}/password-reset", {
    path: { id: String(id) },
    body: { delivery },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminUserAuthority(profileContext);
  return result;
}
export type AdminSignInLink = V2Result<"POST /api/v2/admin/users/{user_id}/sign-in-links">;

/** Makes a single-use sign-in link for an account, replacing its earlier
 * ones; `sendEmail` also emails it to the account's address. */
export async function createAdminSignInLink(
  id: number,
  sendEmail: boolean,
  profileContext = captureAdminUserAuthority(),
): Promise<AdminSignInLink> {
  requireAdminUserAuthority(profileContext);
  const result = await v2("POST /api/v2/admin/users/{user_id}/sign-in-links", {
    path: { user_id: String(id) },
    body: { send_email: sendEmail },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminUserAuthority(profileContext);
  return result;
}
export async function getAdminUserCapabilities(profileContext = captureAdminUserAuthority()) {
  requireAdminUserAuthority(profileContext);
  const result = await v2("GET /api/v2/admin/users/capabilities", { profileContext });
  requireAdminUserAuthority(profileContext);
  return result;
}

type PolicyDefaultLayerV2 = V2Result<"GET /api/v2/admin/users/policy-defaults">["admin"];
function policyDefaultLayer(layer: PolicyDefaultLayerV2): AdminPolicyDefaultLayer {
  return {
    ...layer,
    library_ids: layer.library_ids === null ? null : layer.library_ids.map(numericID),
  };
}
/** The server's built-in policy for admins and for regular accounts with no group. */
export async function getAdminUserPolicyDefaults(
  profileContext = captureAdminUserAuthority(),
): Promise<AdminPolicyDefaults> {
  requireAdminUserAuthority(profileContext);
  const result = await v2("GET /api/v2/admin/users/policy-defaults", { profileContext });
  requireAdminUserAuthority(profileContext);
  return {
    admin: policyDefaultLayer(result.admin),
    ungrouped: policyDefaultLayer(result.ungrouped),
  };
}
