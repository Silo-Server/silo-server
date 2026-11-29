import { useId, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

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
import { useT } from "@/i18n";

import { AppKeysAtRiskList } from "./AppKeysAtRiskList";
import { AppKeysOffDialog } from "./AppKeysOffDialog";
import { switchRefusalText } from "./appKeySwitchRefusal";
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
  const queryClient = useQueryClient();
  const [confirming, setConfirming] = useState<"off" | "on" | null>(null);
  const [turningOn, setTurningOn] = useState(false);
  const [onFailed, setOnFailed] = useState<string | null>(null);
  // Holds the switch focus returns to when a confirmation closes.
  const switchFieldRef = useRef<HTMLDivElement>(null);

  function closeConfirmation() {
    setConfirming(null);
    requestAnimationFrame(() =>
      switchFieldRef.current?.querySelector<HTMLElement>('[role="switch"]')?.focus(),
    );
  }

  async function turnOn() {
    setTurningOn(true);
    setOnFailed(null);
    try {
      await apply({ [APP_KEY_SIGN_IN_KEY]: "true" });
      closeConfirmation();
      toast.success(t(`${P}.turnedOn`));
    } catch (error) {
      setOnFailed(switchRefusalText(error, t, queryClient));
    } finally {
      setTurningOn(false);
    }
  }

  return (
    <FieldGroup label={t(`${P}.group`)} dirty={false}>
      <div ref={switchFieldRef}>
        <SettingField
          label={t(`${P}.label`)}
          type="toggle"
          description={t(`${P}.description`)}
          value={on ? "true" : "false"}
          onChange={(value) => {
            setOnFailed(null);
            setConfirming(value === "false" ? "off" : "on");
          }}
          managedByEnv={managedByEnv}
        />
      </div>
      {on ? null : <StillOut localLoginOn={localLoginOn} />}
      {confirming === "off" ? (
        <AppKeysOffDialog
          localLoginOn={localLoginOn}
          onClose={closeConfirmation}
          onTurnOff={() => apply({ [APP_KEY_SIGN_IN_KEY]: "false" })}
          onTurnedOff={() => {
            closeConfirmation();
            toast.success(t(`${P}.turnedOff`));
          }}
        />
      ) : null}
      <AlertDialog
        open={confirming === "on"}
        onOpenChange={(open) => {
          if (!open && !turningOn) closeConfirmation();
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t(`${P}.onDialog.title`)}</AlertDialogTitle>
            <AlertDialogDescription>{t(`${P}.onDialog.description`)}</AlertDialogDescription>
          </AlertDialogHeader>
          {onFailed ? (
            <p role="alert" className="text-destructive text-sm">
              {onFailed}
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
      <p className="text-muted-foreground">
        {t(localLoginOn ? `${P}.stillOutExplain` : `${P}.stillOutExplainPasswordsOff`)}
      </p>
      <AppKeysAtRiskList
        accounts={accounts}
        localLoginOn={localLoginOn}
        variant="off"
        onLinkDialogClosed={() => void atRisk.refetch()}
      />
    </section>
  );
}
