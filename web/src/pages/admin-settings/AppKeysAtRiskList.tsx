import { useState } from "react";
import { Link } from "react-router";

import { AdminUserSignInLinkDialog } from "@/components/AdminUserSignInLinkDialog";
import { Button } from "@/components/ui/button";
import { useAdminUserCapabilities, useAdminUsers } from "@/hooks/queries/admin/users";
import type { AccountAtRisk } from "@/hooks/queries/admin/signInRisk";
import { useAuth } from "@/hooks/useAuth";
import { canManageAccount } from "@/lib/accountOwner";
import { useT } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";

import { userDetailTabSearch } from "@/pages/admin-users/detail/userDetailTabs";
import { LOCAL_PASSWORD_OFF_PAGE } from "./LocalPasswordOffDialog";

const P = "web.admin.settings.signIn.appKeys";

interface AppKeysAtRiskListProps {
  accounts: AccountAtRisk[];
  /** Whether password sign-in is on, as saved. */
  localLoginOn: boolean;
  /**
   * `confirm`: in the turn-off confirmation, before the switch goes off.
   * `off`: on the page while app keys are off, naming who hasn't got back
   * in.
   */
  variant: "confirm" | "off";
  /** Called when a sign-in link dialog closes: the list is read again. */
  onLinkDialogClosed: () => void;
}

/**
 * Accounts that sign in only with the Silo app, each with its live sign-in
 * link's expiry and the action that makes one (the Users page's sign-in
 * link dialog), a page at a time.
 */
export function AppKeysAtRiskList({
  accounts,
  localLoginOn,
  variant,
  onLinkDialogClosed,
}: AppKeysAtRiskListProps) {
  const t = useT();
  const viewerId = useAuth().user?.id;
  const users = useAdminUsers();
  const byId = new Map(users.data?.map((user) => [String(user.id), user]));
  const viewerIsOwner = byId.get(String(viewerId))?.is_owner === true;
  const capabilities = useAdminUserCapabilities();
  const linksConfigured = capabilities.data?.sign_in_links;
  const [shown, setShown] = useState(LOCAL_PASSWORD_OFF_PAGE);
  const [linkFor, setLinkFor] = useState<AccountAtRisk | null>(null);
  const linkUser = linkFor && byId.get(linkFor.id);
  const more = accounts.length - shown;

  return (
    <>
      <ul className="m-0 grid gap-2 ps-0">
        {accounts.slice(0, shown).map((account) => {
          const user = byId.get(account.id);
          const canIssue =
            linksConfigured &&
            user?.enabled &&
            user.local_password_allowed &&
            canManageAccount(user, viewerId, viewerIsOwner);
          const expires = account.sign_in_link_expires_at;
          const renew = expires !== null || variant === "off";
          return (
            <li
              key={account.id}
              className="flex min-w-0 flex-wrap items-center justify-between gap-x-3 gap-y-1"
            >
              <div className="grid min-w-0 gap-0.5">
                <Link
                  to={`/admin/users/${account.id}${userDetailTabSearch("sign-in")}`}
                  className="font-medium break-all underline-offset-4 hover:underline"
                >
                  {account.username}
                </Link>
                {variant === "confirm" ? (
                  <span className="text-muted-foreground text-xs">{t(`${P}.noOtherWay`)}</span>
                ) : null}
                {expires ? (
                  <span className="text-xs">
                    {t(`${P}.linkReady`, { time: formatDateTime(expires) })}
                  </span>
                ) : variant === "off" ? (
                  <span className="text-xs text-amber-700 dark:text-amber-400">
                    {t(`${P}.noLiveLink`)}
                  </span>
                ) : null}
              </div>
              {!localLoginOn && !account.break_glass ? (
                <p className="text-muted-foreground w-full text-xs">
                  {t(`${P}.linkUnavailable`, {
                    link: (chunks) => (
                      <Link
                        to={`/admin/users/${account.id}${userDetailTabSearch("sign-in")}`}
                        className="underline underline-offset-4"
                      >
                        {chunks}
                      </Link>
                    ),
                  })}
                </p>
              ) : capabilities.isPending || users.isPending ? null : canIssue ? (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  aria-label={t(renew ? `${P}.makeAnotherFor` : `${P}.createLinkFor`, {
                    username: account.username,
                  })}
                  onClick={() => setLinkFor(account)}
                >
                  {renew ? t(`${P}.makeAnother`) : t("web.admin.users.signInLinkDialog.action")}
                </Button>
              ) : (
                <p className="text-muted-foreground w-full text-xs">
                  {t(linksConfigured === false ? `${P}.linkNeedsPublicUrl` : `${P}.linkRestricted`)}
                </p>
              )}
            </li>
          );
        })}
      </ul>
      {more > 0 ? (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="justify-self-start"
          onClick={() => setShown((count) => count + LOCAL_PASSWORD_OFF_PAGE)}
        >
          {t("web.admin.settings.signIn.passwordsOff.more", { count: more })}
        </Button>
      ) : null}
      {linkFor ? (
        <AdminUserSignInLinkDialog
          user={{
            id: Number(linkFor.id),
            username: linkFor.username,
            email: linkUser?.email ?? "",
            role: linkUser?.role ?? linkFor.role,
          }}
          emailAvailable={capabilities.data?.sign_in_link_email === true}
          onClose={() => {
            setLinkFor(null);
            onLinkDialogClosed();
          }}
        />
      ) : null}
    </>
  );
}
