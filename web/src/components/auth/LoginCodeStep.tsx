import { useEffect, useRef } from "react";
import { sessionFromTokenPair } from "@/api/v2/account";
import { v2, V2ProblemError } from "@/api/v2/request";
import { AuthBackground } from "@/components/auth/AuthBackground";
import { AuthLanguagePicker } from "@/components/auth/AuthLanguagePicker";
import { SecondFactorStep } from "@/components/auth/SecondFactorStep";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { useServerBranding } from "@/hooks/useServerBranding";
import { useT } from "@/i18n";
import { hasArabicScript } from "@/lib/direction";
import type { SecondFactorAnswer } from "@/lib/secondFactor";

/** A right password that waits for its code. */
export type PendingCode = { challenge: string; methods: readonly string[]; expires_at?: string };

/** The sign-in page after the password, for an account with two-step sign-in. */
export function LoginCodeStep({
  pending,
  refusalText,
  onSignedIn,
  onLeave,
}: {
  pending: PendingCode;
  /** Why the account may not sign in at all, or null for any other problem. */
  refusalText: (problemType: string) => string | null;
  onSignedIn: (session: ReturnType<typeof sessionFromTokenPair>) => Promise<void>;
  /** Back to the password, with the reason when it wasn't the person's own choice. */
  onLeave: (reason: string | null) => void;
}) {
  const t = useT();
  const { serverName } = useServerBranding();
  const lifetime = useRef<AbortController | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    lifetime.current = controller;
    return () => controller.abort();
  }, []);

  async function answer(code: SecondFactorAnswer) {
    const signal = lifetime.current?.signal;
    let session;
    try {
      session = sessionFromTokenPair(
        await v2("POST /api/v2/auth/login/second-factor", {
          body: { challenge: pending.challenge, ...code },
          signal,
        }),
      );
    } catch (error) {
      // Back at the password form: this answer no longer matters.
      if (signal?.aborted) return;
      const problemType = error instanceof V2ProblemError ? error.problemType : "";
      const reason =
        problemType === "challenge_invalid"
          ? t("web.auth.secondFactor.startAgain")
          : refusalText(problemType);
      if (!reason) throw error;
      onLeave(reason);
      return;
    }
    if (!signal?.aborted) await onSignedIn(session);
  }

  return (
    <main className="auth-shell">
      <AuthBackground />
      <AuthLanguagePicker />
      <Card className="auth-card glass panel-border w-full max-w-md border-0">
        <CardHeader>
          <CardTitle
            className="text-3xl font-extrabold tracking-[-0.04em]"
            data-cursive={hasArabicScript(serverName) || undefined}
          >
            {serverName}
          </CardTitle>
          <h1 className="mt-2 text-lg font-semibold">{t("web.auth.secondFactor.title")}</h1>
        </CardHeader>
        <CardContent>
          <SecondFactorStep
            methods={pending.methods}
            expiresAt={pending.expires_at}
            onAnswer={answer}
            onCancel={() => onLeave(null)}
          />
        </CardContent>
      </Card>
    </main>
  );
}
