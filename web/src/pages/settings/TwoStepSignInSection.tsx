import { useEffect, useRef, useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { ShieldCheck } from "lucide-react";
import { useSearchParams } from "react-router";

import { V2ProblemError } from "@/api/v2/request";
import { LostBothHelp } from "@/components/auth/LostBothHelp";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import { Button } from "@/components/ui/button";
import { useAccountPasswordCapability } from "@/hooks/queries/account";
import {
  secondFactorCapabilityQuery,
  useAccountSecondFactor,
  type AccountSecondFactor,
} from "@/hooks/queries/secondFactor";
import { useAuth } from "@/hooks/useAuth";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useSecondTapGuard } from "@/hooks/useSecondTapGuard";
import { useT, type MessageKey } from "@/i18n";
import { formatRelativeTime } from "@/lib/date";
import { formatDate } from "@/lib/datetime";
import { stepEndText } from "@/lib/secondFactor";
import { NewCodesDialog, TurnOffDialog } from "./two-step/ChangeDialogs";
import { SetUpDialog } from "./two-step/SetUpDialog";
import { WarningNote } from "./two-step/WarningNote";

// From this many unused recovery codes down, the section asks for new ones.
const FEW_CODES = 3;

type OpenDialog = "app" | "codes" | "off" | null;

/**
 * Settings → Account → "Two-step sign-in". Absent where it doesn't apply: an
 * older server, one that doesn't offer setups (unless the account already uses
 * it), an administrator acting as the account, and sessions the server keeps
 * out, such as a demo visitor's. It appears whole once everything it depends on
 * is known, so it never shows a placeholder for something that then goes away.
 */
export function TwoStepSignInSection() {
  const t = useT();
  const { isImpersonating } = useAuth();
  const { profile } = useCurrentProfile();
  const capability = useQuery(secondFactorCapabilityQuery).data;
  const offered = !isImpersonating && capability?.sign_in === true;
  const isMain = profile?.is_primary === true;
  const status = useAccountSecondFactor(offered && isMain);
  const password = useAccountPasswordCapability();
  const [dialog, setDialog] = useState<OpenDialog>(null);
  const [codesLost, setCodesLost] = useState(false);
  const section = useRef<HTMLDivElement>(null);
  const dropSecondTap = useSecondTapGuard();

  // Someone who signed in with a recovery code comes here to set up a new app.
  const [searchParams, setSearchParams] = useSearchParams();
  const setUpAsked = searchParams.get("two-step") === "app";
  const canReplace = capability?.enrollment === true;
  const loaded = status.data !== undefined;
  useEffect(() => {
    if (setUpAsked && loaded) section.current?.scrollIntoView?.({ block: "center" });
  }, [setUpAsked, loaded]);
  const usable = status.data?.enrolled && status.data.can_set_up && canReplace;
  const shownDialog = dialog ?? (setUpAsked && usable ? "app" : null);
  const close = () => {
    dropSecondTap();
    setDialog(null);
    if (setUpAsked) {
      const rest = new URLSearchParams(searchParams);
      rest.delete("two-step");
      setSearchParams(rest, { replace: true });
    }
  };

  if (!offered || !profile) return null;
  if (!isMain) {
    return capability.enrollment ? (
      <Section>
        <Explanation id="web.settings.twoStep.explain.mainProfile" />
      </Section>
    ) : null;
  }
  if (!status.data) {
    if (!status.isError) return null;
    if (status.error instanceof V2ProblemError && status.error.status === 403) return null;
    return (
      <Section>
        <div role="alert" className="space-y-3 text-sm">
          <p className="text-destructive">{t("web.settings.twoStep.loadFailed")}</p>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={status.isFetching}
            onClick={() => void status.refetch()}
          >
            {t("common.tryAgain")}
          </Button>
        </div>
      </Section>
    );
  }

  let content: ReactNode = null;
  if (status.data.enrolled) {
    content = (
      <TurnedOn
        status={status.data}
        codesLost={codesLost}
        canReplace={canReplace}
        onOpen={(next) => {
          setCodesLost(false);
          setDialog(next);
        }}
      />
    );
  } else if (!capability.enrollment) {
    // Nothing to offer.
  } else if (status.data.can_set_up) {
    content = (
      <div className="space-y-4">
        <p className="text-sm">
          {t(
            status.data.password_sign_in
              ? "web.settings.twoStep.off"
              : "web.settings.twoStep.offNoPasswordSignIn",
          )}
        </p>
        <Button type="button" onClick={() => setDialog("app")}>
          {t("web.settings.twoStep.setUp")}
        </Button>
      </div>
    );
  } else if (password.data?.add_password) {
    content = <Explanation id="web.settings.twoStep.explain.addPassword" />;
  } else if (password.data?.allowed === false) {
    content = <Explanation id="web.settings.twoStep.explain.noPassword" />;
  }

  return (
    <>
      {content ? (
        <div ref={section}>
          <Section>{content}</Section>
        </div>
      ) : null}
      {shownDialog === "app" ? (
        <SetUpDialog
          current={status.data}
          appBrowserSignIn={capability.app_browser_sign_in}
          onClose={close}
          onCodesLost={() => {
            setDialog(null);
            setCodesLost(true);
          }}
        />
      ) : null}
      {shownDialog === "codes" ? <NewCodesDialog onClose={close} /> : null}
      {shownDialog === "off" ? (
        <TurnOffDialog passwordless={!status.data.password_sign_in} onClose={close} />
      ) : null}
    </>
  );
}

function Section({ children }: { children: ReactNode }) {
  const t = useT();
  return (
    <SettingsGroup
      title={t("web.settings.twoStep.title")}
      description={t("web.settings.twoStep.description")}
    >
      <div className="max-w-2xl">{children}</div>
    </SettingsGroup>
  );
}

function Explanation({ id }: { id: MessageKey }) {
  const t = useT();
  return <p className="text-muted-foreground text-sm">{t(id)}</p>;
}

function TurnedOn({
  status,
  codesLost,
  canReplace,
  onOpen,
}: {
  status: AccountSecondFactor;
  codesLost: boolean;
  canReplace: boolean;
  onOpen: (dialog: OpenDialog) => void;
}) {
  const t = useT();
  const left = status.recovery_codes_remaining;
  const lastUsed = formatRelativeTime(status.totp?.last_used_at, { absoluteAfterDays: 30 });
  // New codes and a new app need a password the server can check, which it can
  // also while it takes none at sign-in.
  const canConfirm = status.can_set_up;
  // A code was just accepted: until then the server asks for no other one.
  const freshUntil = stepEndText(status.fresh_until);
  const warning: MessageKey | null = codesLost
    ? "web.settings.twoStep.done.noCodes"
    : !status.password_sign_in
      ? "web.settings.twoStep.noPassword"
      : left === 0
        ? freshUntil
          ? "web.settings.twoStep.codesNoneFresh"
          : "web.settings.twoStep.codesNone"
        : left <= FEW_CODES
          ? "web.settings.twoStep.codesLow"
          : null;
  return (
    <div className="space-y-4">
      <div className="space-y-1 text-sm">
        <p className="flex items-center gap-2 font-medium">
          <ShieldCheck className="size-4 shrink-0" aria-hidden="true" />
          {t("web.settings.twoStep.on")}
        </p>
        <ul className="text-muted-foreground space-y-0.5 text-xs">
          {status.totp ? (
            <li>
              {t("web.settings.twoStep.onSince", {
                date: formatDate(status.totp.confirmed_at, "medium"),
              })}
            </li>
          ) : null}
          {lastUsed ? <li>{t("web.settings.twoStep.lastUsed", { time: lastUsed })}</li> : null}
          <li>{t("web.settings.twoStep.codesLeft", { count: left })}</li>
        </ul>
      </div>
      {warning ? (
        <WarningNote role={codesLost ? "alert" : undefined}>{t(warning)}</WarningNote>
      ) : null}
      {freshUntil && canConfirm ? (
        <p className="text-muted-foreground text-sm">
          {t("web.settings.twoStep.freshUntil", { time: freshUntil })}
        </p>
      ) : null}
      {left === 0 && !freshUntil ? (
        <p className="text-muted-foreground text-xs leading-relaxed">
          <LostBothHelp />
        </p>
      ) : null}
      <div className="flex flex-wrap gap-2">
        {canConfirm ? (
          <Button
            type="button"
            variant={warning ? "default" : "outline"}
            onClick={() => onOpen("codes")}
          >
            {t("web.settings.twoStep.newCodes")}
          </Button>
        ) : null}
        {canConfirm && canReplace ? (
          <Button type="button" variant="outline" onClick={() => onOpen("app")}>
            {t("web.settings.twoStep.replace")}
          </Button>
        ) : null}
        <Button type="button" variant="outline" onClick={() => onOpen("off")}>
          {t("web.settings.twoStep.turnOff")}
        </Button>
      </div>
    </div>
  );
}
