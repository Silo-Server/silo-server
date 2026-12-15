import { useState, type FormEvent } from "react";
import { toast } from "sonner";

import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useAddAccountPassword, usePasswordPolicy } from "@/hooks/queries/account";
import { useT } from "@/i18n";
import {
  newPasswordPolicyProblem,
  newPasswordRuleHint,
  passwordErrorMessage,
} from "@/lib/newPassword";

/** "Set a password" for an account that has none (the capability's
 * add_password): a new password twice, no current one, and nothing else is
 * signed out. On success the capability refetches and the page shows the
 * change form instead. */
export function AddAccountPasswordForm() {
  const t = useT();
  const passwordPolicy = usePasswordPolicy();
  const ruleHint = newPasswordRuleHint(passwordPolicy);
  const addPassword = useAddAccountPassword();
  const [newPassword, setNewPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [formError, setFormError] = useState<string | null>(null);

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setFormError(null);
    if (newPassword !== confirmPassword) {
      setFormError(t("web.settings.account.password.error.mismatch"));
      return;
    }
    const ruleProblem = newPasswordPolicyProblem(newPassword, passwordPolicy);
    if (ruleProblem) {
      setFormError(ruleProblem);
      return;
    }
    try {
      await addPassword.mutateAsync({ new_password: newPassword });
      setNewPassword("");
      setConfirmPassword("");
      toast.success(t("web.settings.account.password.added"));
    } catch (error) {
      if (
        error instanceof V2ProblemError &&
        error.status === 409 &&
        error.problemType === "conflict"
      ) {
        // It got a password elsewhere meanwhile. A toast, since the refreshed
        // capability swaps this form for the change form.
        toast.error(t("web.settings.account.password.error.alreadySet"));
        return;
      }
      const failed = t("web.settings.account.password.error.addFailed");
      // A refused password names its rule in the field detail.
      setFormError(
        error instanceof V2ProblemError
          ? passwordErrorMessage(error, failed)
          : v2ErrorText(error, failed),
      );
    }
  }

  return (
    <form className="max-w-md space-y-4" onSubmit={(event) => void handleSubmit(event)}>
      <div className="space-y-2">
        <Label htmlFor="account-add-password">{t("web.settings.account.password.new")}</Label>
        <Input
          id="account-add-password"
          type="password"
          autoComplete="new-password"
          value={newPassword}
          onChange={(event) => setNewPassword(event.target.value)}
          aria-describedby="account-add-password-requirements"
          required
        />
        <p id="account-add-password-requirements" className="text-muted-foreground text-xs">
          {t("web.settings.account.password.requirements", {
            minimum: passwordPolicy.minimum_length,
            minimum_text: passwordPolicy.minimum_length,
            maximum: passwordPolicy.maximum_bytes,
          })}
          {ruleHint ? <> {ruleHint}</> : null}
        </p>
      </div>

      <div className="space-y-2">
        <Label htmlFor="account-add-password-confirm">
          {t("web.settings.account.password.confirm")}
        </Label>
        <Input
          id="account-add-password-confirm"
          type="password"
          autoComplete="new-password"
          value={confirmPassword}
          onChange={(event) => setConfirmPassword(event.target.value)}
          required
        />
      </div>

      {formError ? (
        <p className="text-destructive text-sm" role="alert">
          {formError}
        </p>
      ) : null}

      <Button type="submit" disabled={addPassword.isPending}>
        {addPassword.isPending
          ? t("web.settings.account.password.adding")
          : t("web.settings.account.password.add")}
      </Button>
    </form>
  );
}
