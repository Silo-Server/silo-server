import type { TriggerConfig } from "@/api/types";
import { useAdminCollectionCapabilities } from "@/hooks/queries/admin/collections";
import { useAppLanguage, useT } from "@/i18n";
import { serverTimeLabel } from "@/lib/collections/copy";
import { formatTime } from "@/lib/datetime";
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

/**
 * A daily or weekly time on the admin's own clock, when that differs from the
 * server's. The text has no room for a weekday, so a weekly time that falls on
 * another day there is left out.
 */
export function TriggerLocalTime({ trigger }: { trigger: TriggerConfig }) {
  const t = useT();
  const { data } = useAdminCollectionCapabilities();
  const zone = /^([+-])(\d{2}):(\d{2})$/.exec(data?.schedule_time_zone?.utc_offset ?? "");
  const time = /^(\d{2}):(\d{2})/.exec(trigger.time_of_day ?? "00:00");
  if (!zone || !time) return null;
  const serverOffset = (Number(zone[2]) * 60 + Number(zone[3])) * (zone[1] === "-" ? -1 : 1);
  const now = new Date();
  if (serverOffset === -now.getTimezoneOffset()) return null;
  const minutes = Number(time[1]) * 60 + Number(time[2]) - serverOffset - now.getTimezoneOffset();
  if (trigger.type === "weekly" && (minutes < 0 || minutes >= 24 * 60)) return null;
  const local = new Date(now.getFullYear(), now.getMonth(), now.getDate(), 0, minutes);
  return (
    <p className="text-muted-foreground text-xs wrap-anywhere">
      {t("web.admin.backups.schedule.timeDescriptionLocal", { time: formatTime(local) })}
    </p>
  );
}
