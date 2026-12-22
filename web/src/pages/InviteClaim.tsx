import { useEffect, useRef, useState } from "react";
import { offerContinueInApp } from "@/lib/continueInAppOffer";
import type { FormEvent } from "react";
import { Link, Navigate, useNavigate } from "react-router";
import { captureSessionIdentity, isSessionIdentityCurrent, getAccessToken } from "@/api/client";
import {
  acceptPublicInvitation,
  lookupPublicInvitation,
  type InvitationLookup,
} from "@/api/v2/publicInvitations";
import { sessionFromTokenPair } from "@/api/v2/account";
import { V2ProblemError } from "@/api/v2/request";
import { useAuth } from "@/hooks/useAuth";
import { Button } from "@/components/ui/button";
import { PasswordInput } from "@/components/PasswordInput";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { AuthBackground } from "@/components/auth/AuthBackground";
import { AuthLanguagePicker } from "@/components/auth/AuthLanguagePicker";
import { clearHouseholdSetupDone } from "@/lib/onboarding";
import { buildInviteDeepLink, detectMobilePlatform } from "@/lib/appDeepLink";
import { Smartphone } from "lucide-react";
import { toast } from "sonner";
import { invalidEmailMessage, isValidEmail } from "@/lib/email";
import { useLinkToken } from "@/hooks/useLinkToken";
import { usePasswordPolicy } from "@/hooks/queries/account";
import {
  newPasswordPolicyProblem,
  newPasswordHint,
  passwordErrorMessage,
  refusedPasswordMember,
} from "@/lib/newPassword";
import { InviteAppJoin } from "@/components/appKeys/InviteAppJoin";
import { useT } from "@/i18n";

/** How the invitee claims the invitation: through the Silo app or a password. */
type JoinPath = "app" | "password";

export default function InviteClaim() {
  const token = useLinkToken();
  return <ClaimForm key={token} token={token} />;
}

function ClaimForm({ token }: { token: string }) {
  const [email, setEmail] = useState("");
  const [emailError, setEmailError] = useState("");
  const [password, setPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  // The policy rule a password broke on submit, shown under the field until it changes.
  const [passwordError, setPasswordError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  // Set alongside completeLogin: the moment auth state lands, this
  // component re-renders with a user — without the flag, the signed-in
  // redirect below would race our own navigate to /household-setup.
  const [accepted, setAccepted] = useState(false);
  const { user, loading, completeLogin } = useAuth();
  const navigate = useNavigate();
  const t = useT();
  // Nothing is asked of the server for a link that lost its token.
  const passwordPolicy = usePasswordPolicy(token !== "");

  const [lookup, setLookup] = useState<{
    data?: InvitationLookup;
    pending: boolean;
    unavailable?: boolean;
  }>(
    // Opened without its token, as when something on the way dropped the
    // link's fragment, there is nothing to look up: the invitation is
    // unavailable, and a fresh one is the remedy.
    token ? { pending: true } : { pending: false, unavailable: true },
  );
  const [reload, setReload] = useState(0);
  const [recovery, setRecovery] = useState(false);
  // The server refused the acceptance because password sign-in is off; the
  // invitation stays unspent, and no account was created.
  const [localLoginDisabled, setLocalLoginDisabled] = useState(false);
  // The server refused the acceptance before anything committed: no account
  // was created and the invitation is unspent, so the invitee can try again.
  const [refusal, setRefusal] = useState<string | null>(null);
  const [createdUsername, setCreatedUsername] = useState<string | null>(null);
  // The path the invitee picked; null until they pick, when both are offered.
  const [picked, setPicked] = useState<JoinPath | null>(null);
  const busy = useRef(false);
  const lifetime = useRef<AbortController | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    lifetime.current = controller;
    return () => controller.abort();
  }, []);
  useEffect(() => {
    if (loading || user || !token) return;
    const controller = new AbortController();
    const identity = captureSessionIdentity();
    lookupPublicInvitation(token, controller.signal)
      .then((data) => {
        if (controller.signal.aborted || !isSessionIdentityCurrent(identity)) return;
        setLookup({ data, pending: false });
        setRecovery(false);
        setLocalLoginDisabled(false);
      })
      .catch((error: unknown) => {
        if (controller.signal.aborted || !isSessionIdentityCurrent(identity)) return;
        setLookup({
          pending: false,
          unavailable: error instanceof V2ProblemError && error.status === 404,
        });
      });
    return () => controller.abort();
  }, [token, reload, loading, user]);

  if (!loading && user && !accepted) return <Navigate to="/" replace />;
  if (loading || lookup.pending) {
    return (
      <div className="auth-shell">
        <div className="border-primary h-8 w-8 animate-spin rounded-full border-b-2" />
      </div>
    );
  }

  if (!lookup.data) {
    return (
      <div className="auth-shell">
        <AuthBackground />
        <AuthLanguagePicker />
        <Card className="auth-card glass panel-border w-full max-w-sm border-0">
          <CardHeader>
            <CardTitle className="text-3xl font-extrabold tracking-[-0.04em]">
              {lookup.unavailable
                ? t("web.auth.invite.unavailableTitle")
                : t("web.auth.invite.loadFailedTitle")}
            </CardTitle>
            <CardDescription className="mt-2 text-sm leading-6">
              {lookup.unavailable
                ? t("web.auth.invite.unavailable")
                : t("web.auth.invite.loadFailed")}
            </CardDescription>
          </CardHeader>
          <CardContent>
            {!lookup.unavailable && (
              <Button className="mb-4 w-full" onClick={reloadLookup}>
                {t("web.auth.invite.reload")}
              </Button>
            )}
            <p className="text-muted-foreground text-center text-sm">
              {t("web.auth.passwordRules.alreadyHaveAccount", {
                link: (chunks) => (
                  <Link to="/login" className="text-foreground underline hover:no-underline">
                    {chunks}
                  </Link>
                ),
              })}
            </p>
          </CardContent>
        </Card>
      </div>
    );
  }

  const invitation = lookup.data;
  // The lookup says which paths this server offers; with local passwords off
  // it offers neither, and the page says why.
  const appJoin = invitation.app_join && invitation.acceptance_available;
  const joinOff = !invitation.password_join && !invitation.app_join;
  const path: JoinPath | "choose" = !appJoin
    ? "password"
    : !invitation.password_join
      ? "app"
      : (picked ?? "choose");
  // Shown under the confirmation field while the two differ.
  const mismatched = confirmPassword !== "" && password !== confirmPassword;

  // On Android, offer to continue in the native app — the app registers
  // silo://invite and has the full claim flow. A user-tapped custom-scheme
  // link is the one context where silo:// works reliably; we never fire it
  // automatically (there is no installed-check, and a miss shows an OS
  // error). iOS joins once the Apple app registers the scheme. A link
  // invitation stays in the browser: released app builds cannot ask for the
  // email address it needs, and the page cannot tell which build is installed.
  const platform = detectMobilePlatform(navigator.userAgent);
  const appLink =
    platform === "android" && !invitation.email_required && path === "password" && !joinOff
      ? buildInviteDeepLink(window.location.origin, token)
      : null;

  function reloadLookup() {
    if (busy.current) return;
    setLookup({ pending: true });
    setReload((value) => value + 1);
  }

  // A refusal the server answers before anything commits, as the accept
  // contract states: a rate limit, a store that can't create the profile, an
  // address already in use, or a request that didn't validate. Anything else,
  // a 5xx or a lost response included, may have created the account.
  function unspentRefusalMessage(error: unknown): string | null {
    if (!(error instanceof V2ProblemError)) return null;
    switch (error.problemType) {
      case "rate_limited":
        return t("web.auth.forgotPassword.rateLimited");
      case "capability_unsupported":
        return t("web.auth.invite.profileUnavailable");
      case "conflict":
        return t("web.auth.invite.emailTaken");
      case "validation_failed":
        // A refused password shows under its field before this runs; the
        // first field detail names any other refusal.
        return passwordErrorMessage(error, error.message);
      default:
        return null;
    }
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (
      busy.current ||
      recovery ||
      localLoginDisabled ||
      !invitation.password_join ||
      createdUsername ||
      !invitation.acceptance_available ||
      getAccessToken()
    )
      return;
    // A link invitation has no address yet: the invitee enters theirs.
    const enteredEmail = invitation.email_required ? email.trim() : undefined;
    if (enteredEmail !== undefined && !isValidEmail(enteredEmail)) {
      setEmailError(invalidEmailMessage());
      return;
    }
    if (password !== confirmPassword) {
      toast.error(t("web.auth.passwordRules.mismatch"));
      return;
    }
    const passwordProblem = newPasswordPolicyProblem(password, passwordPolicy);
    if (passwordProblem) {
      setPasswordError(passwordProblem);
      return;
    }
    // A policy refresh can accept a password it refused before.
    setPasswordError("");
    const controller = lifetime.current;
    if (!controller || controller.signal.aborted) return;
    const identity = captureSessionIdentity();
    busy.current = true;
    setSubmitting(true);
    setRefusal(null);
    try {
      const data = await acceptPublicInvitation(token, password, controller.signal, enteredEmail);
      if (controller.signal.aborted || !isSessionIdentityCurrent(identity)) return;
      if (data.login_status === "sign_in_required") {
        setPassword("");
        setConfirmPassword("");
        setCreatedUsername(data.username);
        return;
      }
      if (!data.tokens) return; // Adapter rejects inconsistent outcomes.
      const session = sessionFromTokenPair(data.tokens);
      // No await between the expected-identity check and synchronous installation.
      if (controller.signal.aborted || !isSessionIdentityCurrent(identity)) return;
      completeLogin(session);
      offerContinueInApp(session.user.id);
      setAccepted(true);
      setPassword("");
      setConfirmPassword("");
      clearHouseholdSetupDone();
      navigate("/household-setup", { replace: true });
    } catch (error: unknown) {
      if (controller.signal.aborted || !isSessionIdentityCurrent(identity)) return;
      if (error instanceof V2ProblemError && error.problemType === "local_login_disabled") {
        setLocalLoginDisabled(true);
        return;
      }
      // A refused address is a definite answer: no account was created and
      // the link still works, so the invitee can correct it and retry.
      if (enteredEmail !== undefined && error instanceof V2ProblemError) {
        if (error.problemType === "conflict") {
          setEmailError(t("web.auth.invite.emailTaken"));
          return;
        }
        if (
          error.problemType === "validation_failed" &&
          error.problem.errors?.some((e) => e.location === "body.email")
        ) {
          setEmailError(invalidEmailMessage());
          return;
        }
      }
      // A password the server's policy refused shows under its field, as a
      // refusal before sending does.
      if (
        error instanceof V2ProblemError &&
        error.problemType === "validation_failed" &&
        refusedPasswordMember(error, "password")
      ) {
        setPasswordError(passwordErrorMessage(error, error.message));
        return;
      }
      const refused = unspentRefusalMessage(error);
      if (refused) {
        setRefusal(refused);
        return;
      }
      setRecovery(true);
    } finally {
      busy.current = false;
      if (!controller.signal.aborted) setSubmitting(false);
    }
  }

  return (
    <div className="auth-shell">
      <AuthBackground />
      <AuthLanguagePicker />
      <Card className="auth-card glass panel-border w-full max-w-sm border-0 wrap-anywhere">
        <CardHeader>
          {invitation.inviter_name && (
            <p className="text-muted-foreground font-mono text-[0.6875rem] font-semibold tracking-[0.1em] uppercase">
              {t("web.auth.invite.invitedBy", { inviter: invitation.inviter_name })}
            </p>
          )}
          <CardTitle className="text-3xl font-extrabold tracking-[-0.04em]">
            {t("web.auth.invite.title", { server: invitation.server_name })}
          </CardTitle>
          <CardDescription className="mt-2 text-sm leading-6">
            {appJoin && path !== "password"
              ? t("web.auth.invite.descriptionWithApp")
              : invitation.email_required
                ? t("web.auth.invite.descriptionEmailRequired")
                : t("web.auth.invite.description")}
          </CardDescription>
          {invitation.note && (
            <blockquote className="border-border mt-4 border-s-2 py-1 ps-3 text-sm leading-relaxed">
              <span className="text-muted-foreground block text-xs">
                {invitation.inviter_name
                  ? t("web.auth.invite.noteFrom", { inviter: invitation.inviter_name })
                  : t("web.auth.invite.note")}
              </span>
              <span className="break-words whitespace-pre-line">{invitation.note}</span>
            </blockquote>
          )}
        </CardHeader>
        <CardContent>
          {appLink && (
            <div className="mb-6 space-y-3">
              <Button asChild size="lg" className="h-12 w-full text-base font-semibold">
                <a href={appLink}>
                  <Smartphone className="me-2 h-5 w-5" /> {t("web.auth.openInApp")}
                </a>
              </Button>
              <p className="text-muted-foreground text-center text-xs">
                {t("web.auth.invite.appMissing")}
              </p>
              <div className="flex items-center gap-3">
                <div className="border-border flex-1 border-t" />
                <span className="text-muted-foreground text-xs uppercase">
                  {t("web.auth.invite.orBrowser")}
                </span>
                <div className="border-border flex-1 border-t" />
              </div>
            </div>
          )}
          {joinOff ? (
            <p role="alert">
              {invitation.inviter_name
                ? t("web.auth.invite.localLoginDisabled", { inviter: invitation.inviter_name })
                : t("web.auth.invite.localLoginDisabledNoInviter")}
            </p>
          ) : path === "choose" ? (
            <div className="space-y-3">
              <Button
                type="button"
                size="lg"
                className="h-auto min-h-12 w-full text-base font-semibold whitespace-normal"
                onClick={() => setPicked("app")}
              >
                <Smartphone className="me-2 h-5 w-5" /> {t("web.auth.invite.joinWithApp")}
              </Button>
              <Button
                type="button"
                variant="outline"
                className="h-auto min-h-9 w-full whitespace-normal"
                onClick={() => setPicked("password")}
              >
                {t("web.auth.invite.usePassword")}
              </Button>
            </div>
          ) : path === "app" ? (
            <div className="space-y-4">
              <InviteAppJoin
                token={token}
                invitation={invitation}
                onDisabled={() => {
                  // A restart may have closed enrollment since the lookup.
                  // Keep this invitation usable without spending it again.
                  setLookup({ data: { ...invitation, app_join: false }, pending: false });
                }}
              />
              {invitation.password_join && (
                <Button
                  type="button"
                  variant="link"
                  className="h-auto min-h-9 w-full whitespace-normal"
                  onClick={() => setPicked("password")}
                >
                  {t("web.auth.invite.usePassword")}
                </Button>
              )}
            </div>
          ) : createdUsername ? (
            <div role="status" className="space-y-4">
              <p>{t("web.auth.invite.created", { username: createdUsername })}</p>
              <Button asChild className="w-full">
                <Link to="/login">{t("web.auth.signIn")}</Link>
              </Button>
            </div>
          ) : (
            <>
              {!invitation.acceptance_available && (
                <p role="alert" className="mb-4">
                  {t("web.auth.invite.profileUnavailable")}
                </p>
              )}
              {localLoginDisabled && (
                <p role="alert" className="mb-4">
                  {invitation.inviter_name
                    ? t("web.auth.invite.localLoginDisabled", { inviter: invitation.inviter_name })
                    : t("web.auth.invite.localLoginDisabledNoInviter")}
                </p>
              )}
              {refusal && (
                <p role="alert" className="mb-4">
                  {refusal}
                </p>
              )}
              {recovery && (
                <div role="alert" className="mb-4 space-y-3">
                  <p>{t("web.auth.invite.recovery")}</p>
                  <Button type="button" variant="outline" onClick={reloadLookup}>
                    {t("web.auth.invite.reload")}
                  </Button>
                </div>
              )}
              <form onSubmit={handleSubmit} className="space-y-4">
                <div className="space-y-2">
                  <Label htmlFor="invite-email">{t("web.auth.email")}</Label>
                  {invitation.email_required ? (
                    <>
                      <Input
                        id="invite-email"
                        type="email"
                        value={email}
                        onChange={(e) => {
                          setEmail(e.target.value);
                          if (emailError) setEmailError("");
                        }}
                        disabled={submitting}
                        autoComplete="email"
                        placeholder={t("web.auth.invite.emailPlaceholder")}
                        aria-invalid={emailError ? true : undefined}
                        aria-describedby={emailError ? "invite-email-error" : undefined}
                        autoFocus={!appLink}
                        required
                      />
                      {emailError && (
                        <p id="invite-email-error" className="text-destructive text-xs">
                          {emailError}
                        </p>
                      )}
                    </>
                  ) : (
                    <Input id="invite-email" value={invitation.email} readOnly disabled />
                  )}
                </div>
                <div className="space-y-2">
                  <Label htmlFor="invite-password">{t("web.auth.password")}</Label>
                  <p className="text-muted-foreground text-xs">{newPasswordHint(passwordPolicy)}</p>
                  <PasswordInput
                    id="invite-password"
                    value={password}
                    onChange={(e) => {
                      setPassword(e.target.value);
                      if (passwordError) setPasswordError("");
                    }}
                    aria-invalid={passwordError ? true : undefined}
                    aria-describedby={passwordError ? "invite-password-error" : undefined}
                    disabled={submitting}
                    autoComplete="new-password"
                    // On mobile, focusing here pops the keyboard over the
                    // open-in-app button — the primary action when it's shown.
                    // A link invitation focuses the email field instead.
                    autoFocus={!appLink && !invitation.email_required}
                    required
                  />
                  {passwordError && (
                    <p id="invite-password-error" role="alert" className="text-destructive text-xs">
                      {passwordError}
                    </p>
                  )}
                </div>
                <div className="space-y-2">
                  <Label htmlFor="invite-confirm-password">{t("web.auth.confirmPassword")}</Label>
                  <PasswordInput
                    id="invite-confirm-password"
                    value={confirmPassword}
                    onChange={(e) => setConfirmPassword(e.target.value)}
                    disabled={submitting}
                    autoComplete="new-password"
                    aria-invalid={mismatched ? true : undefined}
                    aria-describedby={mismatched ? "invite-confirm-password-error" : undefined}
                    required
                  />
                  {mismatched && (
                    <p id="invite-confirm-password-error" className="text-destructive text-xs">
                      {t("web.auth.passwordRules.mismatch")}
                    </p>
                  )}
                </div>
                <Button
                  type="submit"
                  className="w-full"
                  disabled={
                    submitting || recovery || localLoginDisabled || !invitation.acceptance_available
                  }
                >
                  {submitting
                    ? t("web.auth.passwordRules.creatingAccount")
                    : t("web.auth.createAccount")}
                </Button>
              </form>
              {appJoin && !submitting && !recovery && !localLoginDisabled && (
                <Button
                  type="button"
                  variant="link"
                  className="mt-2 h-auto min-h-9 w-full whitespace-normal"
                  onClick={() => setPicked("app")}
                >
                  {t("web.auth.invite.joinWithAppInstead")}
                </Button>
              )}
            </>
          )}
          <p className="text-muted-foreground mt-4 text-center text-sm">
            {t("web.auth.invite.alreadySetUp", {
              link: (chunks) => (
                <Link to="/login" className="text-foreground underline hover:no-underline">
                  {chunks}
                </Link>
              ),
            })}
          </p>
        </CardContent>
      </Card>
    </div>
  );
}
