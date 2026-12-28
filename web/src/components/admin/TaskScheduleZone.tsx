import type { TriggerConfig } from "@/api/types";
import { useAdminCollectionCapabilities } from "@/hooks/queries/admin/collections";
import { useAppLanguage } from "@/i18n";
import { serverTimeLabel } from "@/lib/collections/copy";

export function TaskScheduleZone({ triggers }: { triggers: TriggerConfig[] }) {
  useAppLanguage();
  const timed = triggers.some(({ type }) => type === "daily" || type === "weekly");
  // Collection schedules and task triggers both use the server's local clock.
  const { data } = useAdminCollectionCapabilities(timed);
  if (!timed) return null;
  return (
    <span className="text-muted-foreground block text-xs wrap-anywhere">
      {serverTimeLabel(data?.schedule_time_zone)}
    </span>
  );
}
