import type { AdminIssueTrackerState } from "@/api/v2/adminIssues";
import type { MessageKey } from "@/i18n";

export const TRACKER_STATE_LABELS: Record<AdminIssueTrackerState, MessageKey> = {
  none: "web.admin.issues.tracker.state.none",
  pending: "web.admin.issues.tracker.state.pending",
  sent: "web.admin.issues.tracker.state.sent",
  unsupported: "web.admin.issues.tracker.state.unsupported",
  failed: "web.admin.issues.tracker.state.failed",
  detached: "web.admin.issues.tracker.state.detached",
};

/** States an admin can send to the tracker again. */
export function canForwardTracker(state: AdminIssueTrackerState): boolean {
  return state === "failed" || state === "unsupported";
}
