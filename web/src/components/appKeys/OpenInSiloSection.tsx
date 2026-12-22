import { useLayoutEffect, useRef, useState } from "react";
import { Link } from "react-router";
import { appCodesAvailable } from "./appCodeAvailability";
import { ownDevicesPath } from "./devicePaths";
import { createSessionAppCode, type SessionAppCode } from "@/api/v2/appCodes";
import { V2ProblemError } from "@/api/v2/request";
import { CurrentAccountOnServer } from "./AccountOnServer";
import { SessionCodeStep } from "@/components/appKeys/AppCodeStep";
import { SetupCodeStep } from "@/components/appKeys/SetupCodeStep";
import { SignInAgainNotice } from "@/components/appKeys/SignInAgainNotice";
import { ProfilePinDialog } from "@/components/profiles/ProfilePinDialog";
import { Button } from "@/components/ui/button";
import { useAppKeyCapability, useAppKeySessionAccess } from "@/hooks/queries/appKeySession";
import { useAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";

/**
 * "Open in Silo" in a person's own settings: an app code for this account, so
 * the Silo app on a phone or tablet enrolls its keys without a password. A
 * server that serves setup codes gets the Set up a phone or tablet panel
 * instead, which works without app key enrollment: the app trades the code
 * for a session. Hidden where neither is available, and for an
 * administrator acting as the account; a session that can't make a code
 * because of how it was opened gets SignInAgainNotice instead. Only the household's main
 * profile makes a code: a PIN it hasn't proven is asked for, as Your Data
 * asks for it, and the request repeated.
 */
export function OpenInSiloSection({ showDevicesLink = false }: { showDevicesLink?: boolean }) {
  const { user, profile, isImpersonating } = useAuth();
  const capability = useAppKeyCapability();
  // A server that serves setup codes gets the Set up a phone or tablet
  // panel: the same code, plus a status read that says which device used it.
  // Setup codes don't depend on app key enrollment or the app key switch.
  const setup = !capability.isError && capability.data?.setup_codes === true;
  // Unmount issued codes and pending PIN prompts when setup closes or the login changes.
  if (!user || isImpersonating || !(setup || appCodesAvailable(capability))) return null;
  // Without app key enrollment a setup code is the only code there is, and
  // it never signs in an administrator.
  const adminWithoutCode = setup && user.role === "admin" && !appCodesAvailable(capability);
  return (
    <AccountCode
      key={JSON.stringify([user.id, profile?.id, setup])}
      showDevicesLink={showDevicesLink}
      setup={setup}
      adminWithoutCode={adminWithoutCode}
      onDisabled={() => capability.refetch()}
    />
  );
}

function AccountCode({
  showDevicesLink,
  setup,
  adminWithoutCode,
  onDisabled,
}: {
  showDevicesLink: boolean;
  setup: boolean;
  adminWithoutCode: boolean;
  onDisabled: () => Promise<unknown>;
}) {
  const t = useT();
  const { profile, selectProfile, verifyProfilePin } = useAuth();
  const access = useAppKeySessionAccess();
  const [checkingSetup, setCheckingSetup] = useState(false);
  // Session access can fail and recover while this code is still held.
  const [issued, setIssued] = useState<{ appCode: SessionAppCode; expiresAt: number } | null>(null);
  const [pending, setPending] = useState(false);
  // The code whose setup link was tapped too close to its end, while a new
  // one replaces it: once a different code shows, the panel says the next
  // tap opens Silo; if the renewal fails, that code stays and says nothing.
  // Kept here: each new code mounts a new step.
  const [tapReplaced, setTapReplaced] = useState<string | null>(null);
  const [failed, setFailed] = useState<string | null>(null);
  const [askPin, setAskPin] = useState(false);
  const pinPrompt = useRef<AbortController | null>(null);
  useLayoutEffect(() => () => pinPrompt.current?.abort(), []);

  // The server refused this session although the access answer said it may:
  // the answer went stale (the session was replaced, say). Show the notice
  // for this session, with the refreshed answer's sign-in-again choice.
  const [denied, setDenied] = useState(false);

  if (checkingSetup || access.isPending) return null;

  async function issue() {
    setPending(true);
    setFailed(null);
    setDenied(false);
    try {
      const prompt = profile ? new AbortController() : null;
      pinPrompt.current = prompt;
      const appCode = await createSessionAppCode(prompt?.signal, setup ? "setup" : undefined);
      setIssued({ appCode, expiresAt: Date.now() + appCode.expires_in * 1000 });
    } catch (error) {
      if (!(error instanceof V2ProblemError)) setFailed(t("web.auth.appCode.failed"));
      else if (error.problemType === "capability_disabled") {
        setIssued(null);
        // A different replica may still offer setup. Let the refreshed
        // capability decide visibility and leave any retry to the user.
        setCheckingSetup(true);
        setFailed(t("web.auth.appCode.failed"));
        await onDisabled();
      } else if (error.problemType === "profile_verification_required") setAskPin(true);
      else if (error.problemType === "main_profile_required")
        setFailed(t("web.settings.openInSilo.mainProfileOnly"));
      else if (
        error.problemType === "local_login_disabled" ||
        error.problemType === "provider_sign_in_required"
      )
        setFailed(t("web.settings.openInSilo.providerRequired"));
      else if (error.problemType === "permission_denied") {
        setDenied(true);
        void access.refetch();
      } else setFailed(t("web.auth.appCode.failed"));
    } finally {
      setCheckingSetup(false);
      setPending(false);
    }
  }

  let body;
  if (access.isError || !access.data) {
    body = (
      <div role="alert" className="space-y-3">
        <p className="text-sm">{t("web.settings.openInSilo.loadFailed")}</p>
        <Button
          type="button"
          variant="outline"
          disabled={access.isFetching}
          onClick={() => void access.refetch()}
        >
          {t("common.retry")}
        </Button>
      </div>
    );
  } else if (adminWithoutCode) {
    body = <p className="text-sm">{t("web.settings.setupDevice.adminSignIn")}</p>;
  } else if (!access.data.manage || denied) {
    body = <SignInAgainNotice signInAgain={access.data.sign_in_again} preserveSession />;
  } else if (issued && setup && issued.appCode.id) {
    body = (
      <SetupCodeStep
        key={issued.appCode.id}
        {...issued}
        onRenew={() => {
          setTapReplaced(null);
          void issue();
        }}
        onTapRenew={() => {
          setTapReplaced(issued.appCode.id ?? null);
          void issue();
        }}
        renewedByTap={tapReplaced !== null && tapReplaced !== issued.appCode.id}
        renewing={pending}
      />
    );
  } else if (issued) {
    body = <SessionCodeStep {...issued} onRenew={() => void issue()} renewing={pending} />;
  } else {
    body = (
      <Button
        type="button"
        className="h-auto min-h-9 whitespace-normal"
        onClick={() => void issue()}
        disabled={pending}
      >
        {t(setup ? "web.settings.setupDevice.action" : "web.settings.openInSilo.action")}
      </Button>
    );
  }

  return (
    <section
      aria-labelledby="open-in-silo-title"
      className={
        showDevicesLink
          ? "settings-section space-y-3 wrap-anywhere"
          : "mb-8 space-y-3 wrap-anywhere"
      }
    >
      <h2 id="open-in-silo-title" className="text-lg font-semibold">
        {t(setup ? "web.settings.setupDevice.title" : "web.settings.openInSilo.title")}
      </h2>
      <CurrentAccountOnServer />
      {!issued && !adminWithoutCode && (
        <p className="text-muted-foreground text-sm">
          {t(
            setup ? "web.settings.setupDevice.description" : "web.settings.openInSilo.description",
          )}
        </p>
      )}
      {showDevicesLink ? (
        <div className="flex flex-wrap items-center gap-3">
          {body}
          <Button variant="outline" asChild className="h-auto min-h-9 whitespace-normal">
            <Link to={ownDevicesPath()}>{t("web.settings.appKeys.title")}</Link>
          </Button>
        </div>
      ) : (
        body
      )}
      {failed && (
        <p role="alert" className="text-destructive text-sm">
          {failed}
        </p>
      )}
      <ProfilePinDialog
        profile={askPin ? profile : null}
        description={t("web.settings.openInSilo.pinDescription")}
        onClose={() => {
          pinPrompt.current?.abort();
          setAskPin(false);
        }}
        onVerified={(verified, token) => {
          setAskPin(false);
          selectProfile(verified, token);
          pinPrompt.current?.abort();
          void issue();
        }}
        verifyPin={verifyProfilePin}
      />
    </section>
  );
}
