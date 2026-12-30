import { useId, useRef, useState, type FormEvent, type ReactNode } from "react";

import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { SecondFactorStep } from "@/components/auth/SecondFactorStep";
import { PasswordInput } from "@/components/PasswordInput";
import { Button } from "@/components/ui/button";
import { DialogFooter } from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import { useT, type Translate } from "@/i18n";
import {
  refusesMember,
  secondFactorChallenge,
  tooManyTriesText,
  type SecondFactorAnswer,
} from "@/lib/secondFactor";

/** What an account proves before its own two-step sign-in changes. */
export type ChangeProof = { current_password: string; second_factor?: SecondFactorAnswer };

function passwordErrorText(t: Translate, error: unknown): string {
  if (refusesMember(error, "body.current_password")) {
    return t("web.settings.twoStep.error.wrongPassword");
  }
  if (error instanceof V2ProblemError) {
    if (error.status === 429) return tooManyTriesText(error.retryAfterSeconds);
    if (error.problemType === "capability_disabled") {
      return t("web.settings.twoStep.error.unavailable");
    }
    if (error.problemType === "conflict") return t("web.settings.twoStep.explain.noPassword");
  }
  return v2ErrorText(error, t("web.settings.twoStep.error.failed"));
}

/**
 * Asks for the account's password and, when the server then wants one, a code;
 * `run` gets both and does the change. A code is asked for only after the
 * password was right, so nobody spends one on a mistyped password.
 */
export function PasswordAndCode({
  run,
  submitLabel,
  passwordless = false,
  destructive = false,
  disabled = false,
  notice,
  children,
  onCancel,
}: {
  run: (proof: ChangeProof) => Promise<void>;
  submitLabel: string;
  /** The account has no password to ask for; `run` gets an empty one. */
  passwordless?: boolean;
  destructive?: boolean;
  /** Something above isn't ready yet. */
  disabled?: boolean;
  /** Why the person is back here, until they try again. */
  notice?: string | null;
  /** What the change does, above the password. */
  children?: ReactNode;
  onCancel: () => void;
}) {
  const t = useT();
  const id = useId();
  const [password, setPassword] = useState("");
  const [methods, setMethods] = useState<readonly string[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [tried, setTried] = useState(false);
  const [working, setWorking] = useState(false);
  const busy = useRef(false);
  const input = useRef<HTMLInputElement>(null);
  const shownError = error ?? (tried ? null : notice) ?? null;

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (busy.current || disabled) return;
    busy.current = true;
    setWorking(true);
    setTried(true);
    setError(null);
    try {
      await run({ current_password: password });
    } catch (failure) {
      const step = secondFactorChallenge(failure);
      if (step) {
        setMethods(step.methods);
        return;
      }
      setError(passwordErrorText(t, failure));
      input.current?.focus();
    } finally {
      busy.current = false;
      setWorking(false);
    }
  }

  if (methods) {
    return (
      <SecondFactorStep
        methods={methods}
        cancelLabel={t("common.cancel")}
        onCancel={onCancel}
        onAnswer={async (answer) => {
          try {
            await run({ current_password: password, second_factor: answer });
          } catch (failure) {
            // The password was changed elsewhere in the meantime.
            if (!refusesMember(failure, "body.current_password")) throw failure;
            setMethods(null);
            setError(passwordErrorText(t, failure));
          }
        }}
      />
    );
  }

  return (
    <form onSubmit={(event) => void submit(event)} className="space-y-4">
      {children}
      <div className="space-y-2">
        {passwordless ? null : (
          <>
            <Label htmlFor={`${id}-password`}>{t("web.settings.account.password.current")}</Label>
            <PasswordInput
              ref={input}
              id={`${id}-password`}
              autoComplete="current-password"
              value={password}
              onChange={(event) => {
                setPassword(event.target.value);
                setError(null);
              }}
              aria-invalid={error ? true : undefined}
              aria-describedby={shownError ? `${id}-error` : undefined}
              required
            />
          </>
        )}
        {shownError ? (
          <p id={`${id}-error`} role="alert" className="text-destructive text-sm">
            {shownError}
          </p>
        ) : null}
      </div>
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onCancel}>
          {t("common.cancel")}
        </Button>
        <Button
          type="submit"
          variant={destructive ? "destructive" : "default"}
          disabled={working || disabled}
        >
          {working ? t("web.auth.secondFactor.checking") : submitLabel}
        </Button>
      </DialogFooter>
    </form>
  );
}
