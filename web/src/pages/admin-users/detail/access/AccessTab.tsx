import type { AdminUser } from "@/api/types";
import type { AdminUserEditor } from "@/api/v2/adminUsers";
import {
  effectiveAccessGroupID,
  policyInheritHints,
  savedUserPolicyInheritHints,
} from "@/components/UserPolicyFields";
import { useAccessGroups } from "@/hooks/queries/admin/accessGroups";
import { useAdminLibraries } from "@/hooks/queries/admin/libraries";
import { useLiveAccessActive, useLiveAccessProfiles } from "@/hooks/queries/admin/liveAccess";
import { useAdminUserProfileActivity } from "@/hooks/queries/admin/userActivity";
import { useAdminPolicyDefaults } from "@/hooks/queries/admin/users";
import { useT } from "@/i18n";
import { SubjectCard } from "@/pages/admin-tv/access/SubjectCard";
import { LiveAccessCard } from "@/pages/admin-tv/liveAccess/LiveAccessCard";

import { DownloadsPolicyCard } from "./DownloadsPolicyCard";
import type { AccessCardProps } from "./EditableCard";
import { LibraryAccessCard } from "./LibraryAccessCard";
import { PlaybackCard } from "./PlaybackCard";
import { RequestsCard } from "./RequestsCard";
import { SignInCard } from "./SignInCard";
import { inheritContextFor } from "./policySources";

/**
 * Access & limits: every setting of the account in five cards, each editing
 * in place. One card edits at a time (see CardEditingProvider).
 */
export function AccessTab({
  user,
  editor,
  manageable,
  policyManageable,
  available,
}: {
  user: AdminUser;
  editor: AdminUserEditor | undefined;
  manageable: boolean;
  /** Whether the viewer may change libraries, limits, downloads and requests. */
  policyManageable: boolean;
  available: boolean;
}) {
  const t = useT();
  const groups = useAccessGroups().data ?? [];
  const libraries = useAdminLibraries().data ?? [];
  const defaults = useAdminPolicyDefaults().data;
  const groupId = effectiveAccessGroupID(user.role, user.access_group_id);
  const group = groups.find((candidate) => candidate.id === groupId);
  const props: AccessCardProps = {
    user,
    // Edit only against the account this page shows.
    editor: editor?.user.id === user.id ? editor : undefined,
    manageable,
    available,
    groups,
    libraries,
    ctx: inheritContextFor(user, groups),
    hints: savedUserPolicyInheritHints(
      user,
      policyInheritHints(user.role, groupId, groups, defaults),
    ),
  };

  const policy = { ...props, manageable: policyManageable };
  const liveAccess = useLiveAccessActive();
  const noLiveStreams =
    user.reserved_live_streams === 0 && user.effective_policy.conditional_live_streams === 0;

  return (
    <div className="space-y-4">
      {manageable && !policyManageable ? (
        <p role="note" className="text-muted-foreground text-sm">
          {t("web.admin.users.detail.access.tab.ownerOnlyNote")}
        </p>
      ) : null}
      <div className="grid items-start gap-4 lg:grid-cols-2">
        <div className="flex min-w-0 flex-col gap-4">
          <SignInCard {...props} policyLocked={!policyManageable} />
          <LibraryAccessCard {...policy} />
          <DownloadsPolicyCard {...policy} />
        </div>
        <div className="flex min-w-0 flex-col gap-4">
          <PlaybackCard {...policy} />
          <RequestsCard {...policy} />
          {user.role === "admin" ? (
            <p role="note" className="text-muted-foreground text-sm">
              {liveAccess
                ? t("web.admin.tv.liveAccess.card.administrator")
                : t("web.admin.tv.access.card.administrator", { label: t("web.tv.title") })}
            </p>
          ) : liveAccess ? (
            <UserLiveCard
              key={user.id}
              user={user}
              group={group && { id: String(group.id), name: group.name }}
              noLiveStreams={noLiveStreams}
            />
          ) : (
            <SubjectCard
              noLiveStreams={noLiveStreams}
              subject={{ kind: "user", userId: String(user.id) }}
              group={group && { id: String(group.id), name: group.name }}
            />
          )}
        </div>
      </div>
    </div>
  );
}

/** The user's live channels, and the list of what their main profile can watch. */
function UserLiveCard({
  user,
  group,
  noLiveStreams,
}: {
  user: AdminUser;
  group?: { id: string; name: string };
  noLiveStreams: boolean;
}) {
  const primary = useAdminUserProfileActivity(user.id).data?.find((p) => p.is_primary);
  const live = useLiveAccessProfiles(String(user.id), true).data?.find(
    (summary) => summary.profile_id === primary?.id,
  );
  return (
    <LiveAccessCard
      subject={{ kind: "user", userId: String(user.id) }}
      name={user.username}
      group={group}
      noLiveStreams={noLiveStreams}
      mainProfile={
        primary &&
        live && {
          id: primary.id,
          name: primary.name,
          limited: live.limited,
          contentRating: live.content_rating,
        }
      }
    />
  );
}
