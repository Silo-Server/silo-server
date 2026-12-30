import { useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { ShieldCheck, TriangleAlert } from "lucide-react";

import { V2ProblemError } from "@/api/v2/request";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import { Button } from "@/components/ui/button";
import { useAccountIdentities, useAccountPasswordCapability } from "@/hooks/queries/account";
import {
  secondFactorCapabilityQuery,
  useAccountSecondFactor,
  type AccountSecondFactor,
} from "@/hooks/queries/secondFactor";
import { useAuth } from "@/hooks/useAuth";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useT, type MessageKey } from "@/i18n";
import { formatRelativeTime } from "@/lib/date";
import { formatDate } from "@/lib/datetime";
import { NewCodesDialog, TurnOffDialog } from "./two-step/ChangeDialogs";
import { SetUpDialog } from "./two-step/SetUpDialog";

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
  const { isImpersonating, providers = [] } = useAuth();
  const { profile } = useCurrentProfile();
  const capability = useQuery(secondFactorCapabilityQuery).data;
  const offered = !isImpersonating && capability?.sign_in === true;
  const isMain = profile?.is_primary === true;
  const status = useAccountSecondFactor(offered && isMain);
  const password = useAccountPasswordCapability();
  const identities = useAccountIdentities(offered && isMain);
  const [dialog, setDialog] = useState<OpenDialog>(null);
  const [codesLost, setCodesLost] = useState(false);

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

  let content: ReactNode;
  if (status.data.enrolled) {
    content = (
      <TurnedOn
        status={status.data}
        codesLost={codesLost}
        canReplace={capability.enrollment}
        onOpen={(next) => {
          setCodesLost(false);
          setDialog(next);
        }}
      />
    );
  } else if (!capability.enrollment) {
    content = null;
  } else if (password.isPending || identities.isPending) {
    content = null;
  } else if (password.data?.add_password) {
    content = <Explanation id="web.settings.twoStep.explain.addPassword" />;
  } else if (password.data?.allowed === false && !signsInWithDirectory()) {
    content = <Explanation id="web.settings.twoStep.explain.noPassword" />;
  } else {
    content = (
      <div className="space-y-4">
        <p className="text-sm">{t("web.settings.twoStep.off")}</p>
        <Button type="button" onClick={() => setDialog("app")}>
          {t("web.settings.twoStep.setUp")}
        </Button>
      </div>
    );
  }

  // A directory (LDAP) password can't be changed here, but it does sign in.
  function signsInWithDirectory() {
    return (identities.data?.items ?? []).some((identity) =>
      providers.some(
        (provider) =>
          provider.mode === "credentials" && provider.installation_id === identity.installation_id,
      ),
    );
  }

  return (
    <>
      {content ? <Section>{content}</Section> : null}
      {dialog === "app" ? (
        <SetUpDialog
          current={status.data}
          onClose={() => setDialog(null)}
          onCodesLost={() => {
            setDialog(null);
            setCodesLost(true);
          }}
        />
      ) : null}
      {dialog === "codes" ? <NewCodesDialog onClose={() => setDialog(null)} /> : null}
      {dialog === "off" ? <TurnOffDialog onClose={() => setDialog(null)} /> : null}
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
  const warning: MessageKey | null = codesLost
    ? "web.settings.twoStep.done.noCodes"
    : left === 0
      ? "web.settings.twoStep.codesNone"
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
        <p
          role={codesLost ? "alert" : undefined}
          className="flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 p-3 text-sm"
        >
          <TriangleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
          <span className="min-w-0 wrap-anywhere">{t(warning)}</span>
        </p>
      ) : null}
      <div className="flex flex-wrap gap-2">
        <Button
          type="button"
          variant={warning ? "default" : "outline"}
          onClick={() => onOpen("codes")}
        >
          {t("web.settings.twoStep.newCodes")}
        </Button>
        {canReplace ? (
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
