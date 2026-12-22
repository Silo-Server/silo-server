import { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router";
import { readAppCodeStatus, type AppCodeStatus, type SessionAppCode } from "@/api/v2/appCodes";
import { v2, V2ProblemError } from "@/api/v2/request";
import { SessionCodeStep } from "@/components/appKeys/AppCodeStep";
import { ownDevicesPath } from "@/components/appKeys/devicePaths";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";

/** How often the panel asks whether the code was used while it shows one. */
export const SETUP_STATUS_POLL_MS = 3_000;

/**
 * How long the panel keeps asking after the code's deadline: a redeem that
 * spent the code just before it may still be committing, and a read may have
 * failed, so "expired" is not final until this has passed.
 */
export const SETUP_STATUS_GRACE_MS = 30_000;

type Props = {
  appCode: SessionAppCode;
  expiresAt: number;
  /** Shows a new code: after expiry, or "Set up another device" once used. */
  onRenew: () => void;
  renewing: boolean;
  /** Replaces the code after a tap on its nearly expired setup link. */
  onTapRenew?: () => void;
  /** This code replaced one whose setup link was tapped too close to its end. */
  renewedByTap?: boolean;
};

/**
 * The Set up a phone or tablet panel's code: the scan code while it is good,
 * then, once the Silo app redeems it or signs in with it, which device it set
 * up, with "Not you? Remove it" for a code someone else scanned. The status read answers only
 * the session that issued the code. Polling stops once the code is used, or a
 * short grace after its deadline, so a code never refreshes itself on an
 * unattended screen.
 */
export function SetupCodeStep({
  appCode,
  expiresAt,
  onRenew,
  renewing,
  onTapRenew,
  renewedByTap,
}: Props) {
  const t = useT();
  const client = useQueryClient();
  const id = appCode.id;
  const pollUntil = expiresAt + SETUP_STATUS_GRACE_MS;
  const [polling, setPolling] = useState(() => pollUntil > Date.now());
  useEffect(() => {
    const timer = window.setTimeout(() => setPolling(false), Math.max(0, pollUntil - Date.now()));
    return () => window.clearTimeout(timer);
  }, [pollUntil]);
  const status = useQuery<AppCodeStatus>({
    queryKey: ["app-code-status", id],
    enabled: Boolean(id),
    // Keep asking through failed reads, and through "expired" during the
    // grace, until the code is used or the grace ends.
    refetchInterval: (query) =>
      polling && query.state.data?.state !== "used" ? SETUP_STATUS_POLL_MS : false,
    retry: false,
    queryFn: ({ signal }) => readAppCodeStatus(id ?? "", signal),
  });
  const heading = useRef<HTMLHeadingElement>(null);
  const used = status.data?.state === "used" ? status.data : null;
  // The redeem added a device and its session: the lists below show them.
  useEffect(() => {
    if (!used) return;
    heading.current?.focus();
    void client.invalidateQueries({ queryKey: ["own-app-keys"] });
    void client.invalidateQueries({ queryKey: ["login-sessions"] });
  }, [used, client]);
  // Undo signs out the session the code was traded for or, for an app-key
  // redeem, revokes the device and the person key the redeem enrolled when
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
    // Once the grace is over the outcome may still be unknown (a late
    // commit, or failed reads): the person can ask once more. A code the
    // server no longer knows can't be checked.
    const gone =
      status.error instanceof V2ProblemError && status.error.problemType === "app_code_invalid";
    return (
      <>
        <SessionCodeStep
          key={ended ? "ended" : "live"}
          appCode={appCode}
          expiresAt={ended ? 0 : expiresAt}
          onRenew={onRenew}
          renewing={renewing}
          onTapRenew={onTapRenew}
          renewedByTap={renewedByTap}
          setup
        />
        {!polling && !gone && (
          <Button
            type="button"
            variant="link"
            className="h-auto px-0 whitespace-normal"
            disabled={status.isFetching}
            onClick={() => void status.refetch()}
          >
            {t("web.settings.setupDevice.checkAgain")}
          </Button>
        )}
      </>
    );
  }
  // An app without app keys traded the code for a session: the server names
  // that session instead of a device key, and the undo signs it out.
  const device =
    used.device?.name || used.session?.device_name || t("web.settings.setupDevice.unknownDevice");
  // The code was cleaned up (or redeemed by a replica that recorded nothing):
  // retrying can't help, the device list can.
  const undoUnavailable =
    remove.error instanceof V2ProblemError && remove.error.problemType === "app_code_invalid";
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
      {remove.isSuccess && !used.session && (
        // The undo removes the device, not what it set up while signed in.
        // A session a setup code opened can set nothing up.
        <p className="text-sm">
          {t("web.settings.setupDevice.removedLeftover", {
            device,
            devices: (chunks) => (
              <Link to={ownDevicesPath()} className="underline underline-offset-4">
                {chunks}
              </Link>
            ),
            sessions: (chunks) => (
              <Link to="/settings/sessions" className="underline underline-offset-4">
                {chunks}
              </Link>
            ),
          })}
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
        {!remove.isSuccess && !undoUnavailable && (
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
          {undoUnavailable
            ? t("web.settings.setupDevice.undoUnavailable")
            : t("web.settings.setupDevice.removeFailed")}
        </p>
      )}
    </section>
  );
}
