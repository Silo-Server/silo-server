import type { AdminDeviceListQuery } from "@/api/v2/adminDevices";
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

export const DEVICE_SORT_FIELDS = [
  { value: "device_name", label: "web.admin.devices.column.device" },
  { value: "username", label: "web.admin.devices.column.account" },
  { value: "override_count", label: "web.admin.devices.column.overrides" },
  { value: "last_updated", label: "web.admin.devices.column.lastActive" },
] as const satisfies readonly { value: string; label: MessageKey }[];
export type DeviceSortField = (typeof DEVICE_SORT_FIELDS)[number]["value"];

/** Names read best from A; counts and times from the largest. */
export function defaultSortDirection(field: DeviceSortField): SortDir {
  return field === "device_name" || field === "username" ? "asc" : "desc";
}

export interface DeviceListFilters {
  search: string;
  kinds: PlatformKind[];
  activity: DeviceActivity;
  /** 0 lists every device. */
  minOverrides: number;
  sortField: DeviceSortField;
  sortDir: SortDir;
}

/**
 * The list's state lives in the URL, so Back from a device returns to the same
 * list and a filtered list can be shared. A value the page doesn't offer reads
 * as the default.
 */
export function readDeviceListFilters(params: URLSearchParams): DeviceListFilters {
  const kinds = params.getAll("type");
  const sort = params.get("sort") ?? "";
  const sortField = DEVICE_SORT_FIELDS.find((field) => field.value === sort.replace(/^-/, ""));
  const minOverrides = Number(params.get("overrides") ?? 0);
  return {
    search: params.get("q") ?? "",
    kinds: DEVICE_KINDS.filter((kind) => kinds.includes(kind)),
    activity: ACTIVITY_VALUES.find((value) => value === params.get("activity")) ?? "any",
    minOverrides:
      Number.isInteger(minOverrides) && minOverrides > 0 && minOverrides <= MAX_MIN_OVERRIDES
        ? minOverrides
        : 0,
    sortField: sortField?.value ?? "last_updated",
    sortDir: sortField && !sort.startsWith("-") ? "asc" : "desc",
  };
}

export function writeDeviceListFilters(filters: DeviceListFilters): URLSearchParams {
  const params = new URLSearchParams();
  if (filters.search) params.set("q", filters.search);
  for (const kind of filters.kinds) params.append("type", kind);
  if (filters.activity !== "any") params.set("activity", filters.activity);
  if (filters.minOverrides > 0) params.set("overrides", String(filters.minOverrides));
  const sort = sortParam(filters);
  if (sort !== "-last_updated") params.set("sort", sort);
  return params;
}

function sortParam({ sortField, sortDir }: DeviceListFilters) {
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

export function deviceListQuery(filters: DeviceListFilters): AdminDeviceListQuery {
  const { activity, kinds, minOverrides } = filters;
  return {
    q: filters.search.trim() || undefined,
    platform_kind: kinds.length > 0 ? kinds : undefined,
    active_within_days:
      activity === "any" || activity === "inactive" ? undefined : Number(activity),
    inactive_for_days: activity === "inactive" ? INACTIVE_DAYS : undefined,
    min_overrides: minOverrides || undefined,
    sort: sortParam(filters),
  };
}
