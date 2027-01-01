import { useId, useRef, useState, type FormEvent } from "react";
import { useQueryClient } from "@tanstack/react-query";
import QRCode from "react-qr-code";
import { Copy } from "lucide-react";
import { toast } from "sonner";

import { V2ProblemError, v2ErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import {
  rereadAccountSecondFactor,
  useAccountApiKeys,
  useBeginTOTPEnrollment,
  useConfirmTOTPEnrollment,
  type AccountSecondFactor,
  type TOTPEnrollment,
} from "@/hooks/queries/secondFactor";
import { useT, type MessageKey } from "@/i18n";
import { copyTextToClipboard } from "@/lib/clipboard";
import { formatDate } from "@/lib/datetime";
import { useAuthProviders } from "@/hooks/queries/authProviders";
import { compactCode, isTotpCode, refusesMember, tooManyTriesText } from "@/lib/secondFactor";
import { KeepCodesGuard } from "./KeepCodesGuard";
import { PasswordAndCode } from "./PasswordAndCode";
import { RecoveryCodes } from "./RecoveryCodes";
import { WarningNote } from "./WarningNote";

/** What turning an app on answered; no codes when the answer was lost. */
type ConfirmedApp = { recovery_codes: string[]; sign_ins_ended: boolean };

type ReviewedKeys = { shown: ReadonlySet<string>; remove: string[] };

/** The key in groups of four, as it is typed by hand. */
const grouped = (secret: string) => secret.match(/.{1,4}/g)?.join(" ") ?? secret;

/**
 * Sets up an authenticator app: password, QR code and first code, then the
 * recovery codes. For an account that already has an app it replaces that one,
 * which keeps the recovery codes and signs nobody out.
 */
export function SetUpDialog({
  current,
  appBrowserSignIn,
  onClose,
  onCodesLost,
}: {
  /** The account's state when the dialog opened. */
  current: AccountSecondFactor;
  /** Whether apps that can't ask for a code can sign in through the browser. */
  appBrowserSignIn: boolean;
  onClose: () => void;
  /** It was turned on, but the answer with the recovery codes never arrived. */
  onCodesLost: () => void;
}) {
  const t = useT();
  // Fixed for the dialog's life: the account turns "enrolled" halfway through.
  const [before] = useState(current);
  const replacing = before.enrolled;
  const begin = useBeginTOTPEnrollment();
  const [enrollment, setEnrollment] = useState<TOTPEnrollment | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [codes, setCodes] = useState<{ list: string[]; signedOut: boolean } | null>(null);
  const [finishing, setFinishing] = useState(false);
  const keys = useAccountApiKeys(!replacing);
  const [kept, setKept] = useState<ReadonlySet<string>>(new Set());
  // The keys as they were on the list when the person went on from it.
  const [reviewed, setReviewed] = useState<ReviewedKeys>({ shown: new Set(), remove: [] });

  /** The keys the person chose to remove, or null when there is one they haven't seen. */
  async function reviewedKeysToRemove(): Promise<string[] | null> {
    if (replacing) return [];
    const { data = [] } = await keys.refetch({ throwOnError: true });
    return data.every((key) => reviewed.shown.has(key.id)) ? reviewed.remove : null;
  }

  function startAgain(text: string) {
    setEnrollment(null);
    setNotice(text);
  }

  function finished(result: ConfirmedApp) {
    if (replacing) {
      toast.success(t("web.settings.twoStep.done.replaced"));
      onClose();
    } else if (result.recovery_codes.length === 0) {
      onCodesLost();
    } else {
      setCodes({ list: result.recovery_codes, signedOut: result.sign_ins_ended });
    }
  }

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        // The codes are shown once, and an answer on its way may hold them.
        if (!open && !codes && !finishing) onClose();
      }}
    >
      <KeepCodesGuard holding={codes !== null || (finishing && !replacing)} />
      <DialogContent showCloseButton={!codes}>
        {codes ? (
          <RecoveryCodes
            codes={codes.list}
            onDone={() => {
              toast.success(
                t(
                  codes.signedOut
                    ? "web.settings.twoStep.done.onSignedOut"
                    : "web.settings.twoStep.done.on",
                ),
              );
              onClose();
            }}
          />
        ) : enrollment ? (
          <ConnectApp
            key={enrollment.enrollment_id}
            enrollment={enrollment}
            before={before}
            keysToRemove={reviewedKeysToRemove}
            onBusy={setFinishing}
            onStartAgain={startAgain}
            onFinished={finished}
            onKeysChanged={() => {
              void keys.refetch();
              startAgain(t("web.settings.twoStep.error.keysChanged"));
            }}
          />
        ) : (
          <>
            <DialogHeader>
              <DialogTitle>
                {t(
                  replacing
                    ? "web.settings.twoStep.replaceDialog.title"
                    : "web.settings.twoStep.setUp",
                )}
              </DialogTitle>
              <DialogDescription>
                {t(replacing ? replaceText(before) : "web.settings.twoStep.setup.intro")}
              </DialogDescription>
            </DialogHeader>
            <PasswordAndCode
              submitLabel={t("web.ui.continue")}
              notice={notice}
              disabled={!replacing && !keys.isSuccess}
              onCancel={onClose}
              run={async (proof) => {
                const shown = (keys.data ?? []).map((key) => key.id);
                setReviewed({
                  shown: new Set(shown),
                  remove: shown.filter((keyId) => !kept.has(keyId)),
                });
                setEnrollment(await begin.mutateAsync(proof));
                setNotice(null);
              }}
            >
              {replacing ? null : (
                <>
                  <SetUpEffects appBrowserSignIn={appBrowserSignIn} />
                  {appBrowserSignIn ? null : (
                    <PhoneAppsWarning passwordSignIn={before.password_sign_in} />
                  )}
                  <KeysToRemove keys={keys} kept={kept} onKeptChange={setKept} />
                </>
              )}
            </PasswordAndCode>
          </>
        )}
      </DialogContent>
    </Dialog>
  );
}

/** An account that is on without an app has one the server can't check any more. */
function replaceText(account: AccountSecondFactor): MessageKey {
  const noCodes = account.recovery_codes_remaining === 0;
  if (account.totp) {
    return noCodes
      ? "web.settings.twoStep.replaceDialog.descriptionNoCodes"
      : "web.settings.twoStep.replaceDialog.description";
  }
  return noCodes
    ? "web.settings.twoStep.replaceDialog.descriptionUnreadableNoCodes"
    : "web.settings.twoStep.replaceDialog.descriptionUnreadable";
}

function SetUpEffects({ appBrowserSignIn }: { appBrowserSignIn: boolean }) {
  const t = useT();
  const titleId = useId();
  return (
    <section aria-labelledby={titleId} className="space-y-2 text-sm">
      <h3 id={titleId} className="font-medium">
        {t("web.settings.twoStep.setup.effects")}
      </h3>
      <ul className="text-muted-foreground list-disc space-y-1 ps-5">
        <li>{t("web.settings.twoStep.setup.effectDevices")}</li>
        <li>{t("web.settings.twoStep.setup.effectOtherApps")}</li>
        {appBrowserSignIn ? <li>{t("web.settings.twoStep.setup.effectOldApps")}</li> : null}
        <li>{t("web.settings.twoStep.setup.effectTv")}</li>
      </ul>
    </section>
  );
}

/**
 * An app from before two-step sign-in can't ask for the code, and can't sign in on the server's own
 * page either while the server has no public address. With password sign-in turned off no app takes
 * a password: a break-glass account still has it here, not in the apps.
 */
function PhoneAppsWarning({ passwordSignIn }: { passwordSignIn: boolean }) {
  const t = useT();
  const providers = useAuthProviders().data;
  if (!passwordSignIn || providers?.password_login === false) {
    return <WarningNote>{t("web.settings.twoStep.setup.phoneAppsPasswordOff")}</WarningNote>;
  }
  return <WarningNote>{t("web.settings.twoStep.setup.phoneApps")}</WarningNote>;
}

function KeysToRemove({
  keys,
  kept,
  onKeptChange,
}: {
  keys: ReturnType<typeof useAccountApiKeys>;
  kept: ReadonlySet<string>;
  onKeptChange: (kept: ReadonlySet<string>) => void;
}) {
  const t = useT();
  const id = useId();
  if (keys.isPending) {
    return (
      <div role="status" aria-label={t("web.settings.twoStep.keys.loading")}>
        <Skeleton className="h-10 w-full" />
      </div>
    );
  }
  if (!keys.data) {
    return (
      <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
        <p className="text-destructive min-w-0 flex-1 basis-48">
          {t("web.settings.twoStep.keys.loadFailed")}
        </p>
        <Button type="button" variant="outline" size="sm" onClick={() => void keys.refetch()}>
          {t("common.tryAgain")}
        </Button>
      </div>
    );
  }
  if (keys.data.length === 0) return null;
  return (
    <fieldset className="min-w-0 space-y-2 text-sm" aria-describedby={`${id}-description`}>
      <legend className="mb-2 font-medium">{t("web.settings.twoStep.keys.title")}</legend>
      <p id={`${id}-description`} className="text-muted-foreground">
        {t("web.settings.twoStep.keys.description")}
      </p>
      <ul className="space-y-2">
        {keys.data.map((key) => (
          <li key={key.id} className="flex items-start gap-3">
            <Checkbox
              id={`${id}-${key.id}`}
              className="mt-0.5"
              checked={!kept.has(key.id)}
              aria-describedby={`${id}-${key.id}-used`}
              onCheckedChange={(checked) => {
                const next = new Set(kept);
                if (checked === true) next.delete(key.id);
                else next.add(key.id);
                onKeptChange(next);
              }}
            />
            <div className="min-w-0 space-y-0.5">
              <Label
                htmlFor={`${id}-${key.id}`}
                className="block leading-normal font-normal wrap-anywhere"
              >
                {t("web.settings.twoStep.keys.remove", { label: key.label })}
              </Label>
              <p id={`${id}-${key.id}-used`} className="text-muted-foreground text-xs">
                {key.last_used_at
                  ? t("web.settings.apiKeys.list.lastUsed", {
                      date: formatDate(key.last_used_at, "medium"),
                    })
                  : t("web.settings.apiKeys.list.neverUsed")}
              </p>
            </div>
          </li>
        ))}
      </ul>
    </fieldset>
  );
}

/** The QR code and key, and the first code that turns the app on. */
function ConnectApp({
  enrollment,
  before,
  keysToRemove,
  onBusy,
  onStartAgain,
  onFinished,
  onKeysChanged,
}: {
  enrollment: TOTPEnrollment;
  before: AccountSecondFactor;
  /** The API keys to remove with it, or null when their list has to be shown again. */
  keysToRemove: () => Promise<string[] | null>;
  onBusy: (busy: boolean) => void;
  onStartAgain: (notice: string) => void;
  onFinished: (result: ConfirmedApp) => void;
  onKeysChanged: () => void;
}) {
  const t = useT();
  const id = useId();
  const client = useQueryClient();
  const confirm = useConfirmTOTPEnrollment();
  const [code, setCode] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [working, setWorking] = useState(false);
  const busy = useRef(false);
  const input = useRef<HTMLInputElement>(null);

  function refuse(text: string) {
    setError(text);
    input.current?.focus();
    input.current?.select();
  }

  /** Whether this setup took effect although its answer was lost. */
  async function tookEffect(): Promise<boolean> {
    const now = await rereadAccountSecondFactor(client);
    return now?.enrolled === true && now.totp?.confirmed_at !== before.totp?.confirmed_at;
  }

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (busy.current) return;
    const compact = compactCode(code);
    if (!isTotpCode(compact)) {
      refuse(t("web.auth.secondFactor.error.totpFormat"));
      return;
    }
    busy.current = true;
    setWorking(true);
    onBusy(true);
    setError(null);
    try {
      const revokeKeys = await keysToRemove();
      if (!revokeKeys) {
        onKeysChanged();
        return;
      }
      onFinished(
        await confirm.mutateAsync({
          enrollment_id: enrollment.enrollment_id,
          code: compact,
          ...(revokeKeys.length > 0 ? { revoke_api_keys: revokeKeys } : {}),
        }),
      );
    } catch (failure) {
      const problem = failure instanceof V2ProblemError ? failure : null;
      if (refusesMember(failure, "body.code")) {
        refuse(t("web.auth.secondFactor.error.totpWrong"));
      } else if (
        problem?.problem.errors?.some((entry) => entry.location?.startsWith("body.revoke_api_keys"))
      ) {
        onKeysChanged();
      } else if (problem?.status === 429) {
        refuse(tooManyTriesText(problem.retryAfterSeconds));
      } else if (
        (!problem || problem.status === 404 || problem.status >= 500) &&
        (await tookEffect())
      ) {
        // An earlier try whose answer was lost also ends the setup (404).
        onFinished({ recovery_codes: [], sign_ins_ended: !before.enrolled });
      } else if (problem?.status === 404) {
        onStartAgain(t("web.settings.twoStep.scan.expired"));
      } else {
        refuse(v2ErrorText(failure, t("web.settings.twoStep.error.failed")));
      }
    } finally {
      busy.current = false;
      setWorking(false);
      onBusy(false);
    }
  }

  async function copyKey() {
    try {
      await copyTextToClipboard(enrollment.secret);
      toast.success(t("web.settings.twoStep.scan.keyCopied"));
    } catch {
      toast.error(t("web.settings.twoStep.copyFailed"));
    }
  }

  return (
    <>
      <DialogHeader>
        <DialogTitle>{t("web.settings.twoStep.scan.title")}</DialogTitle>
        <DialogDescription>{t("web.settings.twoStep.scan.description")}</DialogDescription>
      </DialogHeader>
      <div className="space-y-3 text-center text-sm">
        <div className="mx-auto w-fit rounded-md bg-white p-3">
          <QRCode
            value={enrollment.otpauth_uri}
            size={176}
            role="img"
            aria-label={t("web.settings.twoStep.scan.qrLabel")}
          />
        </div>
        <a href={enrollment.otpauth_uri} className="inline-block underline underline-offset-4">
          {t("web.settings.twoStep.scan.openApp")}
        </a>
        <div className="space-y-2">
          <p className="text-muted-foreground">{t("web.settings.twoStep.scan.typeKey")}</p>
          <code dir="ltr" className="block font-mono text-sm break-words">
            {grouped(enrollment.secret)}
          </code>
          <Button type="button" variant="outline" size="sm" onClick={() => void copyKey()}>
            <Copy data-icon="inline-start" aria-hidden="true" />
            {t("web.settings.twoStep.scan.copyKey")}
          </Button>
        </div>
      </div>
      <form onSubmit={(event) => void submit(event)} className="space-y-4" noValidate>
        <div className="space-y-2">
          <Label htmlFor={`${id}-code`}>{t("web.settings.twoStep.scan.codeLabel")}</Label>
          <Input
            ref={input}
            id={`${id}-code`}
            value={code}
            onChange={(event) => {
              setCode(event.target.value);
              setError(null);
            }}
            dir="ltr"
            className="font-mono text-base tracking-[0.12em]"
            inputMode="numeric"
            autoComplete="one-time-code"
            autoCorrect="off"
            spellCheck={false}
            aria-invalid={error ? true : undefined}
            aria-describedby={error ? `${id}-error` : undefined}
            required
          />
          {error ? (
            <p id={`${id}-error`} role="alert" className="text-destructive text-sm">
              {error}
            </p>
          ) : null}
        </div>
        <DialogFooter>
          <Button type="submit" disabled={working}>
            {working
              ? t("web.settings.twoStep.scan.working")
              : t(
                  before.enrolled
                    ? "web.settings.twoStep.scan.switch"
                    : "web.settings.twoStep.scan.turnOn",
                )}
          </Button>
        </DialogFooter>
      </form>
    </>
  );
}
