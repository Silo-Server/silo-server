import { useState } from "react";
import { useSearchParams } from "react-router";
import type { AdminDeviceListQuery, AdminDeviceUserListQuery } from "@/api/v2/adminDevices";
import { SortControl } from "@/components/admin/libraries/DiagnosticsListParts";
import { LoadMoreOnScroll } from "@/components/LoadMoreOnScroll";
import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useAdminDevices, useAdminDeviceUsers } from "@/hooks/queries/admin/deviceLists";
import { useDateTimeFormat } from "@/hooks/useDateTimeFormat";
import { useT } from "@/i18n";
import { formatDecimal } from "@/lib/numberFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { EmptyPanel } from "@/pages/admin-requests/queueParts";
import {
  SORT_FIELDS,
  defaultSortDirection,
  deviceFilterQuery,
  hasDeviceFilters,
  readDeviceListFilters,
  sortParam,
  writeDeviceListFilters,
  type DeviceListFilters,
  type DeviceSortField,
  type DeviceView,
} from "./deviceListParams";
import { DeviceListToolbar } from "./DeviceListToolbar";
import { DeviceRow } from "./DeviceRow";
import { ListTable, SEPARATOR } from "./listParts";
import { UserRows } from "./UserRows";

/**
 * The people who use the server with their devices, or every device in one
 * list. The server filters, orders and counts both; the page reads more rows as
 * the administrator scrolls.
 */
export function DeviceList() {
  const t = useT();
  useDateTimeFormat();
  const [searchParams, setSearchParams] = useSearchParams();
  const filters = readDeviceListFilters(searchParams);
  const filtered = hasDeviceFilters(filters);
  const query = deviceFilterQuery(filters);
  // The URL reader only lets through an order the view offers.
  const users = useAdminDeviceUsers(
    { ...query, sort: sortParam(filters) as AdminDeviceUserListQuery["sort"] },
    filters.view === "users",
  );
  const devices = useAdminDevices(
    { ...query, sort: sortParam(filters) as AdminDeviceListQuery["sort"] },
    filters.view === "devices",
  );
  const [list, otherList] = filters.view === "users" ? [users, devices] : [devices, users];
  const empty = !list.data?.rows.length;
  // Both views count the same devices, so a view opened for the first time shows
  // the other's counts until its own arrive.
  const summary = list.data?.summary ?? otherList.data?.summary;
  // A refresh or a new filter is replacing the rows; a next page would cancel it.
  const replacing = list.isFetching && !list.isFetchingNextPage;

  const update = (change: Partial<DeviceListFilters>) =>
    setSearchParams(writeDeviceListFilters({ ...filters, opened: [], closed: [], ...change }), {
      replace: true,
    });
  const [cleared, setCleared] = useState(0);
  const clearFilters = () => {
    update({ search: "", kinds: [], activity: "any", minOverrides: 0 });
    // Remounts the toolbar, which drops a search still being typed.
    setCleared((count) => count + 1);
  };
  /** For a change that lists the same users, whose rows then stay as they are. */
  const keepOpen = { opened: filters.opened, closed: filters.closed };
  /** Sorts by a column, or reverses the order when it is already the sorted one. */
  const sortBy = (field: DeviceSortField) => {
    const reversed = filters.sortDir === "asc" ? "desc" : "asc";
    update({
      sortField: field,
      sortDir: field === filters.sortField ? reversed : defaultSortDirection(field),
      ...keepOpen,
    });
  };
  // The only user a search finds starts open.
  const startOpen = filtered && users.data?.summary?.matching_accounts === 1;
  const isOpen = (id: string) =>
    filters.opened.includes(id) || (startOpen && !filters.closed.includes(id));
  const toggle = (id: string) => {
    const without = (ids: string[]) => ids.filter((other) => other !== id);
    update(
      isOpen(id)
        ? { opened: without(filters.opened), closed: [...without(filters.closed), id] }
        : { opened: [...filters.opened, id], closed: without(filters.closed) },
    );
  };

  return (
    <div className={TOUCH_TARGETS}>
      <PageHeader
        title={t("web.admin.devices.title")}
        subtitle={t("web.admin.devices.description")}
      />
      <Tabs
        value={filters.view}
        onValueChange={(view) =>
          update({ view: view as DeviceView, sortField: "last_updated", sortDir: "desc" })
        }
        className="mb-4"
      >
        <TabsList aria-label={t("web.admin.devices.view.label")}>
          <TabsTrigger value="users" className="px-3">
            {t("web.admin.devices.view.users")}
          </TabsTrigger>
          <TabsTrigger value="devices" className="px-3">
            {t("web.admin.devices.view.devices")}
          </TabsTrigger>
        </TabsList>
      </Tabs>
      <DeviceListToolbar
        key={cleared}
        filters={filters}
        kindCounts={summary?.platform_kinds}
        onChange={update}
      />

      <div className="mt-5 mb-2 flex min-h-8 flex-wrap items-center gap-x-3 gap-y-1">
        <p role="status" className="text-muted-foreground text-sm tabular-nums">
          {summary ? (
            <>
              {summary.matching === summary.devices
                ? t("web.admin.devices.list.count", {
                    count: summary.devices,
                    count_text: formatDecimal(summary.devices, 0),
                  })
                : t("web.admin.devices.list.countOfTotal", {
                    count: summary.matching,
                    count_text: formatDecimal(summary.matching, 0),
                    total: formatDecimal(summary.devices, 0),
                    muted: (chunks) => <span>{chunks}</span>,
                  })}
              {SEPARATOR}
              {t("web.admin.devices.list.users", {
                count: summary.matching_accounts,
                count_text: formatDecimal(summary.matching_accounts, 0),
              })}
            </>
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
          options={SORT_FIELDS[filters.view].map(({ value, label }) => ({
            value,
            label: t(label),
          }))}
          sortField={filters.sortField}
          sortDir={filters.sortDir}
          onFieldChange={(field) => {
            if (field !== filters.sortField) sortBy(field);
          }}
          onDirChange={(sortDir) => update({ sortDir, ...keepOpen })}
        />
      </div>

      {list.isPending || (list.isPlaceholderData && empty) ? (
        <div className="space-y-2">
          {Array.from({ length: 8 }, (_, index) => (
            <Skeleton key={index} className="h-15 rounded-xl" />
          ))}
        </div>
      ) : list.isError && empty ? (
        <EmptyPanel
          title={t("web.admin.devices.list.loadFailed")}
          detail={list.error instanceof Error ? list.error.message : ""}
        >
          <Button variant="outline" size="sm" onClick={() => void list.refetch()}>
            {t("common.tryAgain")}
          </Button>
        </EmptyPanel>
      ) : empty ? (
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
          <ListTable filters={filters} busy={list.isPlaceholderData} onSort={sortBy}>
            {filters.view === "users"
              ? users.data?.rows.map((user) => {
                  const id = String(user.user_id);
                  return (
                    <UserRows
                      key={id}
                      user={user}
                      open={isOpen(id)}
                      filters={query}
                      onToggle={() => toggle(id)}
                    />
                  );
                })
              : devices.data?.rows.map((device) => (
                  <DeviceRow key={`${device.user_id}:${device.device_id}`} device={device} />
                ))}
          </ListTable>
          <LoadMoreOnScroll
            hasNextPage={list.hasNextPage && !replacing}
            isFetchingNextPage={list.isFetchingNextPage}
            isError={list.isFetchNextPageError}
            onLoadMore={() => void list.fetchNextPage()}
            errorMessage={
              filters.view === "users"
                ? t("web.admin.devices.list.moreUsersFailed")
                : t("web.admin.devices.list.moreFailed")
            }
            showSpinner
          />
        </>
      )}
    </div>
  );
}
