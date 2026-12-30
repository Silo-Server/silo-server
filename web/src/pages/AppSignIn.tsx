import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { useSearchParams } from "react-router";
import { v2, V2ProblemError, v2ErrorText, type V2Result } from "@/api/v2/request";
import { AuthCard } from "@/components/auth/AuthCard";
import { SecondFactorStep } from "@/components/auth/SecondFactorStep";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { PasswordInput } from "@/components/PasswordInput";
import { useAuth } from "@/hooks/useAuth";
import { useUnmountSignal } from "@/hooks/useUnmountSignal";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useT } from "@/i18n";
import { appPasswordRefusalText, leaveForProvider } from "@/lib/externalSignIn";
import { secondFactorChallenge, type SecondFactorAnswer } from "@/lib/secondFactor";

type Page = V2Result<"GET /api/v2/auth/app-sign-in/{flow}">;

type View =
  | { step: "loading" | "unreachable" | "ended" | "account" | "password" }
  | {
      step: "code";
      /** The password's challenge; absent when the browser's own account continues. */
      challenge?: string;
      methods: readonly string[];
      expiresAt?: string;
    }
  | { step: "done"; redirectUrl: string; canceled: boolean };

const problemTypeOf = (error: unknown) =>
  error instanceof V2ProblemError ? error.problemType : "";

/** The code step, whose answers stop counting once it is left. */
function AppCodeStep({
  onAnswer,
  ...step
}: {
  methods: readonly string[];
  expiresAt?: string;
  onAnswer: (answer: SecondFactorAnswer, signal: AbortSignal | undefined) => Promise<void>;
  onCancel: () => void;
}) {
  const t = useT();
  const unmountSignal = useUnmountSignal();
  return (
    <SecondFactorStep
      {...step}
      recoveryHelp={t("web.auth.appSignIn.lostPhone")}
      onAnswer={(answer) => onAnswer(answer, unmountSignal())}
    />
  );
}

/**
 * Signs an app in: a released app that cannot ask for two-step sign-in itself
 * opens this page in the system browser. The page proves who the person is and
 * sends the browser back to the app; it never signs this browser in or out.
 * See "Signing an app in on the server's page" in docs/auth-api.md.
 */
export default function AppSignIn() {
  const t = useT();
  const [searchParams] = useSearchParams();
  const flow = searchParams.get("flow") ?? "";
  const { user, loading: sessionLoading, isImpersonating } = useAuth();
  const [page, setPage] = useState<Page | null>(null);
  const [view, setView] = useState<View>({ step: flow ? "loading" : "ended" });
  const [notice, setNotice] = useState<string | null>(null);
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const working = useRef(false);
  const [attempt, setAttempt] = useState(0);
  useDocumentTitle(t("web.auth.appSignIn.documentTitle"));

  useEffect(() => {
    if (!flow) return;
    const controller = new AbortController();
    v2("GET /api/v2/auth/app-sign-in/{flow}", { path: { flow }, signal: controller.signal }).then(
      (opened) => {
        if (controller.signal.aborted) return;
        setPage(opened);
        setView({ step: opened.choose_account ? "password" : "account" });
      },
      (error: unknown) => {
        if (controller.signal.aborted) return;
        setView({ step: problemTypeOf(error) === "not_found" ? "ended" : "unreachable" });
      },
    );
    return () => controller.abort();
  }, [flow, attempt]);

  const finish = useCallback((redirectUrl: string, canceled = false) => {
    setPassword("");
    setNotice(null);
    // Some browsers open an app only from a tap, so the page keeps a button.
    setView({ step: "done", redirectUrl, canceled });
    leaveForProvider(redirectUrl);
  }, []);

  const askForPassword = useCallback((text: string | null) => {
    setPassword("");
    setNotice(text);
    setView({ step: "password" });
  }, []);

  /** Runs one step at a time; a sign-in that is over ends the page whatever the step. */
  async function run(step: () => Promise<void>, failed: (error: unknown) => void) {
    if (working.current) return;
    working.current = true;
    setBusy(true);
    setNotice(null);
    try {
      await step();
    } catch (error) {
      if (problemTypeOf(error) === "not_found") setView({ step: "ended" });
      else failed(error);
    } finally {
      working.current = false;
      setBusy(false);
    }
  }

  function askForCode(error: unknown): boolean {
    const required = secondFactorChallenge(error);
    if (!required) return false;
    setPassword("");
    setView({
      step: "code",
      challenge: required.challenge,
      methods: required.methods,
      expiresAt: required.expires_at,
    });
    return true;
  }

  function submitPassword(event: FormEvent) {
    event.preventDefault();
    void run(
      async () => {
        const { redirect_url } = await v2("POST /api/v2/auth/app-sign-in/{flow}/password", {
          path: { flow },
          body: { username: username.trim(), password },
        });
        finish(redirect_url);
      },
      (error) => {
        if (!askForCode(error)) setNotice(appPasswordRefusalText(error));
      },
    );
  }

  /** The browser's session cannot sign the app in; the password always can. */
  function accountRefused(error: unknown): boolean {
    const refused =
      error instanceof V2ProblemError &&
      (error.status === 401 || error.problemType === "permission_denied");
    if (refused) askForPassword(t("web.auth.appSignIn.enterPassword"));
    return refused;
  }

  function continueAsUser() {
    void run(
      async () => {
        const { redirect_url } = await v2("POST /api/v2/auth/app-sign-in/{flow}/continue", {
          path: { flow },
          body: {},
        });
        finish(redirect_url);
      },
      (error) => {
        if (!askForCode(error) && !accountRefused(error)) {
          setNotice(v2ErrorText(error, t("web.auth.appSignIn.failed")));
        }
      },
    );
  }

  async function answerCode(
    challenge: string | undefined,
    answer: SecondFactorAnswer,
    signal: AbortSignal | undefined,
  ) {
    try {
      const { redirect_url } = challenge
        ? await v2("POST /api/v2/auth/app-sign-in/{flow}/second-factor", {
            path: { flow },
            body: { challenge, ...answer },
            signal,
          })
        : await v2("POST /api/v2/auth/app-sign-in/{flow}/continue", {
            path: { flow },
            body: { second_factor: answer },
            signal,
          });
      // Left while the code was being checked: the person called it off.
      if (!signal?.aborted) finish(redirect_url);
    } catch (error) {
      if (signal?.aborted) return;
      const type = problemTypeOf(error);
      if (type === "not_found") setView({ step: "ended" });
      else if (type === "challenge_invalid") {
        askForPassword(t("web.auth.secondFactor.startAgain"));
      } else if (challenge) {
        if (type === "" || type === "validation_failed" || type === "rate_limited") throw error;
        askForPassword(appPasswordRefusalText(error));
      } else if (!accountRefused(error)) throw error;
    }
  }

  function cancel() {
    void run(
      async () => {
        const { redirect_url } = await v2("POST /api/v2/auth/app-sign-in/{flow}/cancel", {
          path: { flow },
        });
        finish(redirect_url, true);
      },
      (error) => setNotice(v2ErrorText(error, t("web.auth.appSignIn.failed"))),
    );
  }

  if (view.step === "loading" || (view.step === "account" && sessionLoading)) {
    return (
      <div className="auth-shell">
        <div
          className="border-primary h-8 w-8 animate-spin rounded-full border-b-2"
          role="status"
          aria-label={t("web.auth.appSignIn.loading")}
        />
      </div>
    );
  }
  if (view.step === "ended") {
    return (
      <AuthCard title={t("web.auth.appSignIn.endedTitle")}>
        <p className="text-sm">{t("web.auth.appSignIn.ended")}</p>
      </AuthCard>
    );
  }
  if (view.step === "unreachable") {
    return (
      <AuthCard title={t("web.auth.appSignIn.documentTitle")}>
        <div className="space-y-4">
          <p className="text-sm" role="alert">
            {t("web.auth.appSignIn.loadFailed")}
          </p>
          <Button
            className="w-full"
            onClick={() => {
              setView({ step: "loading" });
              setAttempt((count) => count + 1);
            }}
          >
            {t("common.tryAgain")}
          </Button>
        </div>
      </AuthCard>
    );
  }
  if (view.step === "done") {
    return (
      <AuthCard title={t("web.auth.appSignIn.doneTitle")}>
        <div className="space-y-4">
          <p className="text-sm" role="status">
            {t(view.canceled ? "web.auth.appSignIn.canceled" : "web.auth.appSignIn.done")}
          </p>
          <Button asChild className="w-full">
            <a href={view.redirectUrl}>{t("web.auth.appSignIn.openApp")}</a>
          </Button>
        </div>
      </AuthCard>
    );
  }

  const server = page?.server_name ?? "";
  if (view.step === "code") {
    const { challenge } = view;
    return (
      <AuthCard eyebrow={server} title={t("web.auth.appSignIn.stepTitle")}>
        <AppCodeStep
          key={challenge ?? "account"}
          methods={view.methods}
          expiresAt={view.expiresAt}
          onAnswer={(answer, signal) => answerCode(challenge, answer, signal)}
          onCancel={() => {
            setNotice(null);
            setView({ step: challenge ? "password" : "account" });
          }}
        />
      </AuthCard>
    );
  }

  const account = view.step === "account" && user && !isImpersonating ? user : null;
  return (
    <AuthCard
      title={t("web.auth.appSignIn.title", { server })}
      description={t("web.auth.appSignIn.description")}
    >
      <div className="space-y-4">
        {notice ? (
          <p role="alert" className="text-destructive text-sm">
            {notice}
          </p>
        ) : null}
        {account ? (
          <>
            <p className="text-sm">
              {t("web.auth.appSignIn.signedInAs", {
                username: account.username,
                name: (chunks) => <span className="font-medium">{chunks}</span>,
              })}
            </p>
            <Button
              className="h-auto min-h-9 w-full whitespace-normal"
              disabled={busy}
              onClick={continueAsUser}
            >
              {t("web.auth.appSignIn.continueAs", { username: account.username })}
            </Button>
            <Button
              variant="outline"
              className="h-auto min-h-9 w-full whitespace-normal"
              disabled={busy}
              onClick={() => askForPassword(null)}
            >
              {t("web.auth.appSignIn.differentAccount")}
            </Button>
          </>
        ) : (
          <form onSubmit={submitPassword} className="space-y-4">
            <div className="space-y-2">
              <Label htmlFor="username">{t("web.auth.username")}</Label>
              <Input
                id="username"
                value={username}
                onChange={(event) => setUsername(event.target.value)}
                autoComplete="username"
                autoCapitalize="none"
                autoFocus
                required
              />
            </div>
            <div className="space-y-2">
              <Label htmlFor="password">{t("web.auth.password")}</Label>
              <PasswordInput
                id="password"
                value={password}
                onChange={(event) => setPassword(event.target.value)}
                autoComplete="current-password"
                required
              />
            </div>
            <Button type="submit" className="w-full" disabled={busy}>
              {t(busy ? "web.auth.login.signingIn" : "web.auth.signIn")}
            </Button>
          </form>
        )}
        <Button
          type="button"
          variant="ghost"
          className="h-auto min-h-9 w-full whitespace-normal"
          disabled={busy}
          onClick={cancel}
        >
          {t("web.auth.appSignIn.cancel")}
        </Button>
      </div>
    </AuthCard>
  );
}
