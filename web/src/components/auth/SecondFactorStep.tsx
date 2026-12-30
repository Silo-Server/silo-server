import { useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import { LostBothHelp } from "@/components/auth/LostBothHelp";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useT } from "@/i18n";
import {
  compactCode,
  isTotpCode,
  secondFactorErrorText,
  stepEndText,
  type SecondFactorAnswer,
  type SecondFactorMethod,
} from "@/lib/secondFactor";

/**
 * Asks for the second step of two-step sign-in: the 6-digit code of the
 * authenticator app, or a recovery code. `onAnswer` sends it; a rejection keeps
 * the step open and says what to do. The caller handles an ended step
 * (`challenge_invalid`) itself by resolving and showing something else.
 */
export function SecondFactorStep({
  methods,
  expiresAt,
  onAnswer,
  onCancel,
  cancelLabel,
  recoveryHelp,
  error,
}: {
  /** What the account can answer with; a kind this page doesn't know is ignored. */
  methods: readonly string[];
  /** When the step ends, as the server sent it. */
  expiresAt?: string;
  onAnswer: (answer: SecondFactorAnswer) => Promise<void>;
  /** Leaves the step; it also works while an answer is being checked. */
  onCancel?: () => void;
  /** The leave button's text; "Back to sign-in" when left out. */
  cancelLabel?: string;
  /** What else helps a person who lost their phone, below the recovery code. */
  recoveryHelp?: ReactNode;
  /** Something the caller has to say, until the next answer. */
  error?: string | null;
}) {
  const t = useT();
  const hasTotp = methods.includes("totp");
  const hasRecovery = methods.includes("recovery_code");
  const [chosen, setChosen] = useState<SecondFactorMethod>("totp");
  const method: SecondFactorMethod =
    hasTotp && (chosen === "totp" || !hasRecovery) ? "totp" : "recovery_code";
  const [code, setCode] = useState("");
  const [problem, setProblem] = useState<string | null>(null);
  const [answered, setAnswered] = useState(false);
  const [checking, setChecking] = useState(false);
  const busy = useRef(false);
  const input = useRef<HTMLInputElement>(null);
  const [end] = useState(() => stepEndText(expiresAt));
  const id = useId();
  const shownError = problem ?? (answered ? null : error) ?? null;

  useEffect(() => {
    input.current?.focus();
  }, [method]);

  function refuse(text: string) {
    setProblem(text);
    input.current?.focus();
    input.current?.select();
  }

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (busy.current) return;
    const compact = compactCode(code);
    if (method === "totp" && !isTotpCode(compact)) {
      refuse(t("web.auth.secondFactor.error.totpFormat"));
      return;
    }
    if (compact === "") {
      refuse(t("web.auth.secondFactor.error.recoveryEmpty"));
      return;
    }
    busy.current = true;
    setChecking(true);
    setAnswered(true);
    setProblem(null);
    try {
      await onAnswer({ method, code: compact });
    } catch (failure) {
      refuse(secondFactorErrorText(failure, method, methods));
    } finally {
      busy.current = false;
      setChecking(false);
    }
  }

  function switchMethod(next: SecondFactorMethod) {
    setChosen(next);
    setCode("");
    setProblem(null);
    setAnswered(true);
  }

  const leave = onCancel ? (
    <Button type="button" variant="ghost" className="w-full" onClick={onCancel}>
      {cancelLabel ?? t("web.auth.secondFactor.backToSignIn")}
    </Button>
  ) : null;

  if (!hasTotp && !hasRecovery) {
    return (
      <div className="space-y-4">
        <p role="alert" className="text-sm">
          {t("web.auth.secondFactor.noMethod")}
        </p>
        <p className="text-muted-foreground text-xs leading-relaxed">
          <LostBothHelp />
        </p>
        {leave}
      </div>
    );
  }

  const totp = method === "totp";
  return (
    <form onSubmit={(event) => void submit(event)} className="space-y-4" noValidate>
      <div className="space-y-2">
        <Label htmlFor={`${id}-code`}>
          {t(totp ? "web.auth.secondFactor.totp.label" : "web.auth.secondFactor.recovery.label")}
        </Label>
        <Input
          // A new field per kind, so the phone's keyboard and code suggestions follow.
          key={method}
          ref={input}
          id={`${id}-code`}
          name={totp ? "one-time-code" : "recovery-code"}
          value={code}
          onChange={(event) => {
            setCode(event.target.value);
            setProblem(null);
          }}
          dir="ltr"
          className="font-mono text-base tracking-[0.12em]"
          inputMode={totp ? "numeric" : "text"}
          autoComplete={totp ? "one-time-code" : "off"}
          autoCapitalize={totp ? "off" : "characters"}
          autoCorrect="off"
          spellCheck={false}
          aria-invalid={shownError ? true : undefined}
          aria-describedby={shownError ? `${id}-error ${id}-hint` : `${id}-hint`}
          required
        />
        {shownError ? (
          <p id={`${id}-error`} role="alert" className="text-destructive text-sm">
            {shownError}
          </p>
        ) : null}
        <p id={`${id}-hint`} className="text-muted-foreground text-xs leading-relaxed">
          {t(totp ? "web.auth.secondFactor.totp.hint" : "web.auth.secondFactor.recovery.hint")}
        </p>
        {/* Someone with an app and codes left finds this one step further, at the recovery code. */}
        {totp && hasRecovery ? null : (
          <div className="text-muted-foreground space-y-2 text-xs leading-relaxed">
            {recoveryHelp ? <p>{recoveryHelp}</p> : null}
            <p>
              <LostBothHelp />
            </p>
          </div>
        )}
      </div>
      <div className="space-y-2">
        <Button type="submit" className="w-full" disabled={checking}>
          {checking ? t("web.auth.secondFactor.checking") : t("web.ui.continue")}
        </Button>
        {hasTotp && hasRecovery ? (
          <Button
            type="button"
            variant="outline"
            className="h-auto min-h-9 w-full whitespace-normal"
            disabled={checking}
            onClick={() => switchMethod(totp ? "recovery_code" : "totp")}
          >
            {t(totp ? "web.auth.secondFactor.useRecovery" : "web.auth.secondFactor.useApp")}
          </Button>
        ) : null}
        {leave}
      </div>
      {end ? (
        <p className="text-muted-foreground text-center text-xs">
          {t("web.auth.secondFactor.expires", { time: end })}
        </p>
      ) : null}
    </form>
  );
}
