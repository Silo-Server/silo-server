import { useEffect, useRef, useState } from "react";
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
import { useAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";
import { endContinueInAppOffer } from "@/lib/continueInAppOffer";
import { parseSetupLink } from "@/lib/setupLink";

type SetupLink = { href: string; expiresAt: number };

/** A new setup code's setup link, or null where the server gives none. */
async function setupLink(signal?: AbortSignal): Promise<SetupLink | null> {
  try {
    const code = await createSessionAppCode(signal, "setup");
    const href = code.setup?.universal_link;
    if (!href || !parseSetupLink(href)) return null;
    return { href, expiresAt: Date.now() + code.expires_in * 1000 };
  } catch {
    return null;
  }
}

/**
 * Right after a person creates an account or accepts an invitation on a phone
 * or tablet (offerContinueInApp), offers "Continue in the Silo App" with
 * "Stay in the browser". It makes a setup code for this account; tapping the
 * button opens its setup link, so the app signs in without a password. Where
 * the server gives no setup link (links turned off, setup codes off) and for
 * an administrator, nothing is offered. The offer shows once. App.tsx mounts
 * it only while the offer waits for this account on this server.
 */
export default function ContinueInAppOffer() {
  const t = useT();
  const capability = useAppKeyCapability();
  const { user } = useAuth();
  // A setup code never signs in an administrator: nothing to offer.
  const admin = user?.role === "admin";
  const [link, setLink] = useState<SetupLink | null>(null);
  const [renewal, setRenewal] = useState<"idle" | "renewing" | "renewed">("idle");
  const setupCodes = capability.data?.setup_codes === true;
  // An answer that arrives after this offer is gone must not end a newer one.
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  useEffect(() => {
    if (capability.isPending) return;
    if (!setupCodes || admin) {
      endContinueInAppOffer();
      return;
    }
    let current = true;
    const controller = new AbortController();
    void setupLink(controller.signal).then((fresh) => {
      if (!current) return;
      if (fresh) setLink(fresh);
      else endContinueInAppOffer();
    });
    return () => {
      current = false;
      controller.abort();
    };
  }, [capability.isPending, setupCodes, admin]);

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
              aria-busy={renewal === "renewing"}
              onClick={(event) => {
                if (link.expiresAt - Date.now() >= MIN_LINK_LIFE_MS) {
                  endContinueInAppOffer(); // the link's own navigation opens the app
                  return;
                }
                // The code is about to expire: this tap gets a fresh one, whose
                // button takes the next tap (only a tapped link opens the app).
                event.preventDefault();
                if (renewal === "renewing") return;
                setRenewal("renewing");
                void setupLink().then((fresh) => {
                  if (!mounted.current) return;
                  if (!fresh) {
                    endContinueInAppOffer();
                    return;
                  }
                  setLink(fresh);
                  setRenewal("renewed");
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
          {/* Always in the page, so a screen reader announces each change. */}
          <p role="status" className="text-muted-foreground text-center text-sm empty:hidden">
            {renewal === "renewing"
              ? t("web.settings.setupDevice.opening")
              : renewal === "renewed"
                ? t("web.settings.setupDevice.tapAgain")
                : null}
          </p>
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
