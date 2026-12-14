import { useEffect, useRef, useState } from "react";
import { useLocation, useNavigate, useParams, useSearchParams } from "react-router";
import { toast } from "sonner";

import {
  adminUserScope,
  captureAdminUserAuthority,
  getAdminUser,
  type AdminUserEditor,
} from "@/api/v2/adminUsers";
import { isNotFoundProblem, V2ProblemError } from "@/api/v2/request";
import { AdminUserDeleteDialog } from "@/components/AdminUserDeleteDialog";
import { AdminUserImpersonationDialog } from "@/components/AdminUserImpersonationDialog";
import { AdminUserPasswordResetDialog } from "@/components/AdminUserPasswordResetDialog";
import { AdminUserSignInLinkDialog } from "@/components/AdminUserSignInLinkDialog";
import { AdminUserSignIn } from "@/components/admin/AdminUserSignIn";
import { LoginSessionsPanel } from "@/components/sessions/LoginSessionsPanel";
import { AdminAppKeysPanel } from "@/components/admin/AdminAppKeysPanel";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import PageUnavailable from "@/components/PageUnavailable";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { Button } from "@/components/ui/button";
import { DialogPortalsSuspended } from "@/components/ui/portal-container-context";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import { useAccessGroups } from "@/hooks/queries/admin/accessGroups";
import { useAdminUserProfiles } from "@/hooks/queries/admin/history";
import {
  useAdminUser,
  useAdminUserCapabilities,
  useAdminUsers,
  useTransferOwnership,
  useUpdateUser,
} from "@/hooks/queries/admin/users";
import { useAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";
import {
  canChangeAccessPolicy,
  canManageAccount,
  canTransferOwnership,
  canViewAsAccount,
} from "@/lib/accountOwner";
import { guardRedirectTarget } from "@/lib/authRedirect";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { AccessTab } from "./admin-users/detail/access/AccessTab";
import { ActivityTab } from "./admin-users/detail/activity/ActivityTab";
import { CardEditingProvider } from "./admin-users/detail/cardEditing";
import { DownloadsTab } from "./admin-users/detail/downloads/DownloadsTab";
import { OverviewTab } from "./admin-users/detail/overview/OverviewTab";
import { PreferencesTab } from "./admin-users/detail/preferences/PreferencesTab";
import { ProfilesTab } from "./admin-users/detail/profiles/ProfilesTab";
import { UnsavedCardGuard } from "./admin-users/detail/UnsavedCardGuard";
import { UserDetailHeader } from "./admin-users/detail/UserDetailHeader";
import { UserDetailTabBar } from "./admin-users/detail/UserDetailTabBar";
import { parseUserDetailTab, userDetailTabSearch } from "./admin-users/detail/userDetailTabs";

export default function AdminUserDetail() {
  useAuth();
  const { id } = useParams<{ id: string }>();
  // A new account, or the same one under another profile's authority, starts clean.
  return <AdminUserDetailPage key={`${adminUserScope()}:${id}`} />;
}

function AdminUserDetailPage() {
  const t = useT();
  const { id } = useParams<{ id: string }>();
  const userId = Number(id);
  const navigate = useNavigate();
  const location = useLocation();
  const [searchParams, setSearchParams] = useSearchParams();
  const { data: cachedUser, editor, isLoading, isFetching, error, refetch } = useAdminUser(userId);
  const viewerId = useAuth().user?.id;
  const { data: users, dataUpdatedAt: listUpdatedAt } = useAdminUsers();
  const viewer = users?.find((row) => row.id === viewerId);
  // A 404 means another admin deleted the account and outranks the cached copy.
  const user = isNotFoundProblem(error) ? undefined : cachedUser;
  // A paginated list can finish last even when it read this account first.
  // Confirm an ownership change with one direct read when the caches disagree.
  const ownershipDisagrees = viewer && user?.id === viewer.id && user.is_owner !== viewer.is_owner;
  const [checkedList, setCheckedList] = useState<number | null>(null);
  useEffect(() => {
    if (!ownershipDisagrees) return;
    let current = true;
    void refetch().then(() => {
      if (current) setCheckedList(listUpdatedAt);
    });
    return () => {
      current = false;
    };
  }, [ownershipDisagrees, listUpdatedAt, refetch]);

  const [authority] = useState(captureAdminUserAuthority);
  const busy = useRef(false);
  const [actionError, setActionError] = useState("");
  const capabilities = useAdminUserCapabilities();
  const available = capabilities.data?.available === true;
  const groups = useAccessGroups().data ?? [];
  const profiles = useAdminUserProfiles(userId);
  const updateUser = useUpdateUser();
  const transferOwnership = useTransferOwnership();
  const [confirmImpersonateOpen, setConfirmImpersonateOpen] = useState(false);
  const [passwordDialog, setPasswordDialog] = useState<"set" | "reset" | null>(null);
  const [signInLinkOpen, setSignInLinkOpen] = useState(false);
  const [transferOpen, setTransferOpen] = useState(false);
  const [disableOpen, setDisableOpen] = useState(false);
  const [deleteEditor, setDeleteEditor] = useState<AdminUserEditor | null>(null);

  const loading = <div className="pb-8">{t("web.admin.users.page.loading")}</div>;
  if (isLoading) return loading;
  const loadFailure =
    error && !isNotFoundProblem(error) ? (
      <PageUnavailable
        title={t("web.admin.users.page.loadFailedTitle")}
        description={t("web.admin.users.page.loadFailedDescription")}
        onRetry={() => void refetch()}
        retrying={isFetching}
        autoFocusRetry={ownershipDisagrees}
      />
    ) : null;
  if (!user) {
    if (loadFailure) return loadFailure;
    // With a valid id and no error, the read never ran: account reads act as a
    // profile, and none is selected. Nothing says the account is gone.
    if (!error && Number.isSafeInteger(userId) && userId > 0) {
      return (
        <PageUnavailable
          title={t("web.admin.users.page.chooseProfileTitle")}
          description={t("web.admin.users.page.chooseProfileDescription")}
        >
          <Button asChild variant="outline">
            <ViewTransitionLink to={guardRedirectTarget("/profiles", location)}>
              {t("web.admin.users.page.chooseProfile")}
            </ViewTransitionLink>
          </Button>
        </PageUnavailable>
      );
    }
    return (
      <PageUnavailable
        title={t("web.admin.users.page.notFoundTitle")}
        description={t("web.admin.users.page.notFoundDescription")}
      >
        <Button asChild variant="outline">
          <ViewTransitionLink to="/admin/users" up>
            {t("web.admin.users.page.allUsers")}
          </ViewTransitionLink>
        </Button>
      </PageUnavailable>
    );
  }

  const account = user;
  const ownAccount = account.id === viewerId;
  const viewerIsOwner = ownAccount ? account.is_owner : viewer?.is_owner === true;
  const tab = parseUserDetailTab(searchParams.get("tab"));
  const viewAsDisabled = !canViewAsAccount(account, viewerId, viewerIsOwner);
  const manageable = canManageAccount(account, viewerId, viewerIsOwner);
  const policyManageable = canChangeAccessPolicy(account, viewerId, viewerIsOwner);
  const transferable =
    capabilities.data?.ownership_transfer === true &&
    canTransferOwnership(account, viewerId, viewerIsOwner);
  // A successful direct read wins even if the list still disagrees.
  const ownershipUnknown = Boolean(
    ownershipDisagrees && (checkedList !== listUpdatedAt || isFetching || loadFailure),
  );
  // Only the owner can turn their own password sign-in back on.
  const canManagePassword = manageable && (!ownAccount || viewerIsOwner || account.password_login);
  // A refetch can revoke permission while a dialog is open. Discard the
  // draft so it cannot reopen when the account changes again.
  if (
    passwordDialog &&
    (!canManagePassword || (passwordDialog === "reset" && !account.password_login))
  ) {
    setPasswordDialog(null);
  }
  const groupName =
    account.access_group_id === null
      ? undefined
      : groups.find((group) => group.id === account.access_group_id)?.name;

  function selectTab(next: string) {
    setSearchParams(userDetailTabSearch(parseUserDetailTab(next)));
  }

  function handleTransfer() {
    setActionError("");
    transferOwnership.mutate(
      { id: account.id, profileContext: authority },
      {
        onSuccess: () =>
          toast.success(t("web.admin.users.page.ownerTransferred", { username: account.username })),
        onError: (err) =>
          setActionError(
            err instanceof Error ? err.message : t("web.admin.users.page.transferFailed"),
          ),
      },
    );
  }

  /** Reads the account fresh, so an action carries its current validator. */
  async function freshEditor(): Promise<AdminUserEditor | null> {
    if (busy.current || !available) return null;
    busy.current = true;
    setActionError("");
    try {
      return await getAdminUser(userId, authority);
    } catch (err) {
      setActionError(err instanceof Error ? err.message : t("web.admin.users.list.userLoadFailed"));
      return null;
    } finally {
      busy.current = false;
    }
  }

  async function setEnabled(enabled: boolean) {
    const fresh = await freshEditor();
    if (!fresh) return;
    busy.current = true;
    try {
      await updateUser.mutateAsync({ editor: fresh, body: { enabled } });
      toast.success(
        t(enabled ? "web.admin.users.page.enabled" : "web.admin.users.page.disabled", {
          username: account.username,
        }),
      );
    } catch (err) {
      if (err instanceof V2ProblemError && err.status === 412) {
        setActionError(t("web.admin.users.page.accountChanged"));
      } else {
        setActionError(err instanceof Error ? err.message : t("web.admin.users.page.changeFailed"));
      }
    } finally {
      busy.current = false;
    }
  }

  async function openDelete() {
    const fresh = await freshEditor();
    if (fresh) setDeleteEditor(fresh);
  }

  // Keep form drafts mounted, but release modal focus and pointer capture
  // so the retry button is usable while the account page is hidden.
  const details = (
    <DialogPortalsSuspended.Provider value={ownershipUnknown}>
      <div
        hidden={ownershipUnknown}
        className={cn("min-w-0 space-y-6 pb-4 sm:pb-6", TOUCH_TARGETS)}
      >
        {actionError && <p role="alert">{actionError}</p>}
        {!available && <p role="status">{t("web.admin.users.list.unavailable")}</p>}
        {available && manageable && !editor && (
          <p role="status">{t("web.admin.users.page.noEtag")}</p>
        )}
        <UserDetailHeader
          user={account}
          groupName={groupName}
          manageable={manageable}
          available={available}
          viewAsDisabled={viewAsDisabled}
          transferable={transferable}
          ownAccount={ownAccount}
          canManagePassword={canManagePassword}
          onViewAs={() => setConfirmImpersonateOpen(true)}
          onResetPassword={() => setPasswordDialog("reset")}
          onSetPassword={() => {
            selectTab("sign-in");
            setPasswordDialog("set");
          }}
          onCreateSignInLink={
            capabilities.data?.sign_in_links ? () => setSignInLinkOpen(true) : undefined
          }
          onTransfer={() => setTransferOpen(true)}
          onDisable={() => setDisableOpen(true)}
          onEnable={() => void setEnabled(true)}
          onDelete={() => void openDelete()}
        />

        <Tabs value={tab} onValueChange={selectTab} className="min-w-0 gap-4">
          <UserDetailTabBar user={account} active={tab} />
          <TabsContent value="overview" className="min-w-0">
            <OverviewTab user={account} />
          </TabsContent>
          <TabsContent value="profiles" className="min-w-0">
            <ProfilesTab user={account} manageable={manageable} />
          </TabsContent>
          <TabsContent value="access" className="min-w-0">
            <AccessTab
              user={account}
              editor={editor}
              manageable={manageable}
              policyManageable={policyManageable}
              available={available}
            />
          </TabsContent>
          <TabsContent value="sign-in" className="min-w-0 space-y-6">
            <AdminUserSignIn
              user={account}
              manageable={manageable}
              viewerIsOwner={viewerIsOwner}
              canManagePassword={canManagePassword}
              passwordOpen={passwordDialog === "set"}
              onPasswordOpenChange={(open) => setPasswordDialog(open ? "set" : null)}
            />
            {capabilities.data?.login_sessions && (
              <LoginSessionsPanel adminUser={account} manageable={manageable} />
            )}
            {capabilities.data?.app_keys && (
              <AdminAppKeysPanel user={account} manageable={manageable} />
            )}
          </TabsContent>
          <TabsContent value="activity" className="min-w-0">
            <ActivityTab user={account} />
          </TabsContent>
          <TabsContent value="downloads" className="min-w-0">
            <DownloadsTab user={account} />
          </TabsContent>
          <TabsContent value="preferences" className="min-w-0">
            <PreferencesTab user={account} />
          </TabsContent>
        </Tabs>

        <ConfirmDialog
          open={transferOpen}
          onOpenChange={setTransferOpen}
          title={t("web.admin.users.page.transferTitle", { username: account.username })}
          description={t("web.admin.users.page.transferDescription", {
            username: account.username,
          })}
          confirmLabel={t("web.admin.users.page.transferConfirm")}
          className={TOUCH_TARGETS}
          onConfirm={handleTransfer}
          isPending={transferOwnership.isPending}
        />
        <ConfirmDialog
          open={disableOpen}
          onOpenChange={setDisableOpen}
          title={t("web.admin.users.page.disableTitle", { username: account.username })}
          description={t("web.admin.users.page.disableDescription")}
          confirmLabel={t("web.admin.users.page.disableConfirm")}
          className={TOUCH_TARGETS}
          variant="destructive"
          onConfirm={() => void setEnabled(false)}
        />
        {confirmImpersonateOpen && (
          <AdminUserImpersonationDialog
            user={account}
            returnPath={`/admin/users/${account.id}`}
            onClose={() => setConfirmImpersonateOpen(false)}
            onError={setActionError}
          />
        )}
        {passwordDialog === "reset" && (
          <AdminUserPasswordResetDialog
            user={account}
            emailAvailable={capabilities.data?.password_reset_email === true}
            linkAvailable={capabilities.data?.password_reset_link === true}
            profileContext={authority}
            onClose={() => setPasswordDialog(null)}
          />
        )}
        {signInLinkOpen && (
          <AdminUserSignInLinkDialog
            user={account}
            emailAvailable={capabilities.data?.sign_in_link_email === true}
            onClose={() => setSignInLinkOpen(false)}
          />
        )}
        {deleteEditor && (
          <AdminUserDeleteDialog
            initialEditor={deleteEditor}
            profileCount={profiles.data?.length}
            onClose={() => setDeleteEditor(null)}
            onDeleted={() => navigate("/admin/users")}
            onDisabled={() => {
              setDeleteEditor(null);
              toast.success(t("web.admin.users.page.disabled", { username: account.username }));
            }}
          />
        )}
      </div>
    </DialogPortalsSuspended.Provider>
  );

  return (
    <CardEditingProvider>
      {ownershipUnknown && (loadFailure ?? loading)}
      {details}
      <UnsavedCardGuard />
    </CardEditingProvider>
  );
}
