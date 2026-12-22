import { useEffect, useState } from "react";
import { Copy } from "lucide-react";
import type { AppCode } from "@/api/v2/appCodes";
import { ManualCode, ScanCodeImage } from "@/components/appKeys/AppCodeStep";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { copyTextToClipboard } from "@/lib/clipboard";
import { isHandheldDevice } from "@/lib/handheld";
import { openLinkAfterRenew, openSetupLink, OPEN_AFTER_RENEW_KEY } from "@/lib/setupLinkOpen";

/**
 * The shortest life a code may have left when its link is opened: the Silo
 * app still has to start, show "Continue as" and wait for a tap. A code with
 * less left is replaced first, and the new link opens by itself.
 */
export const MIN_LINK_LIFE_MS = 2 * 60_000;

type Props = {
  appCode: AppCode;
  /** The setup link (setup.universal_link), already checked. */
  link: string;
  /** When the code stops working, in epoch milliseconds. */
  expiresAt: number;
  /** Makes a new code; the panel then shows it with its own link. */
  onRenew?: () => void;
  renewing: boolean;
};

/**
 * A setup code that travels in its setup link
 * (https://connect.siloserver.org/setup#…). On a computer the QR code holds
 * the link, with Copy link and a small "Continue in the Silo App" for a tablet
 * or phone that looks like a computer. On a phone or tablet there is no QR
 * code to scan: one "Continue in the Silo App" button opens the link. Every
 * way of opening it makes sure the code has life left: one about to expire is
 * replaced first.
 */
export function SetupLinkCode({ appCode, link, expiresAt, onRenew, renewing }: Props) {
  const t = useT();
  const [handheld] = useState(() => isHandheldDevice());
  const [copyState, setCopyState] = useState<"idle" | "copied" | "failed">("idle");
  const [replacing, setReplacing] = useState(false);

  // A code replaced because it was about to expire opens as soon as its
  // successor's link is here.
  useEffect(() => {
    if (openLinkAfterRenew(expiresAt, MIN_LINK_LIFE_MS)) openSetupLink(link);
  }, [link, expiresAt]);

  const open = (event: React.MouseEvent<HTMLAnchorElement>) => {
    if (expiresAt - Date.now() >= MIN_LINK_LIFE_MS) return; // the link's own navigation
    event.preventDefault();
    if (!onRenew || renewing) return;
    try {
      sessionStorage.setItem(OPEN_AFTER_RENEW_KEY, "1");
    } catch {
      // Without storage the new link waits for another tap.
    }
    setReplacing(true);
    onRenew();
  };

  const continueLink = (className: string) => (
    <a href={link} onClick={open} className={className}>
      {t("web.settings.setupDevice.continueInApp")}
    </a>
  );

  if (handheld) {
    return (
      <div className="space-y-3">
        <p className="text-muted-foreground text-sm leading-6">
          {t("web.settings.setupDevice.handheldInstructions")}
        </p>
        <Button asChild size="lg" className="h-auto min-h-11 w-full gap-3 whitespace-normal">
          <a href={link} onClick={open}>
            <img
              src="/web-app-icon-192.png"
              alt=""
              className="size-7 rounded-md"
              aria-hidden="true"
            />
            {t("web.settings.setupDevice.continueInApp")}
          </a>
        </Button>
        {replacing && renewing ? (
          <p role="status" className="text-muted-foreground text-sm">
            {t("web.settings.setupDevice.opening")}
          </p>
        ) : null}
      </div>
    );
  }

  async function copyLink() {
    try {
      await copyTextToClipboard(link);
      setCopyState("copied");
    } catch {
      setCopyState("failed");
    }
  }

  return (
    <div className="space-y-3">
      <p className="text-muted-foreground text-sm leading-6">
        {t("web.settings.setupDevice.linkInstructions")}
      </p>
      <ScanCodeImage text={link} label={t("web.settings.setupDevice.linkLabel")} />
      <Button
        type="button"
        variant="outline"
        className="h-auto min-h-9 w-full whitespace-normal"
        onClick={() => void copyLink()}
      >
        <Copy className="me-2 h-4 w-4" aria-hidden="true" />
        {t("web.settings.setupDevice.copyLink")}
      </Button>
      {copyState !== "idle" ? (
        <p role="status" className="text-muted-foreground text-sm">
          {copyState === "copied"
            ? t("web.settings.setupDevice.linkCopied")
            : t("web.auth.appCode.copyFailed")}
        </p>
      ) : null}
      <p className="text-muted-foreground flex flex-wrap justify-center gap-x-1 text-center text-sm">
        <span>{t("web.settings.setupDevice.alreadyOnDevice")}</span>
        {continueLink("text-foreground font-medium underline underline-offset-2")}
      </p>
      {replacing && renewing ? (
        <p role="status" className="text-muted-foreground text-center text-sm">
          {t("web.settings.setupDevice.opening")}
        </p>
      ) : null}
      <details className="space-y-2">
        <summary className="cursor-pointer py-2 text-center text-sm font-medium">
          {t("web.auth.appCode.manual")}
        </summary>
        <ManualCode appCode={appCode} />
      </details>
    </div>
  );
}
