import { useId, useState } from "react";
import type { ReactNode } from "react";
import { AlertTriangle, Film } from "lucide-react";
import type { MediaRequest, RequestTarget } from "@/api/types";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { numberText, useServerText, useT } from "@/i18n";
import { formatRequestOutcome, tmdbImageURL } from "@/lib/mediaRequests";
import { cn } from "@/lib/utils";
import {
  fulfillmentSummary,
  targetFulfillment,
  formatTargetStatus,
  formatRequestEventType,
  targetErrorDetail,
  requestProblemText,
} from "./requestQueueModel";

export function RowsSkeleton({ rows = 5 }: { rows?: number }) {
  return (
    <div className="space-y-2">
      {Array.from({ length: rows }).map((_, index) => (
        <Skeleton key={index} className="h-16 rounded-lg" />
      ))}
    </div>
  );
}

export function EmptyPanel({
  title,
  detail,
  children,
}: {
  title: string;
  detail: string;
  children?: ReactNode;
}) {
  return (
    <div className="border-border bg-card flex flex-col items-center justify-center gap-2 rounded-lg border px-4 py-10 text-center">
      <p className="text-sm font-semibold">{title}</p>
      <p className="text-muted-foreground max-w-sm text-sm">{detail}</p>
      {children}
    </div>
  );
}

/** A request's TMDB poster, or a plain tile when it has none. */
export function RequestPoster({
  request,
  size = "w92",
  className,
}: {
  request: Pick<MediaRequest, "poster_path">;
  size?: string;
  className?: string;
}) {
  const src = tmdbImageURL(request.poster_path, size);
  return (
    <div
      className={cn(
        "bg-muted text-muted-foreground flex aspect-[2/3] shrink-0 items-center justify-center overflow-hidden rounded-md",
        className,
      )}
    >
      {src ? (
        <img src={src} alt="" loading="lazy" className="h-full w-full object-cover" />
      ) : (
        <Film className="h-4 w-4" aria-hidden="true" />
      )}
    </div>
  );
}

function DeliveryLabel({ status }: { status: "queued" | "available" }) {
  const t = useT();
  return (
    <span
      className={cn(
        "inline-flex items-center gap-1.5 text-xs font-medium",
        status === "queued" ? "text-info" : "text-success",
      )}
    >
      <span className="size-1.5 shrink-0 rounded-full bg-current" />
      {status === "queued" ? t("web.requests.status.queued") : t("web.requests.status.available")}
    </span>
  );
}

export function RequestStateSummary({ request }: { request: MediaRequest }) {
  const t = useT();
  const text = useServerText();
  const { status, available, total } = fulfillmentSummary(request);
  const problem = requestProblemText(request);
  const attention = request.targets?.some(
    (target) =>
      !target.closed &&
      (target.dispatch === "uncertain" ||
        target.dispatch === "sending" ||
        target.status === "failed" ||
        target.last_error),
  );
  return (
    <>
      {status ? <DeliveryLabel status={status} /> : null}
      {!status && request.outcome !== "active" ? (
        <span className="text-muted-foreground">
          {request.outcome === "cancelled" && request.targets?.some((target) => target.closed)
            ? text("web.admin.requests.target.closed", undefined, "Closed")
            : formatRequestOutcome(request.outcome)}
        </span>
      ) : attention ? (
        <span className="text-destructive text-xs">{t("web.requests.hub.needsAttention")}</span>
      ) : !status ? (
        <span className="text-muted-foreground">
          {request.status === "pending"
            ? t("web.admin.requests.queue.view.needsApproval")
            : t("web.admin.requests.queue.notSent")}
        </span>
      ) : null}
      {total > 1 ? (
        <span className="text-muted-foreground tabular-nums">
          {text(
            "web.admin.requests.queue.availableCount",
            { available: numberText(available), total: numberText(total) },
            `${numberText(available)} of ${numberText(total)} available`,
          )}
        </span>
      ) : null}
      {problem ? (
        <p
          className={cn(
            "line-clamp-2 text-xs wrap-anywhere",
            problem.error ? "text-destructive" : "text-muted-foreground",
          )}
        >
          {problem.text}
        </p>
      ) : null}
    </>
  );
}

export function TargetVersion({ target }: { target: Pick<RequestTarget, "quality" | "variant"> }) {
  const t = useT();
  return (
    <span className="font-medium break-words">
      {target.variant || target.quality || t("web.admin.requests.detail.section.request")}
      {target.variant && target.quality && target.quality !== target.variant ? (
        <Badge
          variant="secondary"
          className="text-muted-foreground ms-1.5 rounded px-1.5 py-0 text-[0.6875rem] font-normal"
        >
          {target.quality}
        </Badge>
      ) : null}
    </span>
  );
}

export function TargetWarning({ target }: { target: RequestTarget }) {
  const text = useServerText();
  const uncertain = target.dispatch === "uncertain";
  const detail = targetErrorDetail(target);
  if (!uncertain && !detail) return null;
  return (
    <div className="text-destructive col-span-full flex max-w-[calc(100vw-6rem)] items-start gap-1.5 text-xs wrap-anywhere whitespace-normal">
      <AlertTriangle className="mt-0.5 size-3 shrink-0" aria-hidden="true" />
      <div className="space-y-1">
        {uncertain ? (
          <>
            <p className="font-medium">{formatRequestEventType("order_unconfirmed")}</p>
            <p className="text-muted-foreground">
              {text(
                "web.admin.requests.order.unconfirmedHint",
                undefined,
                "We couldn't confirm whether the server accepted this request. Check the order before retrying.",
              )}
            </p>
          </>
        ) : null}
        {detail ? <p>{detail}</p> : null}
      </div>
    </div>
  );
}

export function TargetStatusBadge({
  target,
  singleAvailable,
}: {
  target: RequestTarget;
  singleAvailable: boolean;
}) {
  const text = useServerText();
  if (target.closed)
    return (
      <span className="text-muted-foreground text-xs">
        {text("web.admin.requests.target.closed", undefined, "Closed")}
      </span>
    );
  const delivery = targetFulfillment(target, singleAvailable);
  return delivery ? (
    <DeliveryLabel status={delivery} />
  ) : (
    <span className="text-muted-foreground text-xs">
      {formatTargetStatus(target.status, target.dispatch)}
    </span>
  );
}

/**
 * Asks for the optional note a decline or cancellation carries. The note
 * starts empty each time the dialog opens.
 */
export function ReasonDialog({
  open,
  title,
  description,
  confirmLabel,
  pending = false,
  onConfirm,
  onOpenChange,
}: {
  open: boolean;
  title: string;
  description: string;
  confirmLabel: string;
  pending?: boolean;
  onConfirm: (reason: string) => void;
  onOpenChange: (open: boolean) => void;
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent>
        {open ? (
          <ReasonForm
            title={title}
            description={description}
            confirmLabel={confirmLabel}
            pending={pending}
            onConfirm={onConfirm}
            onCancel={() => onOpenChange(false)}
          />
        ) : null}
      </DialogContent>
    </Dialog>
  );
}

function ReasonForm({
  title,
  description,
  confirmLabel,
  pending,
  onConfirm,
  onCancel,
}: {
  title: string;
  description: string;
  confirmLabel: string;
  pending: boolean;
  onConfirm: (reason: string) => void;
  onCancel: () => void;
}) {
  const t = useT();
  const id = useId();
  const [reason, setReason] = useState("");
  return (
    <form
      className="grid gap-4"
      onSubmit={(event) => {
        event.preventDefault();
        onConfirm(reason.trim());
      }}
    >
      <DialogHeader>
        <DialogTitle>{title}</DialogTitle>
        <DialogDescription>{description}</DialogDescription>
      </DialogHeader>
      <div className="grid gap-2">
        <Label htmlFor={id} className="text-sm">
          {t("web.admin.requests.reason.label")}
        </Label>
        <textarea
          id={id}
          className="border-input bg-background text-foreground focus-visible:ring-ring min-h-[88px] w-full rounded-md border px-3 py-2 text-sm focus-visible:ring-2 focus-visible:outline-none"
          value={reason}
          onChange={(event) => setReason(event.target.value)}
          placeholder={t("web.admin.requests.reason.placeholder")}
        />
      </div>
      <DialogFooter>
        <Button type="button" variant="ghost" onClick={onCancel}>
          {t("web.admin.requests.reason.keep")}
        </Button>
        <Button type="submit" disabled={pending}>
          {confirmLabel}
        </Button>
      </DialogFooter>
    </form>
  );
}
