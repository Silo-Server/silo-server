import { useEffect, useId, useRef, useState } from "react";
import type { ReactNode } from "react";
import { Copy } from "lucide-react";
import QRCode from "react-qr-code";
import type { AppCode, JoinAppCode, SessionAppCode } from "@/api/v2/appCodes";
import { PathText } from "@/components/PathText";
import { Button } from "@/components/ui/button";
import { SetupLinkCode } from "@/components/appKeys/SetupLinkCode";
import { copyTextToClipboard } from "@/lib/clipboard";
import { isHandheldDevice } from "@/lib/handheld";
import { parseSetupLink } from "@/lib/setupLink";
import { MAX_QR_TEXT_BYTES, scanCode as scanCodeFor, scanCodeLayout } from "@/lib/scanCode";
import { useT } from "@/i18n";

type StepProps<Code extends AppCode> = {
  appCode: Code;
  /** Gets a new code once this one expires; without it, expiredNote says what to do. */
  onRenew?: () => void;
  renewing?: boolean;
  /**
   * When the code expires, in milliseconds since the epoch: the time the
   * code was issued plus expires_in, kept by the caller so a step mounted
   * again never restarts the clock. Defaults to expires_in from mounting.
   */
  expiresAt?: number;
  /** What an expired code's step says when there is no renewal. */
  expiredNote?: string;
};

/** Even an ordinary invitation can grant library access. Keep its code out of URLs. */
export function JoinCodeStep({ appCode, onRenew, renewing }: StepProps<JoinAppCode>) {
  const t = useT();
  return (
    <AppCodeStep
      key={appCode.code}
      appCode={appCode}
      onRenew={onRenew}
      renewing={renewing}
      title={t("web.auth.appCode.typeTitle")}
    >
      <CodeToType appCode={appCode} join />
    </AppCodeStep>
  );
}

/**
 * The step that shows a code for the signed-in account ("Open in Silo", and
 * the page that redeems a sign-in link): the scan code, the server address
 * and the code, to scan, type or paste in the Silo app. Never a link or a
 * scannable link (a URL in a QR code): a link can be received by an app other
 * than Silo, which would redeem the code first and get a key on this existing
 * account. The scan code is not such a link: it is text for the Silo app's
 * scanner, which any QR reader can read and nothing opens.
 */
export function SessionCodeStep(
  props: StepProps<SessionAppCode> & {
    /** The Set up a phone or tablet panel's wording: scan it with the Silo app. */
    setup?: boolean;
    /**
     * Replaces the code after a tap on its nearly expired setup link; onRenew
     * when not given. The caller that issues codes keeps whether a tap did,
     * since each new code may mount a new step.
     */
    onTapRenew?: () => void;
    /** This code replaced one whose setup link was tapped too close to its end. */
    renewedByTap?: boolean;
  },
) {
  // A renewed code starts afresh, with its own deadline.
  return (
    <SessionCode
      key={props.appCode.code}
      {...props}
      onTapRenew={props.onTapRenew ?? props.onRenew}
    />
  );
}

function SessionCode({
  appCode,
  onRenew,
  renewing,
  expiresAt,
  expiredNote,
  setup = false,
  renewedByTap = false,
  onTapRenew,
}: StepProps<SessionAppCode> & {
  /** The Set up a phone or tablet panel's wording: scan it with the Silo app. */
  setup?: boolean;
  /** This code replaced one whose setup link was tapped too close to its end. */
  renewedByTap?: boolean;
  /** Replaces the code after such a tap. */
  onTapRenew?: () => void;
}) {
  const t = useT();
  // A setup code the server may put in a link travels in its setup link;
  // anything else (an administrator's code, links turned off, an older
  // server) is the scan code to type or scan in the app.
  const link = setup ? appCode.setup?.universal_link : undefined;
  const [handheld] = useState(isHandheldDevice);
  // On a computer the QR code holds the link; one too long to draw (a very
  // long server address) gives way to the address and the code to type. A
  // phone or tablet draws no QR code: its button opens any link.
  const setupLink =
    link && parseSetupLink(link) && (handheld || link.length <= MAX_QR_TEXT_BYTES)
      ? link
      : undefined;
  const [deadline] = useState(() => expiresAt ?? Date.now() + appCode.expires_in * 1000);
  const title = !setup
    ? "web.settings.openInSilo.codeTitle"
    : setupLink && handheld
      ? "web.settings.setupDevice.handheldTitle"
      : "web.settings.setupDevice.codeTitle";
  return (
    <AppCodeStep
      appCode={appCode}
      onRenew={onRenew}
      renewing={renewing}
      expiresAt={deadline}
      expiredNote={expiredNote}
      title={t(title)}
    >
      {setupLink ? (
        <SetupLinkCode
          appCode={appCode}
          link={setupLink}
          expiresAt={deadline}
          onRenew={onTapRenew}
          renewing={renewing ?? false}
          renewedByTap={renewedByTap}
        />
      ) : (
        <CodeToType appCode={appCode} setup={setup} />
      )}
    </AppCodeStep>
  );
}

/**
 * A code to move by hand: the scan code (text for the Silo app’s scanner,
 * never a link), the server address and the code as text to type, and Copy
 * code for a device that can't scan. A server address over 128 bytes has no
 * scan code, so the address and the code are all there is. The QR code grows
 * with the text so a module stays at least 3.5 px, inside a white margin of
 * four modules; where the column is narrower (the longest code on a phone)
 * the box stays centered and reaches into the card's padding rather than
 * shrinking.
 */
function CodeToType({
  appCode,
  join = false,
  setup = false,
}: {
  appCode: AppCode;
  join?: boolean;
  setup?: boolean;
}) {
  const t = useT();
  const scanCode = scanCodeFor(appCode.code, appCode.server_address);
  const manual = <ManualCode appCode={appCode} />;
  return (
    <div className="space-y-3">
      <p className="text-muted-foreground text-sm leading-6">
        {scanCode.text !== null
          ? join
            ? t("web.auth.appCode.scanJoin")
            : setup
              ? t("web.settings.setupDevice.codeInstructions")
              : t("web.auth.appCode.scanSession")
          : join
            ? t("web.auth.appCode.typeInstructions")
            : t("web.settings.openInSilo.codeInstructions")}
      </p>
      <dl className="space-y-2">
        <div>
          <dt className="text-muted-foreground text-xs">{t("web.auth.appCode.serverAddress")}</dt>
          <dd dir="ltr" className="font-mono text-sm break-all select-all">
            <PathText path={appCode.server_address} />
          </dd>
        </div>
      </dl>
      {scanCode.text !== null ? (
        <>
          <ScanCodeImage text={scanCode.text} label={t("web.auth.appCode.scanCodeLabel")} />
          <details className="space-y-2">
            <summary className="cursor-pointer py-2 text-center text-sm font-medium">
              {t("web.auth.appCode.manual")}
            </summary>
            {manual}
          </details>
        </>
      ) : (
        <>
          <p className="text-muted-foreground text-sm">
            {scanCode.reason === "too_long"
              ? t("web.auth.appCode.noScanCode")
              : t("web.auth.appCode.scanCodeUnavailable")}
          </p>
          {manual}
        </>
      )}
    </div>
  );
}

export function ManualCode({ appCode }: { appCode: AppCode }) {
  const t = useT();
  const [copyState, setCopyState] = useState<"idle" | "copied" | "failed">("idle");

  async function copyCode() {
    try {
      await copyTextToClipboard(appCode.code);
      setCopyState("copied");
    } catch {
      setCopyState("failed");
    }
  }

  return (
    <div className="space-y-3">
      <dl>
        <div>
          <dt className="text-muted-foreground text-xs">{t("web.auth.appCode.code")}</dt>
          <dd dir="ltr" className="font-mono text-base break-all select-all">
            {appCode.code}
          </dd>
        </div>
      </dl>
      <Button
        type="button"
        variant="outline"
        className="h-auto min-h-9 w-full whitespace-normal"
        onClick={() => void copyCode()}
      >
        <Copy className="me-2 h-4 w-4" aria-hidden="true" />
        {t("web.auth.appCode.copyCode")}
      </Button>
      <p role="status" className="text-center text-sm empty:hidden">
        {copyState === "copied" && t("web.auth.appCode.codeCopied")}
      </p>
      {copyState === "failed" && (
        <p role="alert" className="text-destructive text-sm">
          {t("web.auth.appCode.copyFailed")}
        </p>
      )}
    </div>
  );
}

/**
 * The scan code's QR code in its white box: the margin is the quiet zone.
 * Centered; wider than a narrow column, it reaches into the card's padding.
 */
export function ScanCodeImage({ text, label }: { text: string; label: string }) {
  const { pixels, margin } = scanCodeLayout(text);
  return (
    <div className="flex justify-center">
      <div className="shrink-0 rounded-md bg-white" style={{ padding: margin }}>
        <QRCode value={text} size={pixels} role="img" aria-label={label} />
      </div>
    </div>
  );
}

/**
 * What both steps share: the heading, which takes focus when the step
 * appears; the instructions; and expiry, after which the content gives way
 * to a renewal button.
 */
function AppCodeStep({
  appCode,
  onRenew,
  renewing = false,
  expiresAt,
  expiredNote,
  title,
  children,
}: StepProps<AppCode> & { title: string; children: ReactNode }) {
  const t = useT();
  const headingId = useId();
  const [deadline] = useState(() => expiresAt ?? Date.now() + appCode.expires_in * 1000);
  const [expired, setExpired] = useState(() => deadline <= Date.now());
  const section = useRef<HTMLElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const renew = useRef<HTMLButtonElement>(null);
  // The control that led here is gone (or disabled), so the new step's
  // heading takes focus, as a screen reader then announces the step.
  useEffect(() => heading.current?.focus(), []);
  // Expiry replaces the step's content; whoever was on it moves to the
  // renewal button rather than falling back to the page.
  const focusRenew = useRef(false);
  useEffect(() => {
    const timer = window.setTimeout(
      () => {
        focusRenew.current = section.current?.contains(document.activeElement) ?? false;
        setExpired(true);
      },
      Math.max(0, deadline - Date.now()),
    );
    return () => window.clearTimeout(timer);
  }, [deadline]);
  useEffect(() => {
    if (expired && focusRenew.current) renew.current?.focus();
  }, [expired]);
  // A renewal that was refused leaves the step as it was; the button was
  // disabled while it ran, so focus that fell to the page comes back to it.
  useEffect(() => {
    if (!renewing && expired && document.activeElement === document.body) renew.current?.focus();
  }, [renewing, expired]);

  return (
    <section ref={section} aria-labelledby={headingId} className="min-w-0 space-y-3 wrap-anywhere">
      <h2 id={headingId} ref={heading} tabIndex={-1} className="text-lg font-semibold outline-none">
        {title}
      </h2>

      {expired ? (
        <div role="status" className="space-y-3">
          <p>{t("web.auth.appCode.expired")}</p>
          {onRenew ? (
            <Button
              ref={renew}
              type="button"
              className="h-auto min-h-9 w-full whitespace-normal"
              onClick={onRenew}
              disabled={renewing}
            >
              {t("web.auth.appCode.renew")}
            </Button>
          ) : (
            expiredNote && <p className="text-muted-foreground text-sm">{expiredNote}</p>
          )}
        </div>
      ) : (
        <>
          {children}
          <p className="text-muted-foreground text-center text-xs">
            {t("web.auth.appCode.singleUse")}
          </p>
        </>
      )}
    </section>
  );
}
