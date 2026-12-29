import type { TriggerConfig } from "@/api/types";
import { useAdminCollectionCapabilities } from "@/hooks/queries/admin/collections";
import { useAppLanguage } from "@/i18n";
import { serverTimeLabel } from "@/lib/collections/copy";
import { cn } from "@/lib/utils";

const SEPARATOR = "· ";

/** `inline` continues the task list's "·" line instead of starting its own. */
export function TaskScheduleZone({
  triggers,
  inline = false,
}: {
  triggers: TriggerConfig[];
  inline?: boolean;
}) {
  useAppLanguage();
  const timed = triggers.some(({ type }) => type === "daily" || type === "weekly");
  // Collection schedules and task triggers both use the server's local clock.
  const { data } = useAdminCollectionCapabilities(timed);
  if (!timed) return null;
  return (
    <span className={cn("text-muted-foreground text-xs wrap-anywhere", inline ? "ms-2" : "block")}>
      {inline && SEPARATOR}
      {serverTimeLabel(data?.schedule_time_zone)}
    </span>
  );
}
