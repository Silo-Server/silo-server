import type { LiveAccessProfileSummary } from "@/api/v2/adminTvLiveAccess";
import { useLiveAccessActive, useLiveAccessProfiles } from "@/hooks/queries/admin/liveAccess";
import { EditorLiveChannels } from "@/pages/admin-tv/liveAccess/EditorLiveChannels";
import { EditProfileChannels, ProfileLiveLine } from "@/pages/admin-tv/liveAccess/ProfileLiveLine";
import { useEffect, useId, useMemo, useState, type FormEvent } from "react";
import { MoreHorizontal, Plus } from "lucide-react";
import { toast } from "sonner";

import type { AdminUser, UserLibrary } from "@/api/types";
import type { AdminUserProfileActivity } from "@/api/v2/adminUserActivity";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import {
  ProfileEditorDialog,
  type ProfileEditorSave,
} from "@/components/profiles/ProfileEditorDialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminLibraries } from "@/hooks/queries/admin/libraries";
import {
  useAdminUserProfile,
  useAdminUserProfileSetEdits,
  useCreateAdminUserProfile,
  useDeleteAdminUserProfile,
  useUpdateAdminUserProfile,
} from "@/hooks/queries/admin/userProfiles";
import {
  useAdminUserLiveSessions,
  useAdminUserProfileActivity,
} from "@/hooks/queries/admin/userActivity";
import { useAdminUserCapabilities, useAdminUsers } from "@/hooks/queries/admin/users";
import { useProfiles } from "@/hooks/queries/profiles";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { formatLastSeen } from "../format";
import { DetailCard, InitialAvatar } from "../ui";
import { ProfileSetEditsCard } from "./ProfileSetEditsCard";
import { ProfileTvAccessDialog } from "./ProfileTvAccessDialog";

type Editing = { mode: "create" } | { mode: "edit"; id: string };

/**
 * The account's household profiles, managed by the administrator: add,
 * edit, and delete profiles, and manage PINs on local profiles. `manageable` is
 * the Owner rule the server applies to these writes: only the Owner changes
 * the Owner's or another admin's profiles; anyone else sees them read-only.
 */
export function ProfilesTab({ user, manageable }: { user: AdminUser; manageable: boolean }) {
  const t = useT();
  const capabilities = useAdminUserCapabilities().data;
  const supported = capabilities?.profile_management === true;
  const manage = manageable && supported;
  // manageable reads the viewer's Owner standing from the account list; until
  // that list loads, a false is not yet a refusal, so no reason is given.
  const ownerKnown = useAdminUsers().isSuccess;
  let readOnlyReason: string | null = null;
  if (!manageable) {
    if (ownerKnown) readOnlyReason = t("web.admin.users.detail.profiles.readOnly.ownerOnly");
  } else if (capabilities && !supported) {
    readOnlyReason = t("web.admin.users.detail.profiles.readOnly.unsupported");
  }
  const profiles = useAdminUserProfileActivity(user.id);
  const liveQuery = useAdminUserLiveSessions(user.id);
  const watching = new Set((liveQuery.data ?? []).map((session) => session.profile_id));
  const setEditsServed = capabilities?.profile_set_edits === true;
  const setEdits = useAdminUserProfileSetEdits(user.id, setEditsServed);
  const liveAccess = useLiveAccessActive();
  const live = useLiveAccessProfiles(String(user.id), liveAccess).data;
  const changedHere = new Set(
    (setEdits.data ?? [])
      .filter((e) => e.kind === "override" && e.field !== "pin")
      .map((e) => e.profile_id),
  );

  const [editing, setEditing] = useState<Editing | null>(null);
  const [pinTarget, setPinTarget] = useState<AdminUserProfileActivity | null>(null);
  const [removePinTarget, setRemovePinTarget] = useState<AdminUserProfileActivity | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<AdminUserProfileActivity | null>(null);
  const [tvTarget, setTvTarget] = useState<AdminUserProfileActivity | null>(null);
  const count = profiles.data?.length;
  const limit = user.effective_policy.max_profiles;
  const atLimit = count !== undefined && limit >= 1 && count >= limit;

  return (
    <div className="space-y-4">
      <DetailCard
        title={t("web.admin.users.detail.profiles.title")}
        description={
          count === undefined
            ? undefined
            : t("web.admin.users.detail.common.profilesAllowed", {
                count: count,
                max: limit,
              })
        }
        actions={
          manage ? (
            <Button
              type="button"
              size="sm"
              disabled={!profiles.data || atLimit}
              title={atLimit ? t("web.admin.users.detail.profiles.atLimit") : undefined}
              onClick={() => setEditing({ mode: "create" })}
            >
              <Plus />
              {t("web.admin.users.detail.profiles.add")}
            </Button>
          ) : null
        }
      >
        {profiles.isError ? (
          <div role="alert" className="flex flex-wrap items-center gap-2 px-4 py-4 text-sm sm:px-5">
            {t("web.admin.users.detail.common.loadProfilesFailed")}
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => void profiles.refetch()}
            >
              {t("common.retry")}
            </Button>
          </div>
        ) : !profiles.data ? (
          <div className="space-y-3 px-4 py-4 sm:px-5">
            <Skeleton className="h-8 w-full" />
            <Skeleton className="h-8 w-full" />
          </div>
        ) : profiles.data.length === 0 ? (
          <p className="text-muted-foreground px-4 py-6 text-center text-sm sm:px-5">
            {t("web.admin.users.detail.common.noProfiles")}
          </p>
        ) : (
          profiles.data.map((profile, index) => (
            <ProfileRow
              key={profile.id}
              profile={profile}
              seed={index}
              watching={watching.has(profile.id)}
              changedHere={changedHere.has(profile.id)}
              manage={manage}
              live={live?.find((summary) => summary.profile_id === profile.id)}
              user={{ id: String(user.id), name: user.username }}
              onEdit={() => setEditing({ mode: "edit", id: profile.id })}
              onSetPin={() => setPinTarget(profile)}
              onTvAccess={liveAccess ? undefined : () => setTvTarget(profile)}
              onRemovePin={() => setRemovePinTarget(profile)}
              onDelete={() => setDeleteTarget(profile)}
            />
          ))
        )}
        {readOnlyReason ? (
          <p className="text-muted-foreground border-border/50 border-t px-4 py-3 text-xs sm:px-5">
            {readOnlyReason}
          </p>
        ) : null}
      </DetailCard>

      {setEditsServed ? <ProfileSetEditsCard user={user} manage={manage} /> : null}

      {manage ? (
        <>
          <ProfileEditor
            user={user}
            editing={editing}
            createsPrimary={profiles.data?.length === 0}
            onClose={() => setEditing(null)}
          />
          <SetPinDialog userId={user.id} profile={pinTarget} onClose={() => setPinTarget(null)} />
          <RemovePinDialog
            userId={user.id}
            profile={removePinTarget}
            onClose={() => setRemovePinTarget(null)}
          />
          <DeleteProfileDialog
            userId={user.id}
            profile={deleteTarget}
            onClose={() => setDeleteTarget(null)}
          />
          {tvTarget && (
            <ProfileTvAccessDialog
              key={tvTarget.id}
              userId={user.id}
              profile={tvTarget}
              onClose={() => setTvTarget(null)}
              onCloseAutoFocus={(event) => {
                // The menu item that opened the dialog is gone; its menu button is not.
                const button = [
                  ...document.querySelectorAll<HTMLElement>("[data-profile-actions]"),
                ].find((candidate) => candidate.dataset.profileActions === tvTarget.id);
                if (!button) return;
                event.preventDefault();
                button.focus();
              }}
            />
          )}
        </>
      ) : null}
    </div>
  );
}

function ProfileRow({
  profile,
  seed,
  watching,
  changedHere,
  manage,
  live,
  user,
  onEdit,
  onSetPin,
  onTvAccess,
  onRemovePin,
  onDelete,
}: {
  profile: AdminUserProfileActivity;
  seed: number;
  watching: boolean;
  /** The administrator changed a field of this profile from the person's app. */
  changedHere: boolean;
  manage: boolean;
  /** Its live channels, once live access settings decide. */
  live?: LiveAccessProfileSummary;
  user: { id: string; name: string };
  onEdit: () => void;
  onSetPin: () => void;
  /** Opens the profile's permissions; absent once live access settings decide. */
  onTvAccess?: () => void;
  onRemovePin: () => void;
  onDelete: () => void;
}) {
  const t = useT();
  return (
    <div className="border-border/50 flex items-center gap-3 border-t px-4 py-3 first:border-t-0 sm:px-5">
      <InitialAvatar name={profile.name} seed={seed} src={profile.avatar_url} />
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-1.5">
          <span
            title={profile.name}
            dir="auto"
            className="max-w-full min-w-0 truncate text-sm font-medium"
          >
            {profile.name}
          </span>
          {profile.is_primary ? (
            <Badge variant="secondary">{t("web.admin.users.detail.profiles.badge.primary")}</Badge>
          ) : null}
          {profile.is_child ? (
            <Badge variant="secondary">{t("web.admin.users.detail.profiles.badge.kids")}</Badge>
          ) : null}
          {live?.limited && live.content_rating ? (
            <Badge variant="outline">{live.content_rating}</Badge>
          ) : null}
          {profile.has_pin ? (
            <Badge variant="outline">{t("web.admin.users.detail.profiles.badge.pin")}</Badge>
          ) : null}
          {changedHere ? (
            <Badge variant="outline">
              {t("web.admin.users.detail.profiles.badge.changedHere")}
            </Badge>
          ) : null}
        </div>
        <div className="text-muted-foreground text-xs">
          {watching
            ? t("web.admin.users.detail.common.watchingNow")
            : profile.last_seen_at
              ? formatLastSeen(profile.last_seen_at)
              : t("web.admin.users.detail.common.noDeviceActivity")}
        </div>
        {live ? <ProfileLiveLine summary={live} name={profile.name} user={user} /> : null}
      </div>
      {live?.limited ? (
        <EditProfileChannels profileId={profile.id} name={profile.name} user={user} />
      ) : null}
      {manage ? (
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button
              type="button"
              variant="ghost"
              size="icon-sm"
              aria-label={t("web.admin.users.detail.profiles.actionsFor", { name: profile.name })}
              data-profile-actions={profile.id}
            >
              <MoreHorizontal />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className={cn("min-w-44", TOUCH_TARGETS)}>
            <DropdownMenuItem onSelect={onEdit}>
              {t("web.admin.users.detail.profiles.editProfile")}
            </DropdownMenuItem>
            {!profile.sync_id ? (
              <>
                <DropdownMenuItem onSelect={onSetPin}>
                  {profile.has_pin
                    ? t("web.admin.users.detail.profiles.changePin")
                    : t("web.admin.users.detail.profiles.setPin")}
                </DropdownMenuItem>
                {profile.has_pin ? (
                  <DropdownMenuItem onSelect={onRemovePin}>
                    {t("web.admin.users.detail.profiles.removePin")}
                  </DropdownMenuItem>
                ) : null}
              </>
            ) : null}
            {onTvAccess ? (
              <DropdownMenuItem onSelect={onTvAccess}>
                {t("web.admin.tv.access.settings.mode", { label: t("web.tv.title") })}
              </DropdownMenuItem>
            ) : null}
            {profile.is_primary ? null : (
              <>
                <DropdownMenuSeparator />
                <DropdownMenuItem variant="destructive" onSelect={onDelete}>
                  {t("web.admin.users.detail.profiles.deleteProfile")}
                </DropdownMenuItem>
              </>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      ) : null}
    </div>
  );
}

/** The libraries the account can see: the choices for a profile's allowlist. */
function useAccountLibraries(user: AdminUser): UserLibrary[] {
  const libraries = useAdminLibraries().data;
  const allowed = user.effective_policy.library_ids;
  return useMemo(
    () =>
      (libraries ?? [])
        .filter((library) => allowed === null || allowed.includes(library.id))
        .map(({ id, name, type, sort_order }) => ({ id, name, type, sort_order })),
    [libraries, allowed],
  );
}

function ProfileEditor({
  user,
  editing,
  createsPrimary,
  onClose,
}: {
  user: AdminUser;
  editing: Editing | null;
  /** The account has no profiles, so a created one becomes its primary. */
  createsPrimary: boolean;
  onClose: () => void;
}) {
  const t = useT();
  const libraries = useAccountLibraries(user);
  // The profile capability flags describe this server, which the admin's
  // own profile list reports.
  const server = useProfiles();
  const editId = editing?.mode === "edit" ? editing.id : null;
  const full = useAdminUserProfile(user.id, editId);
  const create = useCreateAdminUserProfile(user.id);
  const update = useUpdateAdminUserProfile(user.id);
  const save: ProfileEditorSave = {
    create: create.mutateAsync,
    update: (id, body) => update.mutateAsync({ id, body }),
    pending: create.isPending || update.isPending,
  };
  const failed = editId !== null && full.isError;
  const liveAccess = useLiveAccessActive();
  const live = useLiveAccessProfiles(String(user.id), liveAccess && editId !== null).data?.find(
    (summary) => summary.profile_id === editId,
  );

  useEffect(() => {
    if (failed) {
      toast.error(t("web.admin.users.detail.profiles.loadFailedToast"));
      onClose();
    }
  }, [failed, onClose, t]);

  const open = editing?.mode === "create" || (editId !== null && full.data?.id === editId);
  const loading = editId !== null && !open && !failed;
  return (
    <>
      <Dialog open={loading} onOpenChange={(next) => (next ? undefined : onClose())}>
        <DialogContent className={cn("sm:max-w-sm", TOUCH_TARGETS)}>
          <DialogHeader>
            <DialogTitle>{t("web.admin.users.detail.profiles.editProfile")}</DialogTitle>
            <DialogDescription>{t("web.admin.users.detail.profiles.loading")}</DialogDescription>
          </DialogHeader>
          <Skeleton className="h-8 w-full" />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>
              {t("common.cancel")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      <ProfileEditorDialog
        open={open}
        profile={editId !== null ? full.data : null}
        createsPrimary={createsPrimary}
        libraries={libraries}
        advisoryAgeSupported={server.maxAdvisoryAgeSupported}
        requireAdvisoryAgeSupported={server.requireAdvisoryAgeSupported}
        farmAvatarsSupported={server.farmAvatarsSupported}
        requestsAllowedSupported={server.requestsAllowedSupported}
        excludedTagsSupported={server.excludedTagsSupported}
        save={save}
        liveChannels={
          live &&
          ((draft) => (
            <EditorLiveChannels
              summary={live}
              name={full.data?.name ?? ""}
              user={{ id: String(user.id), name: user.username }}
              {...draft}
            />
          ))
        }
        className={TOUCH_TARGETS}
        onOpenChange={(next) => {
          if (!next) onClose();
        }}
        onSaveSuccess={(_, { mode }) => {
          if (mode === "edit") toast.success(t("web.admin.users.detail.profiles.updatedToast"));
        }}
      />
    </>
  );
}

function SetPinDialog({
  userId,
  profile,
  onClose,
}: {
  userId: number;
  profile: AdminUserProfileActivity | null;
  onClose: () => void;
}) {
  const t = useT();
  const primary = profile?.is_primary ? "yes" : "no";
  return (
    <Dialog open={profile !== null} onOpenChange={(next) => (next ? undefined : onClose())}>
      <DialogContent className={cn("wrap-anywhere sm:max-w-sm", TOUCH_TARGETS)}>
        <DialogHeader>
          <DialogTitle>
            {profile?.has_pin
              ? t("web.admin.users.detail.profiles.changePinTitle", {
                  name: profile.name,
                })
              : t("web.admin.users.detail.profiles.setPinTitle", { name: profile?.name ?? "" })}
          </DialogTitle>
          <DialogDescription>
            {profile?.has_pin
              ? t("web.admin.users.detail.profiles.changePinDescription", { primary })
              : t("web.admin.users.detail.profiles.setPinDescription", { primary })}
          </DialogDescription>
        </DialogHeader>
        {profile ? (
          <SetPinForm key={profile.id} userId={userId} profile={profile} onClose={onClose} />
        ) : null}
      </DialogContent>
    </Dialog>
  );
}

function SetPinForm({
  userId,
  profile,
  onClose,
}: {
  userId: number;
  profile: AdminUserProfileActivity;
  onClose: () => void;
}) {
  const t = useT();
  const update = useUpdateAdminUserProfile(userId);
  const [pin, setPin] = useState("");
  const [error, setError] = useState<string | null>(null);
  const pinId = useId();

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!/^\d{4}$/.test(pin)) {
      setError(t("web.admin.users.detail.profiles.pinInvalid"));
      return;
    }
    update.mutate(
      { id: profile.id, body: { pin } },
      {
        onSuccess: () => {
          toast.success(
            profile.has_pin
              ? t("web.admin.users.detail.profiles.pinChangedToast")
              : t("web.admin.users.detail.profiles.pinSetToast"),
          );
          onClose();
        },
      },
    );
  }

  return (
    <form onSubmit={submit} className="space-y-4">
      <div className="space-y-2">
        <Label htmlFor={pinId}>{t("web.admin.users.detail.profiles.newPin")}</Label>
        <Input
          id={pinId}
          type="password"
          inputMode="numeric"
          autoComplete="off"
          maxLength={4}
          placeholder={t("web.admin.users.detail.profiles.pinPlaceholder")}
          value={pin}
          onChange={(event) => {
            setPin(event.target.value.replace(/\D/g, "").slice(0, 4));
            setError(null);
          }}
        />
        {error ? <p className="text-destructive text-sm">{error}</p> : null}
      </div>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onClose}>
          {t("common.cancel")}
        </Button>
        <Button type="submit" disabled={update.isPending}>
          {update.isPending
            ? t("web.admin.users.detail.common.saving")
            : t("web.admin.users.detail.profiles.savePin")}
        </Button>
      </DialogFooter>
    </form>
  );
}

function RemovePinDialog({
  userId,
  profile,
  onClose,
}: {
  userId: number;
  profile: AdminUserProfileActivity | null;
  onClose: () => void;
}) {
  const t = useT();
  const update = useUpdateAdminUserProfile(userId);
  return (
    <ConfirmDialog
      open={profile !== null}
      onOpenChange={(next) => (next ? undefined : onClose())}
      title={
        profile
          ? t("web.admin.users.detail.profiles.removePinTitle", {
              name: profile.name,
            })
          : t("web.admin.users.detail.profiles.removePinTitleUnknown")
      }
      description={
        profile?.is_primary
          ? t("web.admin.users.detail.profiles.removePinPrimary")
          : t("web.admin.users.detail.profiles.removePinDescription")
      }
      confirmLabel={t("web.admin.users.detail.profiles.removePin")}
      className={TOUCH_TARGETS}
      isPending={update.isPending}
      onConfirm={() => {
        if (!profile) return;
        update.mutate(
          { id: profile.id, body: { pin: null } },
          {
            onSuccess: () => {
              toast.success(t("web.admin.users.detail.profiles.pinRemovedToast"));
              onClose();
            },
          },
        );
      }}
    />
  );
}

function DeleteProfileDialog({
  userId,
  profile,
  onClose,
}: {
  userId: number;
  profile: AdminUserProfileActivity | null;
  onClose: () => void;
}) {
  const t = useT();
  const remove = useDeleteAdminUserProfile(userId);
  return (
    <ConfirmDialog
      open={profile !== null}
      onOpenChange={(next) => (next ? undefined : onClose())}
      title={
        profile
          ? t("web.admin.users.detail.profiles.deleteTitle", { name: profile.name })
          : t("web.admin.users.detail.profiles.deleteTitleUnknown")
      }
      description={t("web.admin.users.detail.profiles.deleteDescription")}
      confirmLabel={t("web.admin.users.detail.profiles.deleteProfile")}
      className={TOUCH_TARGETS}
      variant="destructive"
      irreversible
      isPending={remove.isPending}
      onConfirm={() => {
        if (!profile) return;
        remove.mutate(profile.id, { onSuccess: onClose });
      }}
    />
  );
}
