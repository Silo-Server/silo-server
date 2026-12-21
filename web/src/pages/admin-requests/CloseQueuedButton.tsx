import { useState } from "react";
import { CircleX } from "lucide-react";
import type { MediaRequest, RequestTarget } from "@/api/types";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { requestActionTitle } from "@/lib/requestOptions";
import type { RequestQueueActionHandlers } from "./RequestActionButtons";
import { targetServerName } from "./requestQueueModel";

export function CloseQueuedButton({
  request,
  target,
  handlers,
}: {
  request: MediaRequest;
  target?: RequestTarget;
  handlers: RequestQueueActionHandlers;
}) {
  const [open, setOpen] = useState(false);
  const t = useT();
  const busy = handlers.locked || !!handlers.busyAction(request.id);
  const label = target
    ? t("web.admin.requests.close.copy")
    : t("web.admin.requests.reasonDialog.close.confirm");
  const copy =
    target &&
    [target.variant, target.quality, targetServerName(target)].filter(Boolean).join(" · ");
  const title = target ? request.title : requestActionTitle(request);
  return (
    <>
      <Button
        type="button"
        variant="outline"
        size="sm"
        disabled={busy}
        aria-label={
          copy
            ? t("web.admin.requests.action.ariaLabel", { action: label, title: copy })
            : undefined
        }
        onClick={() => setOpen(true)}
      >
        <CircleX aria-hidden="true" />
        {label}
      </Button>
      <ConfirmDialog
        open={open}
        onOpenChange={setOpen}
        title={
          target ? t("web.admin.requests.close.copyTitle") : t("web.admin.requests.close.title")
        }
        description={
          copy
            ? t("web.admin.requests.close.copyDescription", { title, copy })
            : t("web.admin.requests.close.description", { title })
        }
        confirmLabel={label}
        confirmDisabled={busy}
        variant="destructive"
        onConfirm={() => handlers.close(request, target)}
      />
    </>
  );
}
