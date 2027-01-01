import { useId, useState } from "react";
import type { ReactNode } from "react";

import { captureSessionIdentity, isSessionIdentityCurrent } from "@/api/client";
import { v2ErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { usePasswordPolicy } from "@/hooks/queries/account";
import { createProfile } from "@/hooks/queries/profiles";
import { useAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";
import { invalidEmailMessage, isValidEmail } from "@/lib/email";
import {
  newPasswordFieldProblem,
  newPasswordHint,
  passwordErrorMessage,
  refusedPasswordMember,
} from "@/lib/newPassword";

import { SetupForm, SetupHeading, SetupPage } from "./SetupFrame";

function Field({
  label,
  hint,
  error,
  children,
}: {
  label: string;
  hint?: string;
  error?: string;
  children: (props: {
    id: string;
    "aria-invalid": true | undefined;
    "aria-describedby": string | undefined;
  }) => ReactNode;
}) {
  const id = useId();
  const describedBy = [hint ? `${id}-hint` : "", error ? `${id}-error` : ""].filter(Boolean);
  return (
    <div className="setup-field">
      <Label htmlFor={id}>{label}</Label>
      {children({
        id,
        "aria-invalid": error ? true : undefined,
        "aria-describedby": describedBy.length > 0 ? describedBy.join(" ") : undefined,
      })}
      {hint ? (
        <p id={`${id}-hint`} className="text-muted-foreground text-xs">
          {hint}
        </p>
      ) : null}
      {error ? (
        <p id={`${id}-error`} role="alert" className="text-destructive text-xs">
          {error}
        </p>
      ) : null}
    </div>
  );
}

/** Creates the server's first account, with its main profile. */
export function AccountScreen() {
  const t = useT();
  const { setupInitialUser } = useAuth();
  const policy = usePasswordPolicy();
  const [username, setUsername] = useState("");
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [errors, setErrors] = useState<{
    username?: string;
    email?: string;
    password?: string;
    confirm?: string;
    form?: string;
  }>({});

  async function submit() {
    const problem = newPasswordFieldProblem(password, confirm, policy);
    const next = {
      username: username.trim() === "" ? t("web.auth.invite.usernameRequired") : undefined,
      email: isValidEmail(email) ? undefined : invalidEmailMessage(),
      password: problem?.field === "password" ? problem.message : undefined,
      confirm:
        problem?.field === "confirmation" ? t("web.setup.account.passwordMismatch") : undefined,
    };
    setErrors(next);
    if (next.username || next.email || next.password || next.confirm) return;
    setBusy(true);
    try {
      // Stays busy: this screen goes away as soon as the account exists.
      await setupInitialUser(username, email, password);
    } catch (err) {
      setBusy(false);
      const message = passwordErrorMessage(err, t("web.setup.account.createFailed"));
      setErrors(refusedPasswordMember(err, "password") ? { password: message } : { form: message });
    }
  }

  const filled = [username, email, password, confirm].filter((value) => value.trim() !== "");

  return (
    <SetupPage step="account" words={[username]} progress={filled.length / 4}>
      <SetupHeading title={t("web.setup.account.title")} lede={t("web.setup.account.lede")} />
      <SetupForm
        busy={busy}
        onSubmit={() => void submit()}
        actions={
          <Button type="submit" size="lg" disabled={busy}>
            {busy ? t("web.setup.account.creating") : t("web.auth.createAccount")}
          </Button>
        }
      >
        <div className="setup-fields">
          <Field label={t("web.auth.username")} error={errors.username}>
            {(props) => (
              <Input
                {...props}
                value={username}
                onChange={(event) => {
                  setUsername(event.target.value);
                  setErrors((prev) => ({ ...prev, username: undefined }));
                }}
                autoComplete="username"
                autoFocus
                required
              />
            )}
          </Field>
          <Field label={t("web.auth.email")} error={errors.email}>
            {(props) => (
              <Input
                {...props}
                type="email"
                value={email}
                onChange={(event) => {
                  setEmail(event.target.value);
                  setErrors((prev) => ({ ...prev, email: undefined }));
                }}
                autoComplete="email"
                required
              />
            )}
          </Field>
          <Field
            label={t("web.auth.password")}
            hint={newPasswordHint(policy)}
            error={errors.password}
          >
            {(props) => (
              <Input
                {...props}
                type="password"
                value={password}
                onChange={(event) => {
                  setPassword(event.target.value);
                  // A mismatch can be corrected here too.
                  setErrors((prev) => ({ ...prev, password: undefined, confirm: undefined }));
                }}
                autoComplete="new-password"
                required
              />
            )}
          </Field>
          <Field label={t("web.auth.confirmPassword")} error={errors.confirm}>
            {(props) => (
              <Input
                {...props}
                type="password"
                value={confirm}
                onChange={(event) => {
                  setConfirm(event.target.value);
                  setErrors((prev) => ({ ...prev, confirm: undefined }));
                }}
                autoComplete="new-password"
                required
              />
            )}
          </Field>
        </div>
        {errors.form ? (
          <p role="alert" className="text-destructive text-sm">
            {errors.form}
          </p>
        ) : null}
      </SetupForm>
    </SetupPage>
  );
}

/** An account made through the API can lack the profile setup acts as. */
export function CreateProfileScreen({ onCreated }: { onCreated: () => void }) {
  const t = useT();
  const { user, selectProfile } = useAuth();
  const [name, setName] = useState(user?.username ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  async function submit() {
    setBusy(true);
    setError(undefined);
    const session = captureSessionIdentity();
    try {
      const created = await createProfile({ name: name.trim() || (user?.username ?? "") });
      // Another account signed in meanwhile: this profile isn't its own.
      if (!isSessionIdentityCurrent(session)) return;
      selectProfile(created);
      onCreated();
    } catch (err) {
      setBusy(false);
      setError(v2ErrorText(err, t("web.setup.account.createProfileFailed")));
    }
  }

  return (
    <SetupPage step="account" words={[name]}>
      <SetupHeading
        title={t("web.setup.account.profileTitle")}
        lede={t("web.setup.account.profileLede")}
      />
      <SetupForm
        busy={busy}
        onSubmit={() => void submit()}
        actions={
          <Button type="submit" size="lg" disabled={busy}>
            {busy ? t("web.setup.account.creating") : t("web.setup.account.profileSubmit")}
          </Button>
        }
      >
        <Field label={t("web.setup.account.profileName")} error={error}>
          {(props) => (
            <Input
              {...props}
              value={name}
              onChange={(event) => setName(event.target.value)}
              autoFocus
            />
          )}
        </Field>
      </SetupForm>
    </SetupPage>
  );
}
