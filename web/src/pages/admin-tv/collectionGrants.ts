/** The profiles a TV collection is granted to, as the collection's page edits them. */
import type { AdminTvGrantedProfile, AdminTvProfileRef } from "@/api/v2/adminTv";

export const grantKey = (profile: AdminTvProfileRef) => `${profile.user_id}:${profile.profile_id}`;

/** The grants as a set of keys, for telling two sets apart. */
export const grantKeys = (profiles: readonly AdminTvProfileRef[]) =>
  [...profiles.map(grantKey)].sort().join("\u0000");

/** The body that replaces the collection's grants: who, and nothing of what they are called. */
export const grantRefs = (profiles: readonly AdminTvGrantedProfile[]): AdminTvProfileRef[] =>
  profiles.map(({ user_id, profile_id }) => ({ user_id, profile_id }));

export interface GrantGroup {
  userId: string;
  userName: string;
  profiles: AdminTvGrantedProfile[];
}

/** The grants by account, accounts and profiles each in name order. */
export function groupGrants(profiles: readonly AdminTvGrantedProfile[]): GrantGroup[] {
  const groups = new Map<string, GrantGroup>();
  for (const profile of profiles) {
    const group = groups.get(profile.user_id) ?? {
      userId: profile.user_id,
      userName: profile.user_name,
      profiles: [],
    };
    group.profiles.push(profile);
    groups.set(profile.user_id, group);
  }
  const byName = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });
  return [...groups.values()]
    .map((group) => ({
      ...group,
      profiles: [...group.profiles].sort((a, b) => byName.compare(a.profile_name, b.profile_name)),
    }))
    .sort((a, b) => byName.compare(a.userName, b.userName));
}

/** The grants with these profiles added (once each) or taken away. */
export function withGrants(
  current: readonly AdminTvGrantedProfile[],
  profiles: readonly AdminTvGrantedProfile[],
  granted: boolean,
): AdminTvGrantedProfile[] {
  const keys = new Set(profiles.map(grantKey));
  const kept = current.filter((profile) => !keys.has(grantKey(profile)));
  return granted ? [...kept, ...profiles] : kept;
}

/** The most profiles one collection can be granted to in one write. */
export const GRANT_LIMIT = 500;

/**
 * The grants to write: the set as the server now holds it, with only this
 * admin's changes applied. `stored` is what the page read and `draft` what
 * the admin made of it; a grant made or revoked elsewhere meanwhile, from a
 * profile's own screen say, stays as it was left.
 */
export function mergeGrants(
  stored: readonly AdminTvGrantedProfile[],
  draft: readonly AdminTvGrantedProfile[],
  now: readonly AdminTvGrantedProfile[],
): AdminTvGrantedProfile[] {
  const was = new Set(stored.map(grantKey));
  const wanted = new Set(draft.map(grantKey));
  const added = draft.filter((profile) => !was.has(grantKey(profile)));
  const removed = new Set(stored.map(grantKey).filter((key) => !wanted.has(key)));
  return withGrants(
    now.filter((profile) => !removed.has(grantKey(profile))),
    added,
    true,
  );
}

/**
 * The admin's unsaved grants, with the set they were made from. The baseline
 * is taken when the editing starts and stays while it lasts: the grants can
 * be read again under the edits (after a failed save, on reconnect), and a
 * baseline that moved would turn someone else's grant into this admin's
 * revoke.
 */
export interface GrantsDraft {
  base: AdminTvGrantedProfile[];
  draft: AdminTvGrantedProfile[];
}

export const grantsDraft = (
  base: readonly AdminTvGrantedProfile[],
  draft: readonly AdminTvGrantedProfile[],
): GrantsDraft => ({ base: [...base], draft: [...draft] });

export const grantsDirty = (edit: GrantsDraft) => grantKeys(edit.draft) !== grantKeys(edit.base);

/** The grants to write for an edit, given the set as the server now holds it. */
export const grantsToWrite = (edit: GrantsDraft, now: readonly AdminTvGrantedProfile[]) =>
  mergeGrants(edit.base, edit.draft, now);
