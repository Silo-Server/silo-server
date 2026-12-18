import { useState, type ReactNode } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import type { RequestTarget } from "@/api/types";
import { confirmAdminOrderRejectionV2, recheckAdminOrderV2 } from "@/api/v2/adminRequests";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { invalidateRequestSurfaces } from "@/hooks/queries/useRequests";
import { useT } from "@/i18n";
import { formatTargetStatus, rejectionAttempt } from "./requestQueueModel";

export function RequestOrderRecovery({
  target,
  closeButton,
}: {
  target: RequestTarget;
  closeButton: ReactNode;
}) {
  const t = useT();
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
          {t("web.admin.requests.order.check")}
        </Button>
        {closeButton}
      </div>
      <div role="status" className="text-muted-foreground">
        {action.error
          ? action.error.message
          : action.data
            ? action.data.dispatch === "uncertain"
              ? t("web.admin.requests.order.uncertain")
              : action.data.dispatch === "sending"
                ? t("web.admin.requests.order.sending")
                : action.data.dispatch === "accepted"
                  ? t("web.admin.requests.order.accepted")
                  : formatTargetStatus(
                      action.data.status as RequestTarget["status"],
                      action.data.dispatch,
                    )
            : t("web.admin.requests.order.hint")}
      </div>
      {attempt !== undefined ? (
        <div className="border-border space-y-2 rounded-md border p-3">
          <label className="flex items-start gap-2">
            <Checkbox
              className="mt-0.5"
              checked={confirmed}
              onCheckedChange={(checked) => setConfirmed(checked === true)}
            />
            {t("web.admin.requests.order.confirm")}
          </label>
          <p className="text-muted-foreground">{t("web.admin.requests.order.explain")}</p>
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
            {t("web.admin.requests.order.reject")}
          </Button>
        </div>
      ) : null}
    </div>
  );
}
