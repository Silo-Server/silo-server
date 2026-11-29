import { useId, useState } from "react";
import { useNavigate } from "react-router";
import { toast } from "sonner";

import { StaleApiRequestContextError } from "@/api/client";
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
import { useAccountsAtRisk } from "@/hooks/queries/admin/signInRisk";
import { useAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";

import { AppKeysAtRiskList } from "./AppKeysAtRiskList";
import { AppKeysOffDialog } from "./AppKeysOffDialog";
import { FieldGroup } from "./FieldGroup";
import { SettingField } from "./SettingField";

export const APP_KEY_SIGN_IN_KEY = "auth.app_key_sign_in";
const P = "web.admin.settings.signIn.appKeys";

interface AppKeysGroupProps {
  /** Whether Silo app sign-in is on, as saved. */
  on: boolean;
  /** Whether password sign-in is on, as saved. */
  localLoginOn: boolean;
  /** The environment variable that sets the switch, if any. */
  managedByEnv?: string;
  /**
   * Writes the switch alone, at once (useSettingsForm's apply): it never
   * rides with the save bar's staged edits, so a turn-off is judged with
   * password sign-in as saved, the same settings the list is read with.
   */
  apply: (values: Record<string, string>) => Promise<unknown>;
}

/**
 * Settings → Sign-in, Silo app group: the app key switch, which applies when
 * the admin confirms rather than through the save bar. Turning it off goes
 * through AppKeysOffDialog; turning it on asks once. While it is off, the
 * group lists the accounts that signed in only with the app and still have
 * no way in, each with its sign-in link, and empties as they get back in.
 */
export function AppKeysGroup({ on, localLoginOn, managedByEnv, apply }: AppKeysGroupProps) {
  const t = useT();
  const navigate = useNavigate();
  const { clearLoginSession } = useAuth();
  const [confirming, setConfirming] = useState<"off" | "on" | null>(null);
  const [turningOn, setTurningOn] = useState(false);
  const [onFailed, setOnFailed] = useState(false);

  // The write ended this browser's session along with every other key
  // session: the server has signed it out, so go to sign-in without an
  // error or a retry.
  function signedOutHere() {
    clearLoginSession();
    navigate("/login", { replace: true });
  }

  async function turnOff(endsOwnSession: boolean) {
    try {
      await apply({ [APP_KEY_SIGN_IN_KEY]: "false" });
    } catch (error) {
      // With this session ended, the refresh after the write answers 401
      // and the client drops the session before the save returns.
      const sessionGone =
        error instanceof StaleApiRequestContextError ||
        (error instanceof V2ProblemError && error.status === 401);
      if (endsOwnSession && sessionGone) {
        signedOutHere();
        return;
      }
      throw error;
    }
    if (endsOwnSession) {
      signedOutHere();
      return;
    }
    setConfirming(null);
    toast.success(t(`${P}.turnedOff`));
  }

  async function turnOn() {
    setTurningOn(true);
    setOnFailed(false);
    try {
      await apply({ [APP_KEY_SIGN_IN_KEY]: "true" });
      setConfirming(null);
      toast.success(t(`${P}.turnedOn`));
    } catch {
      setOnFailed(true);
    } finally {
      setTurningOn(false);
    }
  }

  return (
    <FieldGroup label={t(`${P}.group`)} dirty={false}>
      <SettingField
        label={t(`${P}.label`)}
        type="toggle"
        description={t(`${P}.description`)}
        value={on ? "true" : "false"}
        onChange={(value) => {
          setOnFailed(false);
          setConfirming(value === "false" ? "off" : "on");
        }}
        managedByEnv={managedByEnv}
      />
      {on ? null : <StillOut localLoginOn={localLoginOn} />}
      {confirming === "off" ? (
        <AppKeysOffDialog
          localLoginOn={localLoginOn}
          onClose={() => setConfirming(null)}
          onTurnOff={turnOff}
        />
      ) : null}
      <AlertDialog
        open={confirming === "on"}
        onOpenChange={(open) => {
          if (!open && !turningOn) setConfirming(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t(`${P}.onDialog.title`)}</AlertDialogTitle>
            <AlertDialogDescription>{t(`${P}.onDialog.description`)}</AlertDialogDescription>
          </AlertDialogHeader>
          {onFailed ? (
            <p role="alert" className="text-destructive text-sm">
              {t(`${P}.saveFailed`)}
            </p>
          ) : null}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={turningOn}>{t("common.cancel")}</AlertDialogCancel>
            <Button type="button" disabled={turningOn} onClick={() => void turnOn()}>
              {turningOn ? t(`${P}.onDialog.working`) : t(`${P}.onDialog.confirm`)}
            </Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </FieldGroup>
  );
}

/**
 * While app keys are off: who signed in only with the app and hasn't got
 * back in, from the same list the turn-off dialog reads.
 */
function StillOut({ localLoginOn }: { localLoginOn: boolean }) {
  const t = useT();
  const headingId = useId();
  const atRisk = useAccountsAtRisk("app_keys_off", true);
  const accounts = atRisk.data;

  if (atRisk.isPending) {
    return (
      <div role="status" className="settings-field-note grid gap-2 py-2">
        <span className="sr-only">{t(`${P}.listLoading`)}</span>
        <Skeleton className="h-4 w-1/2" />
      </div>
    );
  }
  if (atRisk.isError) {
    return (
      <div role="alert" className="settings-field-note grid justify-items-start gap-2 py-2 text-sm">
        <p className="text-destructive">{t(`${P}.listFailed`)}</p>
        <Button type="button" variant="outline" size="sm" onClick={() => void atRisk.refetch()}>
          {t("common.retry")}
        </Button>
      </div>
    );
  }
  if (!accounts || accounts.length === 0) return null;
  return (
    <section className="settings-field-note grid gap-2 py-2 text-sm" aria-labelledby={headingId}>
      <h3 id={headingId} className="font-medium">
        {t(`${P}.stillOutHeading`, { count: accounts.length })}
      </h3>
      <p className="text-muted-foreground">{t(`${P}.stillOutExplain`)}</p>
      <AppKeysAtRiskList
        accounts={accounts}
        localLoginOn={localLoginOn}
        variant="off"
        onLinkDialogClosed={() => void atRisk.refetch()}
      />
    </section>
  );
}
