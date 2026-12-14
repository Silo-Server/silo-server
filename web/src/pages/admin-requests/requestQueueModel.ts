import type { MediaRequest, RequestMediaType, RequestTarget } from "@/api/types";
import type { AdminRequestQueueView } from "@/api/v2/adminRequests";
import { serverText, t, type MessageKey, type Translate } from "@/i18n";
import { canWithdrawRequest } from "@/lib/mediaRequests";

export type { AdminRequestQueueView as RequestQueueView };

export const DELIVERY_VIEWS = [
  { value: "all", label: "web.admin.requests.queue.media.all" },
  { value: "queued", label: "web.requests.status.queued" },
  { value: "available", label: "web.requests.status.available" },
] as const;

export const ADMIN_VIEWS: readonly {
  value: AdminRequestQueueView;
  label: MessageKey;
  empty: MessageKey;
}[] = [
  {
    value: "needs_approval",
    label: "web.admin.requests.queue.view.needsApproval",
    empty: "web.admin.requests.queue.view.needsApprovalEmpty",
  },
  {
    value: "in_progress",
    label: "web.admin.requests.queue.view.inProgress",
    empty: "web.admin.requests.queue.view.inProgressEmpty",
  },
  {
    value: "failed",
    label: "web.admin.requests.queue.view.failed",
    empty: "web.admin.requests.queue.view.failedEmpty",
  },
  {
    value: "done",
    label: "web.admin.requests.queue.view.done",
    empty: "web.admin.requests.queue.view.doneEmpty",
  },
];

export function parseRequestQueueView(
  value: string | null,
  fulfillmentViews: boolean,
): AdminRequestQueueView {
  if (fulfillmentViews && (value === "queued" || value === "available")) return value;
  return ADMIN_VIEWS.find((view) => view.value === value)?.value ?? "all";
}

/**
 * The view a request belongs to, by the server's own rule: needs approval
 * (pending), in progress (approved, queued or downloading), failed, and done
 * (completed, or closed by a decline or cancellation).
 */
export function requestQueueView(
  request: Pick<MediaRequest, "status" | "outcome">,
): "needs_approval" | "failed" | "done" | "in_progress" {
  switch (request.outcome) {
    case "failed":
      return "failed";
    case "declined":
    case "cancelled":
      return "done";
  }
  if (request.status === "pending") return "needs_approval";
  if (request.status === "completed") return "done";
  return "in_progress";
}

export type RequestQueueAction = "approve" | "decline" | "retry" | "cancel";

/**
 * What an admin can do with a request, by its view and the server's rules:
 * approve or decline what needs approval; cancel what is in progress while
 * nothing has been sent for it; retry or close (cancel) what failed.
 */
export function requestQueueActions(
  request: Pick<
    MediaRequest,
    "status" | "outcome" | "targets" | "can_withdraw_prepared" | "can_retry_required"
  >,
): RequestQueueAction[] {
  const withdrawable = canWithdrawRequest(request);
  switch (requestQueueView(request)) {
    case "needs_approval":
      return withdrawable ? ["approve", "decline"] : [];
    case "in_progress":
      if (request.can_retry_required) return ["retry"];
      return withdrawable ? ["cancel"] : [];
    case "failed":
      return ["retry", "cancel"];
    case "done":
      return [];
  }
}

const EVENT_LABELS: Record<string, MessageKey> = {
  created: "web.admin.requests.event.created",
  approved: "web.admin.requests.event.approved",
  // The server records an admin's approval as a status change, and an
  // automatic one as `approved`.
  status_approved: "web.admin.requests.event.approved",
  status_queued: "web.admin.requests.event.queued",
  status_downloading: "web.admin.requests.event.downloading",
  status_completed: "web.admin.requests.event.downloaded",
  available_in_library: "web.admin.requests.event.inLibrary",
  outcome_declined: "web.admin.requests.event.declined",
  outcome_cancelled: "web.admin.requests.event.cancelled",
  outcome_failed: "web.admin.requests.event.failed",
  retried: "web.admin.requests.event.retried",
  submit_deferred: "web.admin.requests.event.deferred",
};

/** A history entry's type in plain words; a type this client doesn't know shows as it is. */
export function formatRequestEventType(type: string): string {
  if (type === "request_closed")
    return serverText("web.admin.requests.event.requestClosed", undefined, "Request closed");
  if (type === "copy_closed")
    return serverText("web.admin.requests.event.copyClosed", undefined, "Copy closed");
  if (type === "options_updated")
    return serverText("web.admin.requests.options.updated", undefined, "Request options updated");
  if (type === "order_unconfirmed")
    return serverText(
      "web.admin.requests.order.unconfirmed",
      undefined,
      "Unable to confirm request",
    );
  if (type === "order_reused")
    return serverText("web.admin.requests.order.reused", undefined, "Reused existing entry");
  if (type === "order_retired")
    return serverText("web.admin.requests.order.retired", undefined, "Order retired");
  if (type === "order_rechecked")
    return serverText("web.admin.requests.order.checked", undefined, "Order checked");
  if (type === "order_rejection_confirmed")
    return serverText(
      "web.admin.requests.order.rejection_confirmed",
      undefined,
      "Rejection confirmed",
    );
  const label = Object.hasOwn(EVENT_LABELS, type) ? EVENT_LABELS[type] : undefined;
  return label ? t(label) : type;
}

/** The account a `?user=` link names, or undefined for anything but a positive ID. */
export function parseRequestQueueUser(value: string | null): number | undefined {
  if (!value || !/^[1-9][0-9]{0,9}$/.test(value)) return undefined;
  const id = Number(value);
  // Account IDs are 4-byte integers on the server.
  return id <= 2_147_483_647 ? id : undefined;
}

export type RequestQueueMediaFilter = RequestMediaType | "all";

/** An account's name when its username isn't known: "User 7". */
export function accountFallback(translate: Translate, id: number) {
  return translate("web.admin.requests.userFallback", { id });
}

/** A target's server, falling back to the kind of integration. */
export function targetServerName(
  target: Pick<RequestTarget, "instance_name" | "integration_kind">,
) {
  return (
    target.instance_name || target.integration_kind || t("web.admin.requests.target.unknownServer")
  );
}

/** The request's own closing reason, or the error that stopped it. */
export function requestProblemText(
  request: Pick<MediaRequest, "outcome_reason" | "last_error">,
): { text: string; error: boolean } | null {
  if (request.last_error) return { text: request.last_error, error: true };
  if (request.outcome_reason) return { text: request.outcome_reason, error: false };
  return null;
}

// These stored messages repeat the uncertainty warning. Keep any more
// specific diagnostic, including errors returned by the server on recheck.
export function targetErrorDetail(target: Pick<RequestTarget, "dispatch" | "last_error">) {
  if (
    target.dispatch === "uncertain" &&
    (target.last_error === "Awaiting provider confirmation" ||
      target.last_error ===
        "No acknowledgement. Check the original provider before confirming rejection.")
  ) {
    return undefined;
  }
  return target.last_error;
}

export function rejectionAttempt(
  dispatch: string | undefined,
  lookup?: { dispatch: string; attempt: number },
) {
  if (dispatch === "uncertain" && lookup?.dispatch === "uncertain" && lookup.attempt > 0)
    return lookup.attempt;
  return undefined;
}

type Fulfillment = "available" | "queued";
type Copy = Pick<
  RequestTarget,
  "status" | "dispatch" | "external_id" | "optional" | "library_verified" | "closed"
>;

/** Only a single-copy legacy request may use the title-level catalog match. */
export function singleCopyAvailable(
  request: Pick<MediaRequest, "state"> & { targets?: readonly Copy[] },
) {
  return request.targets?.length === 1 && request.state === "available";
}

export function targetFulfillment(target: Copy, singleAvailable = false): Fulfillment | undefined {
  if (target.closed) return undefined;
  if (
    target.dispatch === "verified" ||
    (!target.dispatch && (target.library_verified || singleAvailable))
  )
    return "available";
  if (target.status === "failed") return undefined;
  if (target.dispatch === "accepted") return "queued";
  if (!target.dispatch && target.external_id) return "queued";
}

/** A provider's completion alone doesn't establish that Silo found the file. */
export function fulfillmentSummary(
  request: Pick<MediaRequest, "status" | "outcome" | "state"> & {
    targets?: readonly Copy[];
  },
) {
  const targets = request.targets?.filter((target) => !target.closed) ?? [];
  const singleAvailable = singleCopyAvailable(request);
  const available = targets.filter(
    (target) => targetFulfillment(target, singleAvailable) === "available",
  ).length;
  const required = targets.filter((target) => !target.optional);
  let status: Fulfillment | undefined;
  if (request.outcome === "active" && request.status !== "pending") {
    const planned = targets.some((target) => target.dispatch);
    const legacyAvailable =
      (request.targets?.length ?? 0) > 1
        ? targets.length > 0 && available === targets.length
        : request.state === "available";
    if (planned ? request.status === "completed" && available > 0 : legacyAvailable) {
      status = "available";
    } else if (required.some((target) => targetFulfillment(target, singleAvailable) === "queued")) {
      status = "queued";
    }
  }
  return { status, available, total: targets.length };
}

export function formatTargetStatus(status: RequestTarget["status"], dispatch?: string): string {
  const delivery = targetFulfillment({ status, dispatch });
  if (delivery === "available") return t("web.requests.status.available");
  if (delivery === "queued") return t("web.requests.status.queued");
  if (dispatch === "uncertain" || dispatch === "sending")
    return t("web.requests.hub.needsAttention");
  if (dispatch === "rejected" || status === "failed") return t("web.admin.requests.target.failed");
  return t("web.admin.requests.queue.notSent");
}
