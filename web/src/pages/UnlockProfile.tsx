import { useCallback, useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { Smartphone } from "lucide-react";
import {
  lookupPinRequest,
  verifyPinRequest,
  type PinRequestSummary,
} from "@/api/v2/publicPinRequests";
import { V2ProblemError } from "@/api/v2/request";
import { AuthCard } from "@/components/auth/AuthCard";
import { ProfilePinInput } from "@/components/profiles/ProfilePinInput";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { useBranding } from "@/hooks/useBranding";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useLinkToken } from "@/hooks/useLinkToken";
import { useT } from "@/i18n";
import { buildPinDeepLink, currentMobilePlatform } from "@/lib/appDeepLink";

type Stage = "loading" | "form" | "done" | "ended" | "failed" | "offline" | "rateLimited";

type FormError =
  | { kind: "wrong" }
  | { kind: "request" }
  /** Too many tries: `until` is when the wait ends, or null when the server did not say. */
  | { kind: "limited"; until: number | null };

/** The stage a request's status puts the page in. */
function stageOf(status: PinRequestSummary["status"]): Stage {
  switch (status) {
    case "pending":
      return "form";
    case "approved":
      return "done";
    case "failed":
      return "failed";
    default:
      return "ended";
  }
}

/**
 * The page behind the QR code beside a TV's PIN prompt: the PIN is entered
 * here and the TV opens the profile. It needs no sign-in; the code in the
 * link names the request.
 */
export default function UnlockProfile() {
  const code = useLinkToken();
  return <UnlockRequest key={code} code={code} />;
}

function UnlockRequest({ code }: { code: string }) {
  const [stage, setStage] = useState<Stage>("loading");
  const [request, setRequest] = useState<PinRequestSummary | null>(null);
  const [reload, setReload] = useState(0);
  const { serverName: brandedName } = useBranding();
  const resultRef = useRef<HTMLParagraphElement>(null);
  const t = useT();
  useDocumentTitle(t("web.auth.unlock.documentTitle"));

  useEffect(() => {
    if (!code) return;
    const controller = new AbortController();
    lookupPinRequest(code, controller.signal)
      .then((found) => {
        if (controller.signal.aborted) return;
        setRequest(found);
        setStage(stageOf(found.status));
      })
      .catch((error: unknown) => {
        if (controller.signal.aborted) return;
        const status = error instanceof V2ProblemError ? error.status : 0;
        setStage(status === 404 ? "ended" : status === 429 ? "rateLimited" : "offline");
      });
    return () => controller.abort();
  }, [code, reload]);

  // The form or button that had focus is gone; the result takes it, which
  // also reads it out.
  useEffect(() => {
    if (stage !== "loading" && stage !== "form") resultRef.current?.focus();
  }, [stage]);

  const lookUpAgain = useCallback(() => {
    setStage("loading");
    setReload((value) => value + 1);
  }, []);

  const serverName = request?.server_name || brandedName;

  if (code && stage === "form" && request) {
    return (
      <AuthCard
        eyebrow={serverName}
        title={t("web.auth.unlock.title", { profile: request.profile_name })}
        description={
          request.device_name
            ? t("web.auth.unlock.description", { device: request.device_name })
            : t("web.auth.unlock.descriptionUnknown")
        }
      >
        <PinForm
          code={code}
          serverId={request.server_id}
          focusOnMount={reload > 0}
          onSettled={setStage}
          onWaitOver={lookUpAgain}
        />
      </AuthCard>
    );
  }

  let result = "";
  if (!code) result = t("web.auth.unlock.missing");
  else if (stage === "done") result = t("web.auth.unlock.done");
  else if (stage === "failed") result = t("web.auth.unlock.failed");
  else if (stage === "offline") result = t("web.auth.unlock.requestFailed");
  else if (stage === "rateLimited") result = t("web.auth.forgotPassword.rateLimited");
  else if (stage !== "loading") result = t("web.auth.unlock.ended");

  return (
    <AuthCard eyebrow={serverName} title={t("web.auth.unlock.documentTitle")}>
      {result ? (
        <div className="space-y-4">
          <p ref={resultRef} tabIndex={-1} className="text-sm leading-6 outline-none">
            {result}
          </p>
          {code && (stage === "offline" || stage === "rateLimited") ? (
            <Button type="button" className="w-full" onClick={lookUpAgain}>
              {t("common.tryAgain")}
            </Button>
          ) : null}
        </div>
      ) : (
        <p role="status" className="text-muted-foreground text-sm">
          {t("web.auth.activate.lookingUp")}
        </p>
      )}
    </AuthCard>
  );
}

function PinForm({
  code,
  serverId,
  focusOnMount,
  onSettled,
  onWaitOver,
}: {
  code: string;
  serverId: string | undefined;
  focusOnMount: boolean;
  onSettled: (stage: Stage) => void;
  /** The wait after too many tries ended; the request may have too. Must be stable. */
  onWaitOver: () => void;
}) {
  const [pin, setPin] = useState("");
  const [error, setError] = useState<FormError | null>(null);
  const [checking, setChecking] = useState(false);
  const [now, setNow] = useState(() => Date.now());
  const inputRef = useRef<HTMLInputElement>(null);
  // Set at once, unlike state: a double tap must not spend two tries.
  const busy = useRef(false);
  const lifetime = useRef<AbortController | null>(null);
  const t = useT();

  useEffect(() => {
    const controller = new AbortController();
    lifetime.current = controller;
    return () => controller.abort();
  }, []);

  useEffect(() => {
    if (focusOnMount) inputRef.current?.focus();
  }, [focusOnMount]);

  const waitUntil = error?.kind === "limited" ? error.until : null;
  const waitFor = waitUntil === null ? 0 : waitUntil - now;
  // Counts the shown minutes down to the end of the wait.
  useEffect(() => {
    if (waitUntil === null) return;
    const timer = window.setTimeout(
      () => {
        if (Date.now() >= waitUntil) onWaitOver();
        else setNow(Date.now());
      },
      waitFor % 60_000 || Math.min(waitFor, 60_000),
    );
    return () => window.clearTimeout(timer);
  }, [waitUntil, waitFor, onWaitOver]);

  async function handleSubmit(event: FormEvent) {
    event.preventDefault();
    const controller = lifetime.current;
    if (busy.current || !pin || waitUntil !== null || !controller) return;
    busy.current = true;
    setChecking(true);
    setError(null);
    try {
      const answer = await verifyPinRequest(code, pin, controller.signal);
      if (controller.signal.aborted) return;
      const stage = answer.valid ? "done" : stageOf(answer.status);
      if (stage !== "form") {
        onSettled(stage);
        return;
      }
      setPin("");
      setError({ kind: "wrong" });
    } catch (err) {
      if (controller.signal.aborted) return;
      if (err instanceof V2ProblemError && err.status === 404) {
        onSettled("ended");
        return;
      }
      if (err instanceof V2ProblemError && err.status === 429) {
        const received = Date.now();
        setPin("");
        setNow(received);
        setError({
          kind: "limited",
          until: err.retryAfterSeconds === null ? null : received + err.retryAfterSeconds * 1000,
        });
      } else if (err instanceof V2ProblemError && err.status === 422) {
        // Longer than any PIN can be.
        setPin("");
        setError({ kind: "wrong" });
      } else {
        // The PIN stays, so Unlock can be pressed again.
        setError({ kind: "request" });
      }
    } finally {
      busy.current = false;
      if (!controller.signal.aborted) setChecking(false);
    }
    inputRef.current?.focus();
  }

  const appLink = currentMobilePlatform()
    ? buildPinDeepLink(serverId, window.location.origin, code)
    : null;

  let errorText = "";
  if (error?.kind === "wrong") errorText = t("web.profiles.pin.incorrect");
  else if (error?.kind === "request") errorText = t("web.auth.unlock.requestFailed");
  else if (error?.kind === "limited") {
    // The limit counts other devices' tries too, so this never says the PINs were wrong.
    const minutes = Math.max(1, Math.ceil(waitFor / 60_000));
    errorText =
      waitUntil === null
        ? t("web.auth.unlock.limitedLater")
        : t("web.auth.unlock.limitedMinutes", { count: minutes, count_text: minutes });
  }

  return (
    <form onSubmit={handleSubmit} className="space-y-4">
      <p className="text-sm font-medium">{t("web.auth.unlock.onlyIfYou")}</p>
      {window.location.protocol === "http:" ? (
        <p className="text-muted-foreground text-sm">{t("web.auth.unlock.plainHttp")}</p>
      ) : null}
      <div className="space-y-2">
        <Label htmlFor="unlock-pin">{t("web.profiles.pin.label")}</Label>
        <ProfilePinInput
          ref={inputRef}
          id="unlock-pin"
          value={pin}
          onChange={(event) => {
            setPin(event.target.value);
            // Typing does not shorten a wait.
            if (waitUntil === null) setError(null);
          }}
          // Not disabled: that would drop the focus and the phone's keyboard.
          readOnly={checking}
          aria-invalid={error?.kind === "wrong" ? true : undefined}
          aria-describedby={errorText ? "unlock-pin-error" : undefined}
        />
        {errorText ? (
          <p id="unlock-pin-error" role="alert" className="text-destructive text-sm">
            {errorText}
          </p>
        ) : null}
      </div>
      <Button type="submit" className="w-full" disabled={checking || !pin || waitUntil !== null}>
        {checking ? t("web.profiles.pin.verifying") : t("web.auth.unlock.submit")}
      </Button>
      {appLink ? (
        <Button asChild variant="outline" className="w-full">
          <a href={appLink}>
            <Smartphone aria-hidden="true" /> {t("web.auth.openInApp")}
          </a>
        </Button>
      ) : null}
    </form>
  );
}
