import type { AdminIssueTracker } from "@/api/v2/adminIssues";
import { Badge } from "@/components/ui/badge";
import { useT } from "@/i18n";
import { TRACKER_STATE_LABELS } from "./issueModel";

/** Where a problem stands in the outside tracker; nothing when it isn't mirrored. */
export function TrackerStateBadge({ tracker }: { tracker: AdminIssueTracker }) {
  const t = useT();
  if (tracker.state === "none") return null;
  const trouble = tracker.state === "failed" || tracker.state === "unsupported";
  return (
    <Badge variant={trouble ? "destructive" : "outline"} className="text-[0.6875rem]">
      {t(TRACKER_STATE_LABELS[tracker.state])}
    </Badge>
  );
}
