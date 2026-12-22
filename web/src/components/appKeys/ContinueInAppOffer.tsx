import { useEffect, useState } from "react";
import { createSessionAppCode } from "@/api/v2/appCodes";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { MIN_LINK_LIFE_MS } from "@/components/appKeys/SetupLinkCode";
import { useAppKeyCapability } from "@/hooks/queries/appKeys";
import { useT } from "@/i18n";
import { continueInAppOffered, endContinueInAppOffer } from "@/lib/continueInAppOffer";
import { parseSetupLink } from "@/lib/setupLink";
import { openSetupLink } from "@/lib/setupLinkOpen";

/**
 * Right after a person creates an account or accepts an invitation on a phone
 * or tablet (offerContinueInApp), offers "Continue in the Silo App" with
 * "Stay in the browser". It makes a setup code for this account and opens
 * its setup link, so the app signs in without a password. Where the server
 * gives no setup link (an administrator, links turned off, setup codes off)
 * nothing is offered. The offer shows once.
 */
export function ContinueInAppOffer() {
  // Read once: every other visit to Home makes no request for the offer.
  const [offered] = useState(continueInAppOffered);
  return offered ? <Offer /> : null;
}

function Offer() {
  const t = useT();
  const capability = useAppKeyCapability();
  const [link, setLink] = useState<{ href: string; expiresAt: number } | null>(null);
  const setupCodes = capability.data?.setup_codes === true;

  useEffect(() => {
    if (capability.isPending) return;
    if (!setupCodes) {
      endContinueInAppOffer();
      return;
    }
    const controller = new AbortController();
    createSessionAppCode(controller.signal, "setup")
      .then((code) => {
        const candidate = code.setup?.universal_link;
        if (candidate && parseSetupLink(candidate)) {
          setLink({ href: candidate, expiresAt: Date.now() + code.expires_in * 1000 });
        } else endContinueInAppOffer();
      })
      .catch(() => endContinueInAppOffer());
    return () => controller.abort();
  }, [capability.isPending, setupCodes]);

  if (!link) return null;
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) {
          endContinueInAppOffer();
          setLink(null);
        }
      }}
    >
      <DialogContent className="max-w-sm">
        <DialogHeader>
          <DialogTitle>{t("web.continueInApp.title")}</DialogTitle>
          <DialogDescription>{t("web.continueInApp.body")}</DialogDescription>
        </DialogHeader>
        <DialogFooter className="flex-col gap-2 sm:flex-col">
          <Button asChild size="lg" className="h-auto min-h-11 w-full gap-3 whitespace-normal">
            <a
              href={link.href}
              onClick={(event) => {
                endContinueInAppOffer();
                if (link.expiresAt - Date.now() >= MIN_LINK_LIFE_MS) return;
                // The code is about to expire: open a fresh one's link.
                event.preventDefault();
                void createSessionAppCode(undefined, "setup").then((code) => {
                  const fresh = code.setup?.universal_link;
                  if (fresh && parseSetupLink(fresh)) openSetupLink(fresh);
                });
              }}
            >
              <img
                src="/web-app-icon-192.png"
                alt=""
                className="size-7 rounded-md"
                aria-hidden="true"
              />
              {t("web.settings.setupDevice.continueInApp")}
            </a>
          </Button>
          <Button
            type="button"
            variant="ghost"
            className="w-full"
            onClick={() => {
              endContinueInAppOffer();
              setLink(null);
            }}
          >
            {t("web.continueInApp.stay")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
