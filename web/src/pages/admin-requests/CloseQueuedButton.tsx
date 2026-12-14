import { useState } from "react";
import { CircleX } from "lucide-react";
import type { MediaRequest, RequestTarget } from "@/api/types";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { useServerText, useT } from "@/i18n";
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
  const text = useServerText();
  const busy = handlers.locked || !!handlers.busyAction(request.id);
  const label = target
    ? text("web.admin.requests.close.copy", undefined, "Close copy")
    : t("web.admin.requests.reasonDialog.close.confirm");
  const copy =
    target &&
    [target.variant, target.quality, targetServerName(target)].filter(Boolean).join(" · ");
  const title = request.title;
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
          target
            ? text("web.admin.requests.close.copyTitle", undefined, "Close this copy?")
            : text("web.admin.requests.close.title", undefined, "Close this request?")
        }
        description={
          copy
            ? text(
                "web.admin.requests.close.copyDescription",
                { title, copy },
                `Silo will stop tracking only this copy of “${title}” (${copy}). It can be requested again. Other copies and the order on the server will stay unchanged.`,
              )
            : text(
                "web.admin.requests.close.description",
                { title },
                `Silo will stop tracking all outstanding copies of “${title}”. They can be requested again. Available copies and orders in Radarr, Sonarr or Seerr will stay unchanged.`,
              )
        }
        confirmLabel={label}
        confirmDisabled={busy}
        variant="destructive"
        onConfirm={() => handlers.close(request, target)}
      />
    </>
  );
}
