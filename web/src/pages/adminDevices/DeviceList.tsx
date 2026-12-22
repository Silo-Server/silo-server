import { memo, useState, type ReactNode } from "react";
import { Link, useLocation, useSearchParams } from "react-router";
import { ChevronDown, ChevronUp } from "lucide-react";
import type { AdminDeviceSummary } from "@/api/types";
import { formatRelative, platformLabel, PlatformTile } from "@/components/admin/deviceOverrides";
import { SortControl } from "@/components/admin/libraries/DiagnosticsListParts";
import type { SortDir } from "@/components/admin/libraries/diagnosticsListState";
import { LoadMoreOnScroll } from "@/components/LoadMoreOnScroll";
import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminDevices } from "@/hooks/queries/admin/users";
import { useDateTimeFormat } from "@/hooks/useDateTimeFormat";
import { useT, type Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatAppVersion } from "@/lib/appVersion";
import { formatDecimal } from "@/lib/numberFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { EmptyPanel } from "@/pages/admin-requests/queueParts";
import {
  DEVICE_SORT_FIELDS,
  defaultSortDirection,
  deviceListQuery,
  hasDeviceFilters,
  readDeviceListFilters,
  writeDeviceListFilters,
  type DeviceListFilters,
  type DeviceSortField,
} from "./deviceListParams";
import { DeviceListToolbar } from "./DeviceListToolbar";
import type { DevicePageLinkState } from "./DevicePage";

/** Columns from `md` up; below it a row stacks its cells into two lines. */
const COLUMNS =
  "md:grid-cols-[minmax(0,2fr)_minmax(0,1.5fr)_minmax(6rem,0.6fr)_minmax(8rem,0.8fr)] md:gap-x-4";

/** Not translated: a separator glyph. */
const SEPARATOR = " · ";

/**
 * Every device that has used the server. The server filters, orders and counts
 * them; the page reads more rows as the administrator scrolls.
 */
export function DeviceList() {
  const t = useT();
  useDateTimeFormat();
  const [searchParams, setSearchParams] = useSearchParams();
  const filters = readDeviceListFilters(searchParams);
  const filtered = hasDeviceFilters(filters);
  const list = useAdminDevices(deviceListQuery(filters));
  const devices = list.data?.devices ?? [];
  const summary = list.data?.summary;
  // A refresh or a new filter is replacing the rows; a next page would cancel it.
  const replacing = list.isFetching && !list.isFetchingNextPage;

  const update = (change: Partial<DeviceListFilters>) =>
    setSearchParams(writeDeviceListFilters({ ...filters, ...change }), { replace: true });
  const [cleared, setCleared] = useState(0);
  const clearFilters = () => {
    update({ search: "", kinds: [], activity: "any", minOverrides: 0 });
    // Remounts the toolbar, which drops a search still being typed.
    setCleared((count) => count + 1);
  };
  /** Sorts by a column, or reverses the order when it is already the sorted one. */
  const sortBy = (field: DeviceSortField) => {
    const reversed = filters.sortDir === "asc" ? "desc" : "asc";
    update({
      sortField: field,
      sortDir: field === filters.sortField ? reversed : defaultSortDirection(field),
    });
  };

  return (
    <div className={TOUCH_TARGETS}>
      <PageHeader
        title={t("web.admin.devices.title")}
        subtitle={t("web.admin.devices.description")}
      />
      <DeviceListToolbar
        key={cleared}
        filters={filters}
        kindCounts={summary?.platform_kinds}
        onChange={update}
      />

      <div className="mt-5 mb-2 flex min-h-8 flex-wrap items-center gap-x-3 gap-y-1">
        <p role="status" className="text-muted-foreground text-sm tabular-nums">
          {summary ? (
            summary.matching === summary.devices ? (
              <>
                {t("web.admin.devices.list.count", {
                  count: summary.devices,
                  count_text: formatDecimal(summary.devices, 0),
                })}
                {SEPARATOR}
                {t("web.admin.devices.list.accounts", {
                  count: summary.accounts,
                  count_text: formatDecimal(summary.accounts, 0),
                })}
              </>
            ) : (
              t("web.admin.devices.list.countOfTotal", {
                count: summary.matching,
                count_text: formatDecimal(summary.matching, 0),
                total: formatDecimal(summary.devices, 0),
                muted: (chunks) => <span>{chunks}</span>,
              })
            )
          ) : null}
        </p>
        {filtered ? (
          <Button variant="ghost" size="sm" onClick={clearFilters}>
            {t("web.admin.devices.empty.clearFilters")}
          </Button>
        ) : null}
      </div>

      <div className="md:hidden">
        <SortControl
          options={DEVICE_SORT_FIELDS.map(({ value, label }) => ({ value, label: t(label) }))}
          sortField={filters.sortField}
          sortDir={filters.sortDir}
          onFieldChange={(field) => {
            if (field !== filters.sortField) sortBy(field);
          }}
          onDirChange={(sortDir) => update({ sortDir })}
        />
      </div>

      {list.isPending || (list.isPlaceholderData && devices.length === 0) ? (
        <div className="space-y-2">
          {Array.from({ length: 8 }, (_, index) => (
            <Skeleton key={index} className="h-15 rounded-xl" />
          ))}
        </div>
      ) : list.isError && devices.length === 0 ? (
        <EmptyPanel
          title={t("web.admin.devices.list.loadFailed")}
          detail={list.error instanceof Error ? list.error.message : ""}
        >
          <Button variant="outline" size="sm" onClick={() => void list.refetch()}>
            {t("common.tryAgain")}
          </Button>
        </EmptyPanel>
      ) : devices.length === 0 ? (
        filtered ? (
          <EmptyPanel
            title={t("web.admin.devices.empty.noMatchTitle")}
            detail={t("web.admin.devices.empty.noMatchBody")}
          >
            <Button variant="outline" size="sm" onClick={clearFilters}>
              {t("web.admin.devices.empty.clearFilters")}
            </Button>
          </EmptyPanel>
        ) : (
          <EmptyPanel
            title={t("web.admin.devices.empty.noDevicesTitle")}
            detail={t("web.admin.devices.empty.noDevicesBody")}
          />
        )
      ) : (
        <>
          <div
            role="table"
            aria-label={t("web.admin.devices.title")}
            aria-busy={list.isPlaceholderData}
            className={cn(
              "surface-panel overflow-clip rounded-2xl border-0 transition-opacity",
              list.isPlaceholderData && "opacity-60",
            )}
          >
            <div role="rowgroup" className="hidden md:block">
              <div
                role="row"
                className={cn("border-border/60 grid border-b px-4 py-2.5 text-xs", COLUMNS)}
              >
                {DEVICE_SORT_FIELDS.map(({ value, label }) => (
                  <SortHeading
                    key={value}
                    direction={value === filters.sortField ? filters.sortDir : undefined}
                    onSort={() => sortBy(value)}
                  >
                    {t(label)}
                  </SortHeading>
                ))}
              </div>
            </div>
            <div role="rowgroup" className="divide-border/60 divide-y">
              {devices.map((device) => (
                <DeviceRow key={`${device.user_id}:${device.device_id}`} device={device} />
              ))}
            </div>
          </div>
          <LoadMoreOnScroll
            hasNextPage={list.hasNextPage && !replacing}
            isFetchingNextPage={list.isFetchingNextPage}
            isError={list.isFetchNextPageError}
            onLoadMore={() => void list.fetchNextPage()}
            errorMessage={t("web.admin.devices.list.moreFailed")}
            showSpinner
          />
        </>
      )}
    </div>
  );
}

function SortHeading({
  direction,
  onSort,
  children,
}: {
  /** The order the list has by this column, when it is the sorted one. */
  direction: SortDir | undefined;
  onSort: () => void;
  children: ReactNode;
}) {
  const Arrow = direction === "asc" ? ChevronUp : ChevronDown;
  return (
    <div
      role="columnheader"
      aria-sort={direction ? (direction === "asc" ? "ascending" : "descending") : "none"}
    >
      <button
        type="button"
        onClick={onSort}
        className={cn(
          "group hover:text-foreground inline-flex items-center gap-1 font-medium transition-colors",
          direction ? "text-foreground" : "text-muted-foreground",
        )}
      >
        {children}
        <Arrow
          aria-hidden="true"
          className={cn("size-3", !direction && "opacity-0 group-hover:opacity-50")}
        />
      </button>
    </div>
  );
}

/** The profiles that use a device: the two most recent by name, then a count. */
function profileNames(t: Translate, { profiles }: AdminDeviceSummary): string {
  const names = joinList(profiles.slice(0, 2).map((p) => p.profile_name || p.profile_id));
  return profiles.length > 2
    ? t("web.admin.devices.row.moreProfiles", { names, count: profiles.length - 2 })
    : names;
}

/**
 * One device. The whole row opens it, through the link on its name. Rows off
 * screen are not laid out (content-visibility), so a list scrolled through
 * thousands of devices stays quick. The height reserved for one is a row's
 * without its padding, so the list is as tall on the way Back as it was.
 */
const DeviceRow = memo(function DeviceRow({ device }: { device: AdminDeviceSummary }) {
  const t = useT();
  const { search } = useLocation();
  const overrides = device.override_count;
  const appVersion = formatAppVersion(device.client_version, device.client_build);
  return (
    <div
      role="row"
      className={cn(
        "hover:bg-accent/40 focus-within:bg-accent/40 relative grid min-h-15 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 px-4 py-2.5 [contain-intrinsic-block-size:auto_2.25rem] [content-visibility:auto]",
        COLUMNS,
      )}
    >
      <div role="cell" className="row-span-2 flex min-w-0 items-center gap-3 md:row-span-1">
        <PlatformTile kind={device.platform_kind} />
        <div className="min-w-0">
          <Link
            to={`/admin/devices/${device.user_id}/${encodeURIComponent(device.device_id)}`}
            state={{ from: search } satisfies DevicePageLinkState}
            className="focus-visible:after:ring-ring/50 block w-fit max-w-full truncate text-sm font-medium outline-none after:absolute after:inset-0 focus-visible:after:ring-[3px] focus-visible:after:ring-inset"
          >
            <span dir="auto">{device.device_name || t("web.admin.devices.unnamedDevice")}</span>
          </Link>
          <p className="text-muted-foreground truncate text-xs">
            <span className="md:hidden">
              <bdi>{device.username}</bdi>
              {SEPARATOR}
            </span>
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
        <p dir="auto" className="w-fit max-w-full truncate text-sm">
          {device.username}
        </p>
        <p dir="auto" className="text-muted-foreground w-fit max-w-full truncate text-xs">
          {profileNames(t, device)}
        </p>
      </div>
      <div
        role="cell"
        className={cn(
          "text-end text-xs tabular-nums max-md:order-last md:text-start md:text-sm",
          overrides > 0 ? "text-foreground" : "text-muted-foreground",
        )}
      >
        <span className="hidden md:inline">{formatDecimal(overrides, 0)}</span>
        {overrides > 0 ? (
          <span className="md:hidden">
            {t("web.admin.devices.row.overrides", { count: overrides, count_text: overrides })}
          </span>
        ) : null}
      </div>
      <div
        role="cell"
        className="text-muted-foreground text-end text-xs whitespace-nowrap md:text-start md:text-sm"
      >
        {formatRelative(device.last_updated)}
      </div>
    </div>
  );
});
