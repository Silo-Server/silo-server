import type { ReactNode } from "react";
import { ArrowUpRight, ChevronRight } from "lucide-react";
import { Link } from "react-router";
import type { AdminDeviceListQuery, AdminDeviceUser } from "@/api/v2/adminDevices";
import { formatRelative, PlatformIcon } from "@/components/admin/deviceOverrides";
import { platformKindLabel } from "@/components/admin/devicePlatformLabels";
import { LoadMoreOnScroll } from "@/components/LoadMoreOnScroll";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminDevices } from "@/hooks/queries/admin/deviceLists";
import { useT } from "@/i18n";
import { formatDecimal } from "@/lib/numberFormat";
import { TOUCH_HIT_AREA } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { DEVICE_KINDS } from "./deviceListParams";
import { DeviceRow } from "./DeviceRow";
import { LastActiveCell, ListRow, OverridesCell, ROW_TARGET } from "./listParts";

/** One user with their totals. The row opens to show their devices. */
export function UserRows({
  user,
  open,
  filters,
  onToggle,
}: {
  user: AdminDeviceUser;
  open: boolean;
  /** The list's filters, so an opened user shows the devices the totals count. */
  filters: AdminDeviceListQuery;
  onToggle: () => void;
}) {
  const t = useT();
  const name = user.username || t("web.admin.devices.group.userFallback", { id: user.user_id });
  const kinds = DEVICE_KINDS.filter((kind) => user.platform_kinds[kind] > 0);
  return (
    <div role="rowgroup" aria-label={name} className="divide-border/60 divide-y">
      <ListRow>
        <div role="cell" className="row-span-2 flex min-w-0 items-center gap-3 md:row-span-1">
          <span className="text-muted-foreground flex size-9 shrink-0 items-center justify-center">
            <ChevronRight
              aria-hidden="true"
              className={cn("size-4 transition-transform", open ? "rotate-90" : "rtl:rotate-180")}
            />
          </span>
          <div className="min-w-0">
            <div className="flex min-w-0 items-center gap-1.5">
              <button
                type="button"
                aria-expanded={open}
                onClick={onToggle}
                className={cn("min-w-0 truncate text-start text-sm font-medium", ROW_TARGET)}
              >
                <span dir="auto">{name}</span>
              </button>
              <Link
                to={`/admin/users/${user.user_id}`}
                aria-label={t("web.admin.devices.group.open", { name })}
                className={cn(
                  "text-muted-foreground hover:text-foreground focus-visible:ring-ring/50 relative z-10 rounded p-1 outline-none focus-visible:ring-[3px] max-md:hidden",
                  TOUCH_HIT_AREA,
                )}
              >
                <ArrowUpRight aria-hidden="true" className="size-3.5" />
              </Link>
            </div>
            <p className="text-muted-foreground truncate text-xs md:hidden">
              {t("web.admin.devices.list.count", {
                count: user.device_count,
                count_text: formatDecimal(user.device_count, 0),
              })}
            </p>
          </div>
        </div>
        <div
          role="cell"
          className="hidden min-w-0 flex-wrap items-center gap-x-3 gap-y-0.5 text-sm tabular-nums md:flex"
        >
          <span>{formatDecimal(user.device_count, 0)}</span>
          <span className="text-muted-foreground flex flex-wrap gap-x-2.5 text-xs">
            {kinds.map((kind) => (
              <span key={kind} className="inline-flex items-center gap-1">
                <PlatformIcon kind={kind} className="size-3.5" />
                <span className="sr-only">{platformKindLabel(kind)}</span>
                {formatDecimal(user.platform_kinds[kind], 0)}
              </span>
            ))}
          </span>
        </div>
        <OverridesCell count={user.override_count} />
        <LastActiveCell>{formatRelative(user.last_updated)}</LastActiveCell>
      </ListRow>
      {open ? <UserDevices user={user} filters={filters} /> : null}
    </div>
  );
}

function UserDevices({ user, filters }: { user: AdminDeviceUser; filters: AdminDeviceListQuery }) {
  const t = useT();
  const list = useAdminDevices({ ...filters, user_id: String(user.user_id) });
  const devices = list.data?.rows ?? [];
  // Placeholder rows belong to the previous filters, not to these totals.
  if (list.isPending || list.isPlaceholderData) {
    return Array.from({ length: Math.min(user.device_count, 3) }, (_, index) => (
      <WideRow key={index}>
        <Skeleton className="h-9 rounded-lg" />
      </WideRow>
    ));
  }
  if (list.isError && devices.length === 0) {
    return (
      <WideRow>
        <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
          {t("web.admin.devices.list.userDevicesFailed")}
          <Button variant="outline" size="sm" onClick={() => void list.refetch()}>
            {t("common.tryAgain")}
          </Button>
        </div>
      </WideRow>
    );
  }
  if (devices.length === 0) {
    return (
      <WideRow>
        <p className="text-muted-foreground text-sm">{t("web.admin.devices.empty.noMatchTitle")}</p>
      </WideRow>
    );
  }
  return (
    <>
      {devices.map((device) => (
        <DeviceRow key={device.device_id} device={device} underUser />
      ))}
      {list.hasNextPage ? (
        <WideRow>
          <LoadMoreOnScroll
            hasNextPage={!list.isFetching || list.isFetchingNextPage}
            isFetchingNextPage={list.isFetchingNextPage}
            isError={list.isFetchNextPageError}
            onLoadMore={() => void list.fetchNextPage()}
            errorMessage={t("web.admin.devices.list.moreFailed")}
            showSpinner
          />
        </WideRow>
      ) : null}
    </>
  );
}

/** A row under a user that spans every column. */
function WideRow({ children }: { children: ReactNode }) {
  return (
    <div role="row" className="bg-background/35 px-4 py-3 ps-8 md:ps-16">
      <div role="cell">{children}</div>
    </div>
  );
}
