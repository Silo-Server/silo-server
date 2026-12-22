import { memo } from "react";
import { Link, useLocation } from "react-router";
import type { AdminDeviceSummary } from "@/api/types";
import { formatRelative, platformLabel, PlatformTile } from "@/components/admin/deviceOverrides";
import { useT, type Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatAppVersion } from "@/lib/appVersion";
import { cn } from "@/lib/utils";
import type { DevicePageLinkState } from "./DevicePage";
import { LastActiveCell, ListRow, OverridesCell, ROW_TARGET, SEPARATOR } from "./listParts";

/** The profiles that use a device: the two most recent by name, then a count. */
function profileNames(t: Translate, { profiles }: AdminDeviceSummary): string {
  const names = joinList(profiles.slice(0, 2).map((p) => p.profile_name || p.profile_id));
  return profiles.length > 2
    ? t("web.admin.devices.row.moreProfiles", { names, count: profiles.length - 2 })
    : names;
}

/** One device. The whole row opens it, through the link on its name. */
export const DeviceRow = memo(function DeviceRow({
  device,
  underUser = false,
}: {
  device: AdminDeviceSummary;
  /** Listed under its user, whose name the row then leaves out. */
  underUser?: boolean;
}) {
  const t = useT();
  const { search } = useLocation();
  const appVersion = formatAppVersion(device.client_version, device.client_build);
  return (
    <ListRow className={underUser ? "bg-background/35" : undefined}>
      <div
        role="cell"
        className={cn(
          "row-span-2 flex min-w-0 items-center gap-3 md:row-span-1",
          // Only this cell is indented, so the others stay under the user's totals.
          underUser && "ps-4 md:ps-12",
        )}
      >
        <PlatformTile kind={device.platform_kind} />
        <div className="min-w-0">
          <Link
            to={`/admin/devices/${device.user_id}/${encodeURIComponent(device.device_id)}`}
            state={{ from: search } satisfies DevicePageLinkState}
            className={cn("block w-fit max-w-full truncate text-sm font-medium", ROW_TARGET)}
          >
            <span dir="auto">{device.device_name || t("web.admin.devices.unnamedDevice")}</span>
          </Link>
          <p className="text-muted-foreground truncate text-xs">
            {underUser ? null : (
              <span className="md:hidden">
                <bdi>{device.username}</bdi>
                {SEPARATOR}
              </span>
            )}
            {platformLabel(device.device_platform)}
            {appVersion ? (
              <>
                {SEPARATOR}
                <bdi className="tabular-nums">{appVersion}</bdi>
              </>
            ) : null}
          </p>
        </div>
      </div>
      <div role="cell" className="hidden min-w-0 md:block">
        {underUser ? null : (
          <p dir="auto" className="w-fit max-w-full truncate text-sm">
            {device.username}
          </p>
        )}
        <p dir="auto" className="text-muted-foreground w-fit max-w-full truncate text-xs">
          {profileNames(t, device)}
        </p>
      </div>
      <OverridesCell count={device.override_count} />
      <LastActiveCell>{formatRelative(device.last_updated)}</LastActiveCell>
    </ListRow>
  );
});
