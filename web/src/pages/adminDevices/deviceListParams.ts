import type { AdminDeviceListQuery, AdminDeviceUserListQuery } from "@/api/v2/adminDevices";
import type { PlatformKind } from "@/components/admin/devicePlatformLabels";
import type { SortDir } from "@/components/admin/libraries/diagnosticsListState";
import type { MessageKey } from "@/i18n";

export const DEVICE_KINDS: PlatformKind[] = ["tv", "mobile", "tablet", "desktop", "unknown"];

const ACTIVITY_VALUES = ["any", "1", "7", "30", "inactive"] as const;
export type DeviceActivity = (typeof ACTIVITY_VALUES)[number];
/** The largest threshold the server accepts. */
const MAX_MIN_OVERRIDES = 1000;
/** Days without use after which the list calls a device inactive. */
export const INACTIVE_DAYS = 30;

/** The page lists users, each opening to their devices, or every device. */
export type DeviceView = "users" | "devices";

export type DeviceSortField =
  NonNullable<AdminDeviceListQuery["sort"] | AdminDeviceUserListQuery["sort"]> extends infer Sort
    ? Sort extends `-${string}`
      ? never
      : Sort
    : never;

/** The columns of each view, which are also what it sorts by. */
export const SORT_FIELDS: Record<DeviceView, { value: DeviceSortField; label: MessageKey }[]> = {
  users: [
    { value: "username", label: "web.admin.devices.column.user" },
    { value: "device_count", label: "web.admin.devices.column.devices" },
    { value: "override_count", label: "web.admin.devices.column.overrides" },
    { value: "last_updated", label: "web.admin.devices.column.lastActive" },
  ],
  devices: [
    { value: "device_name", label: "web.admin.devices.column.device" },
    { value: "username", label: "web.admin.devices.column.user" },
    { value: "override_count", label: "web.admin.devices.column.overrides" },
    { value: "last_updated", label: "web.admin.devices.column.lastActive" },
  ],
};

/** Names read best from A; counts and times from the largest. */
export function defaultSortDirection(field: DeviceSortField): SortDir {
  return field === "device_name" || field === "username" ? "asc" : "desc";
}

export interface DeviceListFilters {
  view: DeviceView;
  search: string;
  kinds: PlatformKind[];
  activity: DeviceActivity;
  /** 0 lists every device. */
  minOverrides: number;
  sortField: DeviceSortField;
  sortDir: SortDir;
  /**
   * Users whose row was opened, and ones closed although their row starts open.
   * Kept in the URL so Back from a device finds the list as it was left.
   */
  opened: string[];
  closed: string[];
}

/**
 * The list's state lives in the URL, so Back from a device returns to the same
 * list and a filtered list can be shared. A value the page doesn't offer reads
 * as the default.
 */
export function readDeviceListFilters(params: URLSearchParams): DeviceListFilters {
  const view = params.get("view") === "devices" ? "devices" : "users";
  const kinds = params.getAll("type");
  const sort = params.get("sort") ?? "";
  const sortField = SORT_FIELDS[view].find((field) => field.value === sort.replace(/^-/, ""));
  const minOverrides = Number(params.get("overrides") ?? 0);
  return {
    view,
    search: params.get("q") ?? "",
    kinds: DEVICE_KINDS.filter((kind) => kinds.includes(kind)),
    activity: ACTIVITY_VALUES.find((value) => value === params.get("activity")) ?? "any",
    minOverrides:
      Number.isInteger(minOverrides) && minOverrides > 0 && minOverrides <= MAX_MIN_OVERRIDES
        ? minOverrides
        : 0,
    sortField: sortField?.value ?? "last_updated",
    sortDir: sortField && !sort.startsWith("-") ? "asc" : "desc",
    opened: params.getAll("user"),
    closed: params.getAll("closed"),
  };
}

export function writeDeviceListFilters(filters: DeviceListFilters): URLSearchParams {
  const params = new URLSearchParams();
  if (filters.view !== "users") params.set("view", filters.view);
  if (filters.search) params.set("q", filters.search);
  for (const kind of filters.kinds) params.append("type", kind);
  if (filters.activity !== "any") params.set("activity", filters.activity);
  if (filters.minOverrides > 0) params.set("overrides", String(filters.minOverrides));
  const sort = sortParam(filters);
  if (sort !== "-last_updated") params.set("sort", sort);
  for (const user of filters.opened) params.append("user", user);
  for (const user of filters.closed) params.append("closed", user);
  return params;
}

export function sortParam({ sortField, sortDir }: DeviceListFilters) {
  return sortDir === "desc" ? (`-${sortField}` as const) : sortField;
}

export function hasDeviceFilters(filters: DeviceListFilters): boolean {
  return (
    filters.search.trim() !== "" ||
    filters.kinds.length > 0 ||
    filters.activity !== "any" ||
    filters.minOverrides > 0
  );
}

/** The filters both views send; each adds its own order. */
export function deviceFilterQuery(filters: DeviceListFilters) {
  const { activity, kinds, minOverrides } = filters;
  return {
    q: filters.search.trim() || undefined,
    platform_kind: kinds.length > 0 ? kinds : undefined,
    active_within_days:
      activity === "any" || activity === "inactive" ? undefined : Number(activity),
    inactive_for_days: activity === "inactive" ? INACTIVE_DAYS : undefined,
    min_overrides: minOverrides || undefined,
  };
}
