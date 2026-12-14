import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { Link, useBlocker } from "react-router";
import { redeemSignInLink, setSignInLinkPassword } from "@/api/v2/signInLinks";
import { V2ProblemError } from "@/api/v2/request";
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
  | { kind: "redeemed"; passwordToken: string }
  | { kind: "passwordSet" }
  | { kind: "unavailable" }
  | { kind: "provider" };

/** Continue spends the link. The password token lives only in this page until it is used. */
export default function SignInLink() {
  const token = useLinkToken();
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
  // From Continue until the answer settles the link may already be spent, so
  // the page asks before it is left then too; after a handled failure it
  // holds nothing.
  const holding = stage.kind === "redeemed" || pending;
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
      const passwordToken = await redeemSignInLink(token);
      markLinkTokenSpent();
      setStage({ kind: "redeemed", passwordToken });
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

  if (stage.kind === "unavailable") {
    return (
      <AuthCard
        title={t("web.auth.passwordReset.unavailableTitle")}
        description={t("web.auth.signInLink.unavailable")}
      >
        <SignInHint />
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
    return (
      <>
        <SetPasswordForm
          token={stage.passwordToken}
          onDone={() => setStage({ kind: "passwordSet" })}
          onUnavailable={() => setStage({ kind: "unavailable" })}
        />
        <LeaveDialog blocker={leave} />
      </>
    );
  }
  return (
    <AuthCard
      title={t("web.auth.signInLink.title")}
      description={t("web.auth.signInLink.passwordTitle")}
    >
      {error && (
        <p role="alert" className="text-destructive mb-4 text-sm">
          {error}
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
  onDone,
  onUnavailable,
}: {
  token: string;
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
      </form>
    </AuthCard>
  );
}
