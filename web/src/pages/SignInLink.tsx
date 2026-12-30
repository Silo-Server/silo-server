import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { Link, useBlocker } from "react-router";
import {
  redeemSignInLink,
  setSignInLinkPassword,
  type SignInLinkRedeemed,
} from "@/api/v2/appCodes";
import { V2ProblemError } from "@/api/v2/request";
import { appCodesAvailable } from "@/components/appKeys/appCodeAvailability";
import { useAppKeyCapability } from "@/hooks/queries/appKeySession";
import { SessionCodeStep } from "@/components/appKeys/AppCodeStep";
import { AuthCard, SignInHint } from "@/components/auth/AuthCard";
import { PasswordInput } from "@/components/PasswordInput";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { usePasswordPolicy } from "@/hooks/queries/account";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useLinkToken } from "@/hooks/useLinkToken";
import { linkTokenSpent, markLinkTokenSpent } from "@/lib/linkToken";
import { newPasswordHint, newPasswordProblem, passwordErrorMessage } from "@/lib/newPassword";
import { useT } from "@/i18n";

type Stage =
  | { kind: "intro" }
  | {
      kind: "redeemed";
      redeemed: SignInLinkRedeemed;
      view: "code" | "password";
      /** When the code expires: the redeem's answer time plus expires_in. */
      codeExpiresAt?: number;
    }
  | { kind: "passwordSet" }
  | { kind: "unavailable" }
  | { kind: "provider" };

/**
 * The page a sign-in link opens. A link works once and its app code lives
 * ten minutes, so nothing happens on load: the page says what will happen,
 * and redeems when the person presses Continue. The code is a session code
 * for an existing account, shown to type with the shared step and never put
 * in a link. The code and the set-password token live in memory only, so
 * while either is on screen the page says to keep it open and asks before
 * it is left; after a reload it says the link has been used.
 */
export default function SignInLink() {
  const token = useLinkToken();
  const capability = useAppKeyCapability();
  const canOfferCode = appCodesAvailable(capability);
  const t = useT();
  useDocumentTitle(t("web.auth.signInLink.documentTitle"));
  const [stage, setStage] = useState<Stage>(() =>
    token && !linkTokenSpent() ? { kind: "intro" } : { kind: "unavailable" },
  );
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  // A second press, or a second render's handler, must not redeem again:
  // the first redeem spent the link.
  const busy = useRef(false);
  const needsCode = stage.kind === "redeemed" && !stage.redeemed.setPasswordToken;
  // A failed or unfinished refresh can still carry the previous answer.
  // Only a successful, completed read can settle the check for an issued code.
  const hasCode = stage.kind === "redeemed" && !!stage.redeemed.appCode;
  const [needsConfirmation, setNeedsConfirmation] = useState(true);
  const { refetch } = capability;
  const settled = capability.isSuccess && capability.fetchStatus === "idle";
  useEffect(() => {
    if (!hasCode || !needsConfirmation || !settled) return;
    if (!canOfferCode) void refetch();
    setNeedsConfirmation(false);
  }, [hasCode, needsConfirmation, settled, canOfferCode, refetch]);

  const checkingCode = needsCode && !canOfferCode && (!settled || needsConfirmation);
  // From Continue until the answer settles the link may already be spent, so
  // the page asks before it is left then too; after a handled failure it
  // holds nothing.
  const holding =
    pending || (stage.kind === "redeemed" && (!needsCode || canOfferCode || checkingCode));
  useEffect(() => {
    if (!holding) return;
    const ask = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener("beforeunload", ask);
    return () => window.removeEventListener("beforeunload", ask);
  }, [holding]);
  // Navigating inside the app (Back, Forward, a link) doesn't unload the
  // page, so the router asks the same question while a result is held.
  const leave = useBlocker(
    ({ currentLocation, nextLocation }) =>
      holding && currentLocation.pathname !== nextLocation.pathname,
  );

  async function redeem() {
    if (busy.current || stage.kind !== "intro") return;
    busy.current = true;
    setPending(true);
    setError("");
    try {
      const redeemed = await redeemSignInLink(token);
      markLinkTokenSpent();
      setStage({
        kind: "redeemed",
        redeemed,
        view: redeemed.appCode ? "code" : "password",
        codeExpiresAt: redeemed.appCode
          ? Date.now() + redeemed.appCode.expires_in * 1000
          : undefined,
      });
    } catch (err) {
      if (err instanceof V2ProblemError && err.status === 404) setStage({ kind: "unavailable" });
      else if (err instanceof V2ProblemError && err.problemType === "provider_sign_in_required")
        setStage({ kind: "provider" });
      else setError(t("web.auth.signInLink.failed"));
      // A refusal other than a spent link left it unspent: Continue may be
      // pressed again.
      busy.current = false;
    } finally {
      setPending(false);
    }
  }

  if (checkingCode) {
    return (
      <AuthCard title={t("web.auth.signInLink.title")}>
        {capability.isError ? (
          <>
            <KeepOpen />
            <p role="alert" className="mb-4 text-sm">
              {t("web.settings.openInSilo.loadFailed")}
            </p>
            <Button
              type="button"
              className="w-full"
              disabled={capability.isFetching}
              onClick={() => {
                // Retry starts after redemption, so its answer is already fresh.
                setNeedsConfirmation(false);
                void refetch();
              }}
            >
              {t("common.retry")}
            </Button>
          </>
        ) : (
          <p role="status">{t("common.loading")}</p>
        )}
        <LeaveDialog blocker={leave} />
      </AuthCard>
    );
  }
  if (stage.kind === "unavailable" || (needsCode && !canOfferCode)) {
    return (
      <AuthCard
        title={t("web.auth.passwordReset.unavailableTitle")}
        description={t("web.auth.signInLink.unavailable")}
      >
        <SignInHint />
        <LeaveDialog blocker={leave} />
      </AuthCard>
    );
  }
  if (stage.kind === "provider") {
    return (
      <AuthCard
        title={t("web.auth.signInLink.title")}
        description={t("web.auth.signInLink.providerRequired")}
      >
        <Button asChild className="w-full">
          <Link to="/login">{t("web.auth.signIn")}</Link>
        </Button>
      </AuthCard>
    );
  }
  if (stage.kind === "passwordSet") {
    return (
      <AuthCard title={t("web.auth.passwordRules.passwordChanged")}>
        <p role="status" className="mb-4 text-sm">
          {t("web.auth.signInLink.passwordSet")}
        </p>
        <p className="text-muted-foreground mb-4 text-sm">
          {t("web.auth.signInLink.passwordSetLostDevices")}
        </p>
        <Button asChild className="w-full">
          <Link to="/login">{t("web.auth.signIn")}</Link>
        </Button>
      </AuthCard>
    );
  }
  if (stage.kind === "redeemed") {
    const { redeemed } = stage;
    const passwordOnlyNote =
      redeemed.noCodeReason === "second_factor"
        ? t("web.auth.signInLink.noCodeSecondFactor")
        : canOfferCode && redeemed.noCodeReason === "administrator"
          ? t("web.auth.signInLink.noCodeAdministrator")
          : null;
    if ((stage.view === "password" || !canOfferCode) && redeemed.setPasswordToken) {
      // Commit the fallback so a reconnect cannot replace a password draft.
      // Only Back to the code should take the person away from the form.
      if (stage.view === "code") setStage({ ...stage, view: "password" });
      return (
        <>
          <SetPasswordForm
            token={redeemed.setPasswordToken}
            note={passwordOnlyNote}
            onBack={
              canOfferCode && redeemed.appCode
                ? () => setStage({ ...stage, view: "code" })
                : undefined
            }
            onDone={() => setStage({ kind: "passwordSet" })}
            onUnavailable={() => setStage({ kind: "unavailable" })}
          />
          <LeaveDialog blocker={leave} />
        </>
      );
    }
    if (canOfferCode && redeemed.appCode) {
      return (
        <AuthCard title={t("web.auth.signInLink.title")}>
          <KeepOpen />
          <SessionCodeStep
            appCode={redeemed.appCode}
            expiresAt={stage.codeExpiresAt}
            // The link is spent, so there is no new code to get; the password
            // route below stays while its token lives.
            expiredNote={t("web.auth.signInLink.codeExpired")}
          />
          {redeemed.setPasswordToken && (
            <Button
              type="button"
              variant="outline"
              className="mt-4 h-auto min-h-9 w-full whitespace-normal"
              onClick={() => setStage({ ...stage, view: "password" })}
            >
              {t("web.auth.signInLink.setPasswordInstead")}
            </Button>
          )}
          <LeaveDialog blocker={leave} />
        </AuthCard>
      );
    }
  }
  return (
    <AuthCard
      title={t("web.auth.signInLink.title")}
      description={
        canOfferCode ? t("web.auth.signInLink.intro") : t("web.auth.signInLink.passwordTitle")
      }
    >
      {error && (
        <p role="alert" className="text-destructive mb-4 text-sm">
          {error}
        </p>
      )}
      {canOfferCode && (
        <p className="text-muted-foreground mb-4 text-sm">
          {t("web.auth.signInLink.installFirst")}
        </p>
      )}
      <Button type="button" className="w-full" disabled={pending} onClick={() => void redeem()}>
        {t("web.ui.continue")}
      </Button>
      <SignInHint />
      <LeaveDialog blocker={leave} />
    </AuthCard>
  );
}

/**
 * Asks before an in-app navigation leaves the page while it holds what the
 * spent link handed out; staying keeps it, leaving lets the navigation go.
 */
function LeaveDialog({ blocker }: { blocker: ReturnType<typeof useBlocker> }) {
  const t = useT();
  const proceeding = useRef(false);
  useEffect(() => {
    if (blocker.state !== "blocked") proceeding.current = false;
  }, [blocker.state]);
  return (
    <AlertDialog
      open={blocker.state === "blocked"}
      onOpenChange={(open) => {
        if (open || proceeding.current) return;
        blocker.reset?.();
      }}
    >
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{t("web.auth.signInLink.leaveTitle")}</AlertDialogTitle>
          <AlertDialogDescription>{t("web.auth.signInLink.keepOpen")}</AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
          <AlertDialogAction
            variant="destructive"
            onClick={() => {
              proceeding.current = true;
              blocker.proceed?.();
            }}
          >
            {t("web.auth.signInLink.leaveAction")}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}

/** Says to keep the page open while it holds what the spent link handed out. */
function KeepOpen() {
  const t = useT();
  return <p className="mb-4 text-sm font-medium">{t("web.auth.signInLink.keepOpen")}</p>;
}

/** Chooses a password with the token the redeem handed out, once. */
function SetPasswordForm({
  token,
  note,
  onBack,
  onDone,
  onUnavailable,
}: {
  token: string;
  /** Why the link only sets a password. */
  note: string | null;
  onBack?: () => void;
  onDone: () => void;
  onUnavailable: () => void;
}) {
  const t = useT();
  const policy = usePasswordPolicy();
  const [password, setPassword] = useState("");
  const [confirmation, setConfirmation] = useState("");
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const busy = useRef(false);

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (busy.current) return;
    const problem = newPasswordProblem(password, confirmation, policy);
    if (problem) {
      setError(problem);
      return;
    }
    busy.current = true;
    setSubmitting(true);
    setError("");
    try {
      await setSignInLinkPassword(token, password);
      onDone();
    } catch (err) {
      if (err instanceof V2ProblemError && err.status === 404) onUnavailable();
      else setError(passwordErrorMessage(err, t("web.auth.passwordReset.setFailed")));
    } finally {
      busy.current = false;
      setSubmitting(false);
    }
  }

  return (
    <AuthCard
      title={t("web.auth.signInLink.passwordTitle")}
      description={t("web.auth.signInLink.passwordDescription")}
    >
      <KeepOpen />
      {note && <p className="mb-4 text-sm">{note}</p>}
      {error && (
        <p role="alert" className="text-destructive mb-4 text-sm">
          {error}
        </p>
      )}
      <form onSubmit={submit} className="space-y-4">
        <div className="space-y-2">
          <Label htmlFor="sign-in-link-password">{t("web.auth.passwordRules.newPassword")}</Label>
          <p className="text-muted-foreground text-xs">{newPasswordHint(policy)}</p>
          <PasswordInput
            id="sign-in-link-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            disabled={submitting}
            autoComplete="new-password"
            autoFocus
            required
          />
        </div>
        <div className="space-y-2">
          <Label htmlFor="sign-in-link-confirm">
            {t("web.auth.passwordRules.confirmNewPassword")}
          </Label>
          <PasswordInput
            id="sign-in-link-confirm"
            value={confirmation}
            onChange={(e) => setConfirmation(e.target.value)}
            disabled={submitting}
            autoComplete="new-password"
            required
          />
        </div>
        <Button type="submit" className="w-full" disabled={submitting}>
          {submitting ? t("web.ui.saving") : t("web.auth.passwordRules.savePassword")}
        </Button>
        {onBack && (
          <Button
            type="button"
            variant="ghost"
            className="h-auto min-h-9 w-full whitespace-normal"
            disabled={submitting}
            onClick={onBack}
          >
            {t("web.auth.signInLink.backToCode")}
          </Button>
        )}
      </form>
    </AuthCard>
  );
}
