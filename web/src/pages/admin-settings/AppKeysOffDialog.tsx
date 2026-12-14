import { useId, useState } from "react";
import { Link, useNavigate } from "react-router";
import { useQueryClient } from "@tanstack/react-query";

import { V2ProblemError } from "@/api/v2/request";
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { SettingsWrittenSessionEndedError } from "@/hooks/queries/admin/settings";
import { useAccountsAtRisk, useOwnSessionOpenedByKey } from "@/hooks/queries/admin/signInRisk";
import { useAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";

import { AppKeysAtRiskList } from "./AppKeysAtRiskList";
import { isOwnerRefusal, switchRefusalText } from "./appKeySwitchRefusal";

const P = "web.admin.settings.signIn.appKeys";

interface AppKeysOffDialogProps {
  /** Whether password sign-in is on, as saved. */
  localLoginOn: boolean;
  onClose: () => void;
  /** Writes auth.app_key_sign_in off; a refusal rejects. */
  onTurnOff: () => Promise<unknown>;
  /** The switch is off and this browser is still signed in. */
  onTurnedOff: () => void;
}

/** Why the last write was refused; a final refusal leaves Turn off disabled. */
interface Refusal {
  text: string;
  final?: boolean;
}

/**
 * Asks before Silo app sign-in is turned off, listing the accounts that sign
 * in only with the app (listSignInAccountsAtRisk). Turn off waits until every
 * listed account has a live sign-in link, which is the server's own rule;
 * the server's refusal still decides. It also stays off while the list is
 * loading or failed to load: a list that isn't there is not an empty one.
 * The write leaves password sign-in as it is, so the list's links, judged
 * on the current settings, are the ones the write counts.
 */
export function AppKeysOffDialog({
  localLoginOn,
  onClose,
  onTurnOff,
  onTurnedOff,
}: AppKeysOffDialogProps) {
  const t = useT();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { clearLoginSession } = useAuth();
  const blockedNoteId = useId();
  const atRisk = useAccountsAtRisk("app_keys_off", true);
  const ownKeySession = useOwnSessionOpenedByKey(true);
  const [pending, setPending] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);

  const accounts = atRisk.data;
  const loading = atRisk.isPending || atRisk.isFetching;
  const failed = atRisk.isError && !atRisk.isFetching;
  const missing = accounts?.some((account) => account.sign_in_link_expires_at === null) ?? true;
  // The sweep ends every session a key opened, this one included: say so
  // before the confirm, so wait for the answer (a failed read only loses
  // the warning).
  const endsOwnSession = ownKeySession.data === true;
  const ready =
    !loading &&
    !failed &&
    accounts !== undefined &&
    !missing &&
    !ownKeySession.isPending &&
    !pending &&
    !refusal?.final;

  // The write ended this browser's session along with every other key
  // session: the server has signed it out, so go to sign-in, with no error
  // and no retry.
  function signedOutHere() {
    clearLoginSession();
    navigate("/login", { replace: true });
  }

  async function confirm() {
    setPending(true);
    setRefusal(null);
    try {
      await onTurnOff();
    } catch (error) {
      setPending(false);
      // With this session ended, the refresh after the write answers 401 and
      // the client drops the session before the save returns. Only an
      // acknowledged write means that: a 401 to the write itself (an access
      // token that expired while the dialog was open) changed nothing. The
      // switch is off either way; without the own-session answer, the
      // client's own sign-out handling takes the page to sign-in.
      if (error instanceof SettingsWrittenSessionEndedError) {
        afterTurnOff();
      } else if (error instanceof V2ProblemError && error.problemType === "last_sign_in_method") {
        // Someone's link was used or expired, or someone new signs in only
        // with the app, since the list was read.
        setRefusal({ text: t(`${P}.offDialog.changed`) });
        void atRisk.refetch();
      } else if (isOwnerRefusal(error)) {
        // The owner holds a live Silo app session; only they may end it.
        setRefusal({ text: t(`${P}.offDialog.ownerProtected`), final: true });
      } else {
        setRefusal({ text: switchRefusalText(error, t, queryClient) });
      }
      return;
    }
    setPending(false);
    afterTurnOff();
  }

  // The switch is off: sign out here if the write ended this session too.
  function afterTurnOff() {
    if (endsOwnSession) signedOutHere();
    else onTurnedOff();
  }

  return (
    <AlertDialog
      open
      onOpenChange={(open) => {
        if (!open && !pending) onClose();
      }}
    >
      <AlertDialogContent className="sm:max-w-lg">
        <AlertDialogHeader>
          <AlertDialogTitle>{t(`${P}.offDialog.title`)}</AlertDialogTitle>
          <AlertDialogDescription>{t(`${P}.offDialog.effect`)}</AlertDialogDescription>
        </AlertDialogHeader>
        <div
          className="-mx-1 grid max-h-[55vh] gap-3 overflow-y-auto px-1 text-sm"
          aria-live="polite"
          aria-busy={loading || ownKeySession.isPending}
        >
          {refusal ? (
            <p role="alert" className="text-destructive">
              {refusal.text}
            </p>
          ) : null}
          {accounts === undefined && atRisk.isFetching ? (
            <div role="status" className="grid gap-2">
              <span className="sr-only">{t(`${P}.offDialog.loading`)}</span>
              <Skeleton className="h-4 w-3/4" />
              <Skeleton className="h-4 w-1/2" />
            </div>
          ) : failed ? (
            <div role="alert" className="grid justify-items-start gap-2">
              <p className="text-destructive">{t(`${P}.offDialog.loadFailed`)}</p>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => void atRisk.refetch()}
              >
                {t("common.retry")}
              </Button>
            </div>
          ) : accounts && accounts.length === 0 ? (
            <p>{t(`${P}.offDialog.nobody`)}</p>
          ) : accounts ? (
            <>
              <p>
                {t(localLoginOn ? `${P}.offDialog.some` : `${P}.offDialog.somePasswordsOff`, {
                  count: accounts.length,
                })}
              </p>
              <AppKeysAtRiskList
                accounts={accounts}
                localLoginOn={localLoginOn}
                variant="confirm"
                onLinkDialogClosed={() => void atRisk.refetch()}
              />
              {missing ? (
                <p id={blockedNoteId} className="text-muted-foreground">
                  {t(
                    localLoginOn
                      ? `${P}.offDialog.linksMissing`
                      : `${P}.offDialog.linksMissingPasswordsOff`,
                  )}
                </p>
              ) : null}
              <p className="text-muted-foreground">{t(`${P}.offDialog.afterNote`)}</p>
            </>
          ) : null}
          <p className="text-muted-foreground">
            {t(`${P}.offDialog.notEnded`, {
              link: (chunks) => (
                <Link to="/admin/users" className="underline underline-offset-4">
                  {chunks}
                </Link>
              ),
            })}
          </p>
          {endsOwnSession ? (
            <p role="note" className="font-medium">
              {t(`${P}.offDialog.ownSession`)}
            </p>
          ) : null}
        </div>
        <AlertDialogFooter>
          <AlertDialogCancel disabled={pending}>{t("common.cancel")}</AlertDialogCancel>
          {/* A plain button: the dialog stays open until the write answers. */}
          <Button
            type="button"
            variant="destructive"
            disabled={!ready}
            aria-describedby={!failed && accounts && missing ? blockedNoteId : undefined}
            onClick={() => void confirm()}
          >
            {pending ? t(`${P}.offDialog.working`) : t(`${P}.offDialog.confirm`)}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
