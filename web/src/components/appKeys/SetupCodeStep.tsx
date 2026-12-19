import { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { readAppCodeStatus, type AppCodeStatus, type SessionAppCode } from "@/api/v2/appCodes";
import { v2, V2ProblemError } from "@/api/v2/request";
import { SessionCodeStep } from "@/components/appKeys/AppCodeStep";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";

/** How often the panel asks whether the code was used while it shows one. */
export const SETUP_STATUS_POLL_MS = 3_000;

type Props = {
  appCode: SessionAppCode;
  expiresAt: number;
  /** Shows a new code: after expiry, or "Set up another device" once used. */
  onRenew: () => void;
  renewing: boolean;
};

/**
 * The Set up a phone or tablet panel's code: the scan code while it is good,
 * then, once the Silo app redeems it, which device it set up, with "Not you?
 * Remove it" for a code someone else scanned. The status read answers only
 * the session that issued the code. Polling stops once the code is used or
 * expired, so a code never refreshes itself on an unattended screen.
 */
export function SetupCodeStep({ appCode, expiresAt, onRenew, renewing }: Props) {
  const t = useT();
  const client = useQueryClient();
  const id = appCode.id;
  const [live, setLive] = useState(() => expiresAt > Date.now());
  useEffect(() => {
    const timer = window.setTimeout(() => setLive(false), Math.max(0, expiresAt - Date.now()));
    return () => window.clearTimeout(timer);
  }, [expiresAt]);
  const status = useQuery<AppCodeStatus>({
    queryKey: ["app-code-status", id],
    enabled: Boolean(id),
    // Keep asking while the code is live, through a failed read too; stop at
    // a terminal answer.
    refetchInterval: (query) => {
      const state = query.state.data?.state;
      return live && state !== "used" && state !== "expired" ? SETUP_STATUS_POLL_MS : false;
    },
    retry: false,
    queryFn: ({ signal }) => readAppCodeStatus(id ?? "", signal),
  });
  // One more read once the code's time is up catches a redeem in its last
  // seconds, between the final poll and the deadline.
  const refetchStatus = status.refetch;
  useEffect(() => {
    if (!live && id) void refetchStatus();
  }, [live, id, refetchStatus]);
  const heading = useRef<HTMLHeadingElement>(null);
  const used = status.data?.state === "used" ? status.data : null;
  // The redeem added a device and its session: the lists below show them.
  useEffect(() => {
    if (!used) return;
    heading.current?.focus();
    void client.invalidateQueries({ queryKey: ["own-app-keys"] });
    void client.invalidateQueries({ queryKey: ["login-sessions"] });
  }, [used, client]);
  // Undo revokes the device, and the person key the redeem enrolled when
  // the account had none, so whoever scanned it can add no other device.
  const remove = useMutation({
    retry: false,
    mutationFn: () =>
      v2("POST /api/v2/auth/app-codes/{id}/undo", {
        path: { id: id ?? "" },
        retryAuthentication: false,
      }),
    onSettled: () => {
      void client.invalidateQueries({ queryKey: ["own-app-keys"] });
      void client.invalidateQueries({ queryKey: ["login-sessions"] });
    },
  });

  if (!used) {
    // The server's word ends the code at once: expired, or a code it no
    // longer knows (cleaned up, or this session can't read it).
    const ended =
      status.data?.state === "expired" ||
      (status.error instanceof V2ProblemError && status.error.problemType === "app_code_invalid");
    return (
      <SessionCodeStep
        key={ended ? "ended" : "live"}
        appCode={appCode}
        expiresAt={ended ? Date.now() : expiresAt}
        onRenew={onRenew}
        renewing={renewing}
        setup
      />
    );
  }
  const device = used.device?.name || t("web.settings.setupDevice.unknownDevice");
  return (
    <section aria-live="polite" className="min-w-0 space-y-3 wrap-anywhere">
      <h2 ref={heading} tabIndex={-1} className="text-lg font-semibold outline-none">
        {remove.isSuccess
          ? t("web.settings.setupDevice.removed", { device })
          : t("web.settings.setupDevice.usedTitle", { device })}
      </h2>
      {!remove.isSuccess && (
        <p className="text-muted-foreground text-sm">
          {t("web.settings.setupDevice.usedBy", { device })}
        </p>
      )}
      {remove.data?.person_key_replaced && (
        <p role="alert" className="text-sm">
          {t("web.settings.setupDevice.keyReplaced")}
        </p>
      )}
      <div className="flex flex-wrap gap-3">
        <Button
          type="button"
          className="h-auto min-h-9 whitespace-normal"
          onClick={onRenew}
          disabled={renewing}
        >
          {t("web.settings.setupDevice.another")}
        </Button>
        {!remove.isSuccess && (
          <Button
            type="button"
            variant="outline"
            className="h-auto min-h-9 whitespace-normal"
            disabled={remove.isPending}
            onClick={() => remove.mutate()}
          >
            {t("web.settings.setupDevice.notYou")}
          </Button>
        )}
      </div>
      {remove.isError && (
        <p role="alert" className="text-destructive text-sm">
          {t("web.settings.setupDevice.removeFailed")}
        </p>
      )}
    </section>
  );
}
