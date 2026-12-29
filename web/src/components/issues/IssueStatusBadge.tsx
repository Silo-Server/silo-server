import type { IssueStatus } from "@/api/v2/issues";
import { Badge } from "@/components/ui/badge";
import { useAppLanguage } from "@/i18n";
import { issueStatusLabel } from "@/lib/issueText";

/** An issue's status, shared by the viewer's issues and the admin queue. */
export function IssueStatusBadge({ status }: { status: IssueStatus }) {
  // issueStatusLabel is a plain helper; follow the app language.
  useAppLanguage();
  return (
    <Badge
      variant={status === "open" ? "default" : status === "resolved" ? "secondary" : "outline"}
    >
      {issueStatusLabel(status)}
    </Badge>
  );
}
