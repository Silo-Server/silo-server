import { useState, type ReactNode } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import type { RequestTarget } from "@/api/types";
import { confirmAdminOrderRejectionV2, recheckAdminOrderV2 } from "@/api/v2/adminRequests";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { invalidateRequestSurfaces } from "@/hooks/queries/useRequests";
import { useServerText } from "@/i18n";
import { formatTargetStatus, rejectionAttempt } from "./requestQueueModel";

export function RequestOrderRecovery({
  target,
  closeButton,
}: {
  target: RequestTarget;
  closeButton: ReactNode;
}) {
  const text = useServerText();
  const [confirmed, setConfirmed] = useState(false);
  const queryClient = useQueryClient();
  const action = useMutation({
    retry: false,
    mutationFn: (attempt: number | undefined) =>
      attempt === undefined
        ? recheckAdminOrderV2(target.request_id, target.id)
        : confirmAdminOrderRejectionV2(target.request_id, target.id, attempt),
    onSettled: () => invalidateRequestSurfaces(queryClient),
  });
  const attempt = rejectionAttempt(target.dispatch, action.data);
  return (
    <div className="max-w-[calc(100vw-6rem)] space-y-2 text-xs wrap-anywhere whitespace-normal">
      <div className="flex flex-wrap gap-2">
        <Button
          type="button"
          size="sm"
          variant="outline"
          disabled={action.isPending}
          onClick={() => {
            setConfirmed(false);
            action.mutate(undefined);
          }}
        >
          <RefreshCw className={action.isPending ? "animate-spin" : ""} aria-hidden="true" />
          {text("web.admin.requests.order.check", undefined, "Check order")}
        </Button>
        {closeButton}
      </div>
      <div role="status" className="text-muted-foreground">
        {action.error
          ? action.error.message
          : action.data
            ? action.data.dispatch === "uncertain"
              ? text(
                  "web.admin.requests.order.uncertain",
                  undefined,
                  "Check the server directly before marking this order as rejected.",
                )
              : action.data.dispatch === "sending"
                ? text(
                    "web.admin.requests.order.sending",
                    undefined,
                    "The order is still being sent. Check again in a moment.",
                  )
                : action.data.dispatch === "accepted"
                  ? text(
                      "web.admin.requests.order.accepted",
                      undefined,
                      "The provider accepted this order. Silo is waiting for a matching library file.",
                    )
                  : formatTargetStatus(
                      action.data.status as RequestTarget["status"],
                      action.data.dispatch,
                    )
            : text(
                "web.admin.requests.order.hint",
                undefined,
                "Check the provider and library without sending another order.",
              )}
      </div>
      {attempt !== undefined ? (
        <div className="border-border space-y-2 rounded-md border p-3">
          <label className="flex items-start gap-2">
            <Checkbox
              className="mt-0.5"
              checked={confirmed}
              onCheckedChange={(checked) => setConfirmed(checked === true)}
            />
            {text(
              "web.admin.requests.order.confirm",
              undefined,
              "I checked the provider and confirmed it did not accept this order.",
            )}
          </label>
          <p className="text-muted-foreground">
            {text(
              "web.admin.requests.order.explain",
              undefined,
              "This marks the order as failed. It does not send another order.",
            )}
          </p>
          <Button
            type="button"
            size="sm"
            variant="destructive"
            disabled={!confirmed || action.isPending}
            onClick={() => {
              setConfirmed(false);
              action.mutate(attempt);
            }}
          >
            {text("web.admin.requests.order.reject", undefined, "Mark as rejected")}
          </Button>
        </div>
      ) : null}
    </div>
  );
}
