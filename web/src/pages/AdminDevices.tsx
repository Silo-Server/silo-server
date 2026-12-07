import { DeviceConnections } from "@/components/admin/DeviceConnections";
import { Children, isValidElement, useMemo, useRef, useState, type ReactNode } from "react";
import { Link, useParams, useSearchParams } from "react-router";
import {
  Activity,
  AlertTriangle,
  ArrowUpRight,
  ChevronRight,
  Clock,
  Search,
  Sparkles,
  Subtitles,
  X,
} from "lucide-react";
import {
  type AdminDeviceSetting,
  type AdminUserSettingEntry,
  useAdminDeviceDetail,
  useAdminDeviceOverrides,
  useAdminUserSettings,
  useAdminDevices,
  useDeleteAdminUserDeviceSetting,
  useDeleteAllAdminUserDeviceSettingsForDevice,
  useUpdateAdminUserDeviceSetting,
} from "@/hooks/queries/admin/users";
import type { AdminDeviceSummary } from "@/api/types";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import {
  DeviceProfileTabs,
  deviceSettingKeysForPlatform,
  PlatformTile,
  UNKNOWN_PROFILE_ID,
  classifyPlatform,
  formatRelative,
  platformKindLabel,
  platformLabel,
  type DeviceProfileTabEntry,
  type PlatformKind,
} from "@/components/admin/deviceOverrides";
import { useSettingsCapabilities } from "@/hooks/queries/settingValues";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { getSettingDefinition } from "@/lib/settingsDisplay";
import { deviceInheritedValue } from "@/lib/inheritedSettingValue";
import { SEARCH_SHORTCUT_LABEL } from "@/lib/keyboardShortcut";
import { AdminSubtitleAppearanceDialog } from "@/components/admin/AdminSubtitleAppearanceDialog";
import { AdminSubtitleBrightnessDialog } from "@/components/admin/AdminSubtitleBrightnessDialog";
import { cn } from "@/lib/utils";
import { numberText, useT, type MessageKey, type Translate } from "@/i18n";
import { formatDecimal } from "@/lib/numberFormat";
import { joinList } from "@/lib/appLocale";
import { formatDate } from "@/lib/datetime";
import { useDateTimeFormat } from "@/hooks/useDateTimeFormat";

// ─────────────────────────────────────────────────────────────────────
// types & constants
// ─────────────────────────────────────────────────────────────────────

type OverrideRange = "all" | "none" | "1-2" | "3-5" | "6+";
type RecencyBucket = "all" | "<24h" | "<7d" | "<30d" | ">30d";
type GroupBy = "user" | "platform" | "activity";
type SavedView = "anomalies" | "recent" | "hdr" | "subtitle" | "dormant";

const DAY_MS = 86_400_000;
const PLATFORM_ORDER: PlatformKind[] = ["tv", "mobile", "tablet", "desktop", "unknown"];
const OVERRIDE_RANGES: Exclude<OverrideRange, "all">[] = ["none", "1-2", "3-5", "6+"];
const RECENCY_BUCKETS: Exclude<RecencyBucket, "all">[] = ["<24h", "<7d", "<30d", ">30d"];
const RECENCY_FILTER_LABELS: Record<Exclude<RecencyBucket, "all">, MessageKey> = {
  "<24h": "web.admin.devices.filters.recency24h",
  "<7d": "web.admin.devices.filters.recency7d",
  "<30d": "web.admin.devices.filters.recency30d",
  ">30d": "web.admin.devices.filters.recencyOlder",
};
const ACTIVITY_GROUP_LABELS: Record<Exclude<RecencyBucket, "all">, MessageKey> = {
  "<24h": "web.admin.devices.group.last24h",
  "<7d": "web.admin.devices.group.thisWeek",
  "<30d": "web.admin.devices.group.thisMonth",
  ">30d": "web.admin.devices.group.older",
};

// ─────────────────────────────────────────────────────────────────────
// helpers
// ─────────────────────────────────────────────────────────────────────

function ageInDays(iso: string | undefined): number | null {
  if (!iso) return null;
  const t = new Date(iso).getTime();
  if (Number.isNaN(t)) return null;
  return (Date.now() - t) / DAY_MS;
}

function bucketRecency(iso: string | undefined): Exclude<RecencyBucket, "all"> {
  const d = ageInDays(iso);
  if (d == null) return ">30d";
  if (d < 1) return "<24h";
  if (d < 7) return "<7d";
  if (d < 30) return "<30d";
  return ">30d";
}

function bucketOverrideCount(n: number): Exclude<OverrideRange, "all"> {
  if (n === 0) return "none";
  if (n <= 2) return "1-2";
  if (n <= 5) return "3-5";
  return "6+";
}

/**
 * Flag devices whose override pattern looks unusual relative to their
 * platform peers. We're conservative here — only data we have at the
 * list level (counts, last-update timestamps) — but two real signals:
 *   1. override_count is significantly higher than the platform median
 *   2. device hasn't been touched in 30+ days but still has overrides
 * Deeper per-key divergence detection requires the detail endpoint and
 * is left for a follow-up.
 */
/**
 * Reason a device was flagged anomalous. Carries the actual numbers so the
 * detail pane can show *why* — "6 overrides · 2× iOS median (3)" beats a
 * vague "diverges from platform peers" every time.
 */
export interface DeviceAnomalyReason {
  /** Which signals triggered the flag — both can be true. */
  outlier: boolean;
  stale: boolean;
  /** Override count on this device. */
  overrideCount: number;
  /** Median override count across same-platform peers. */
  platformMedian: number;
  /** Platform classification used for the comparison. */
  platform: PlatformKind;
  /** Days since `last_updated`, rounded down. Null if unknown. */
  staleDays: number | null;
  /** One-line summary suitable for a 2-line readout cell. */
  summary: string;
  /** Longer human explanation, used for tooltips and inline reason text. */
  detail: string;
}

function detectAnomalies(
  devices: AdminDeviceSummary[],
  t: Translate,
): Map<string, DeviceAnomalyReason> {
  const flagged = new Map<string, DeviceAnomalyReason>();
  if (devices.length === 0) return flagged;

  const byPlatform = new Map<PlatformKind, number[]>();
  devices.forEach((d) => {
    const k = classifyPlatform(d.device_platform);
    const arr = byPlatform.get(k) ?? [];
    arr.push(d.override_count ?? 0);
    byPlatform.set(k, arr);
  });
  const medianByPlatform = new Map<PlatformKind, number>();
  byPlatform.forEach((arr, k) => {
    const sorted = [...arr].sort((a, b) => a - b);
    const mid = Math.floor(sorted.length / 2);
    medianByPlatform.set(k, sorted[mid] ?? 0);
  });

  devices.forEach((d) => {
    const platform = classifyPlatform(d.device_platform);
    const count = d.override_count ?? 0;
    const median = medianByPlatform.get(platform) ?? 0;
    const outlier = count >= 6 || (median > 0 && count >= median * 2 && count >= 4);
    const days = ageInDays(d.last_updated);
    const stale = (days ?? 0) > 30 && count > 0;

    if (!outlier && !stale) return;

    const platformText = platformKindLabel(platform).toLowerCase();
    const summaryParts: string[] = [];
    const detailParts: string[] = [];

    if (outlier) {
      const ratio = median > 0 ? Math.round((count / median) * 10) / 10 : null;
      summaryParts.push(
        ratio != null && ratio >= 1.2
          ? t("web.admin.devices.anomaly.summaryRatio", {
              count,
              count_text: count,
              ratio: formatDecimal(ratio, 1, 0),
              platform: platformText,
            })
          : t("web.admin.devices.anomaly.summaryCount", { count, count_text: count }),
      );
      detailParts.push(
        median > 0
          ? t("web.admin.devices.anomaly.detailMedian", {
              count,
              count_text: count,
              ratio: formatDecimal(ratio ?? 0, 1, 0),
              platform: platformText,
              median: formatDecimal(median, 2, 0),
            })
          : t("web.admin.devices.anomaly.detailTypical", {
              count,
              count_text: count,
              platform: platformText,
            }),
      );
    }

    if (stale) {
      const staleDaysFloor = Math.floor(days ?? 0);
      summaryParts.push(t("web.admin.devices.anomaly.summaryStale", { days: staleDaysFloor }));
      detailParts.push(
        t("web.admin.devices.anomaly.detailStale", {
          days: staleDaysFloor,
          days_text: staleDaysFloor,
        }),
      );
    }

    const [summaryFirst = "", summarySecond] = summaryParts;
    const [detailFirst = "", detailSecond] = detailParts;
    flagged.set(d.device_id, {
      outlier,
      stale,
      overrideCount: count,
      platformMedian: median,
      platform,
      staleDays: stale && days != null ? Math.floor(days) : null,
      summary: summarySecond
        ? t("web.admin.devices.anomaly.summarySeparator", {
            first: summaryFirst,
            second: summarySecond,
          })
        : summaryFirst,
      detail: detailSecond
        ? t("web.admin.devices.anomaly.detailJoin", { first: detailFirst, second: detailSecond })
        : detailFirst,
    });
  });
  return flagged;
}

function deviceKeyHints(device: AdminDeviceSummary): string {
  // We don't have key info on the summary, so we approximate "HDR-related"
  // and "Subtitle custom" using the override count + platform — good enough
  // as a soft hint for saved-view filtering until we add a key facet to the
  // summary endpoint.
  return [device.device_platform, device.device_name].filter(Boolean).join(" ").toLowerCase();
}

// ─────────────────────────────────────────────────────────────────────
// page
// ─────────────────────────────────────────────────────────────────────

export default function AdminDevices() {
  const { userId: userIdParam, deviceId: deviceIdParam } = useParams<{
    userId?: string;
    deviceId?: string;
  }>();
  const [searchParams] = useSearchParams();
  const t = useT();
  const currentUserId = Number(userIdParam ?? 0);
  const currentDeviceId = deviceIdParam ?? "";
  const currentProfileId = searchParams.get("profile");

  const { data: devices = [], isLoading } = useAdminDevices();

  // filters
  const [search, setSearch] = useState("");
  const [platforms, setPlatforms] = useState<Set<PlatformKind>>(new Set());
  const [overrideRange, setOverrideRange] = useState<Set<Exclude<OverrideRange, "all">>>(new Set());
  const [recency, setRecency] = useState<Set<Exclude<RecencyBucket, "all">>>(new Set());
  const [activeView, setActiveView] = useState<SavedView | null>(null);
  const [groupBy, setGroupBy] = useState<GroupBy>("user");
  const [overridesOnly, setOverridesOnly] = useState(false);

  // anomaly detection
  const anomalies = useMemo(() => detectAnomalies(devices, t), [devices, t]);
  const scopedDevices = useMemo(
    () => (overridesOnly ? devices.filter((d) => (d.override_count ?? 0) > 0) : devices),
    [devices, overridesOnly],
  );

  // Facet counts follow the top-level device scope, but not the local facet
  // filters, so each row shows "what would I get inside this scope".
  const platformCounts = useMemo(() => {
    const m = new Map<PlatformKind, number>();
    scopedDevices.forEach((d) => {
      const k = classifyPlatform(d.device_platform);
      m.set(k, (m.get(k) ?? 0) + 1);
    });
    return m;
  }, [scopedDevices]);

  const overrideRangeCounts = useMemo(() => {
    const m = new Map<Exclude<OverrideRange, "all">, number>();
    scopedDevices.forEach((d) => {
      const b = bucketOverrideCount(d.override_count ?? 0);
      m.set(b, (m.get(b) ?? 0) + 1);
    });
    return m;
  }, [scopedDevices]);

  const recencyCounts = useMemo(() => {
    const m = new Map<Exclude<RecencyBucket, "all">, number>();
    scopedDevices.forEach((d) => {
      const b = bucketRecency(d.last_updated);
      m.set(b, (m.get(b) ?? 0) + 1);
    });
    return m;
  }, [scopedDevices]);

  const savedViewCounts = useMemo(
    () => ({
      anomalies: scopedDevices.filter((d) => anomalies.has(d.device_id)).length,
      recent: scopedDevices.filter((d) => (ageInDays(d.last_updated) ?? Infinity) < 7).length,
      hdr: scopedDevices.filter((d) => /tv|appletv|tvos|shield/i.test(deviceKeyHints(d))).length,
      subtitle: scopedDevices.filter((d) => (d.override_count ?? 0) >= 3).length,
      dormant: scopedDevices.filter((d) => (ageInDays(d.last_updated) ?? 0) > 30).length,
    }),
    [anomalies, scopedDevices],
  );

  // filter pipeline
  const filteredDevices = useMemo(() => {
    const query = search.trim().toLowerCase();
    return scopedDevices.filter((device) => {
      // saved view
      if (activeView === "anomalies" && !anomalies.has(device.device_id)) return false;
      if (activeView === "recent" && (ageInDays(device.last_updated) ?? Infinity) >= 7)
        return false;
      if (activeView === "hdr" && !/tv|appletv|tvos|shield/i.test(deviceKeyHints(device)))
        return false;
      if (activeView === "subtitle" && (device.override_count ?? 0) < 3) return false;
      if (activeView === "dormant" && (ageInDays(device.last_updated) ?? 0) <= 30) return false;

      // platform
      if (platforms.size > 0 && !platforms.has(classifyPlatform(device.device_platform)))
        return false;

      // override count
      if (
        overrideRange.size > 0 &&
        !overrideRange.has(bucketOverrideCount(device.override_count ?? 0))
      )
        return false;

      // recency
      if (recency.size > 0 && !recency.has(bucketRecency(device.last_updated))) return false;

      // free-text search
      if (query) {
        const profileText = (device.profiles ?? [])
          .map((p) => `${p.profile_name} ${p.profile_id}`)
          .join(" ");
        const haystack = [
          device.device_name,
          device.device_id,
          device.username,
          device.email,
          device.device_platform,
          profileText,
        ]
          .filter(Boolean)
          .join(" ")
          .toLowerCase();
        if (!haystack.includes(query)) return false;
      }
      return true;
    });
  }, [scopedDevices, anomalies, activeView, platforms, overrideRange, recency, search]);

  // group pivot
  const groups = useMemo(
    () => buildGroups(filteredDevices, groupBy, t),
    [filteredDevices, groupBy, t],
  );

  // header stats (computed on full set so they don't change as you filter)
  const totalUsers = useMemo(() => new Set(devices.map((d) => d.user_id)).size, [devices]);
  const totalProfiles = useMemo(
    () => devices.reduce((sum, d) => sum + (d.profiles?.length ?? 0), 0),
    [devices],
  );
  const totalOverrides = useMemo(
    () => devices.reduce((sum, d) => sum + (d.override_count ?? 0), 0),
    [devices],
  );
  const devicesWithOverrides = useMemo(
    () => devices.filter((d) => (d.override_count ?? 0) > 0).length,
    [devices],
  );

  const hasAnyFilter =
    activeView !== null ||
    overridesOnly ||
    platforms.size > 0 ||
    overrideRange.size > 0 ||
    recency.size > 0 ||
    search.length > 0;

  const clearAllFilters = () => {
    setActiveView(null);
    setPlatforms(new Set());
    setOverrideRange(new Set());
    setRecency(new Set());
    setOverridesOnly(false);
    setSearch("");
  };

  return (
    <div className="w-full space-y-5 pb-4 sm:pb-6">
      <PageHeader
        title={t("web.admin.devices.title")}
        subtitle={t("web.admin.devices.subtitle", {
          shortcut: SEARCH_SHORTCUT_LABEL,
          kbd: (chunks) => (
            <kbd className="bg-surface/70 border-border/70 text-foreground/80 inline-flex items-center rounded border px-1.5 py-0.5 font-mono text-[0.65625rem]">
              {chunks}
            </kbd>
          ),
        })}
        actions={
          <div className="relative w-full sm:w-[340px]">
            <Search className="text-muted-foreground absolute start-3 top-1/2 h-4 w-4 -translate-y-1/2" />
            <Input
              className="bg-background/60 h-9 ps-9 pe-9 text-[0.8125rem] text-ellipsis"
              placeholder={t("web.admin.devices.search.placeholder")}
              value={search}
              onChange={(event) => setSearch(event.target.value)}
            />
            {search ? (
              <button
                type="button"
                onClick={() => setSearch("")}
                className="text-muted-foreground hover:text-foreground absolute end-2 top-1/2 -translate-y-1/2 rounded p-1 transition-colors"
                aria-label={t("web.admin.devices.search.clear")}
              >
                <X className="h-3.5 w-3.5" />
              </button>
            ) : null}
          </div>
        }
      />

      {/* fleet pulse */}
      {!isLoading && devices.length > 0 && (
        <FleetPulse
          totalUsers={totalUsers}
          totalDevices={devices.length}
          totalProfiles={totalProfiles}
          totalOverrides={totalOverrides}
          anomalyCount={anomalies.size}
          devices={devices}
          groupBy={groupBy}
          onGroupByChange={setGroupBy}
        />
      )}

      <div className="flex justify-start">
        <DeviceScopeControl
          overridesOnly={overridesOnly}
          totalDevices={devices.length}
          devicesWithOverrides={devicesWithOverrides}
          onChange={setOverridesOnly}
        />
      </div>

      {/* main 3-pane */}
      <div className="grid gap-4 lg:grid-cols-[200px_minmax(300px,360px)_minmax(0,1fr)] xl:grid-cols-[220px_minmax(320px,380px)_minmax(0,1fr)]">
        {/* filter rail */}
        <FilterRail
          activeView={activeView}
          onViewChange={setActiveView}
          savedViewCounts={savedViewCounts}
          platforms={platforms}
          onPlatformsChange={setPlatforms}
          platformCounts={platformCounts}
          overrideRange={overrideRange}
          onOverrideRangeChange={setOverrideRange}
          overrideRangeCounts={overrideRangeCounts}
          recency={recency}
          onRecencyChange={setRecency}
          recencyCounts={recencyCounts}
          hasAnyFilter={hasAnyFilter}
          onClearAll={clearAllFilters}
        />

        {/* device list */}
        <section className="surface-panel flex flex-col overflow-hidden rounded-xl border-0">
          <div className="border-border/60 text-muted-foreground flex items-center justify-between border-b px-3 py-2.5 text-[0.65625rem] tracking-[0.08em] uppercase">
            <span>
              {filteredDevices.length !== devices.length
                ? t("web.admin.devices.list.countOfTotal", {
                    count: filteredDevices.length,
                    count_text: filteredDevices.length,
                    total: devices.length,
                    muted: (chunks) => <span className="text-muted-foreground/80">{chunks}</span>,
                  })
                : t("web.admin.devices.list.count", {
                    count: filteredDevices.length,
                    count_text: filteredDevices.length,
                  })}
            </span>
            {hasAnyFilter && (
              <button
                type="button"
                onClick={clearAllFilters}
                className="hover:text-foreground transition-colors"
              >
                {t("web.admin.devices.list.clearAll")}
              </button>
            )}
          </div>

          <div
            data-device-list
            className="overlay-scroll max-h-[max(calc(100vh-22rem),10rem)] flex-1 overflow-y-auto lg:max-h-[max(calc(100vh-18rem),10rem)]"
          >
            {isLoading ? (
              <div className="space-y-1.5 p-2.5">
                {Array.from({ length: 5 }).map((_, i) => (
                  <Skeleton key={i} className="h-[58px] w-full rounded-md" />
                ))}
              </div>
            ) : filteredDevices.length === 0 ? (
              <EmptyFleet hasDevices={devices.length > 0} onClear={clearAllFilters} />
            ) : (
              <div className="divide-border/60 divide-y">
                {groups.map((group) => (
                  <DeviceGroup
                    key={`${groupBy}:${group.key}`}
                    group={group}
                    anomalies={anomalies}
                    currentUserId={currentUserId}
                    currentDeviceId={currentDeviceId}
                    currentProfileId={currentProfileId}
                    forceOpen={hasAnyFilter || groups.length === 1}
                  />
                ))}
              </div>
            )}
          </div>
        </section>

        {/* detail */}
        <section className="surface-panel overflow-hidden rounded-xl border-0">
          {currentUserId > 0 && currentDeviceId ? (
            <DeviceDetailPanel
              key={`${currentUserId}:${currentDeviceId}`}
              userId={currentUserId}
              deviceId={currentDeviceId}
              initialProfileId={currentProfileId}
              anomaly={anomalies.get(currentDeviceId) ?? null}
              defaultShowAllSettings={!overridesOnly}
            />
          ) : (
            <EmptyDetail />
          )}
        </section>
      </div>
    </div>
  );
}

// ─────────────────────────────────────────────────────────────────────
// Fleet pulse strip — stats + density histogram + group-by toggle
// ─────────────────────────────────────────────────────────────────────

function FleetPulse({
  totalUsers,
  totalDevices,
  totalProfiles,
  totalOverrides,
  anomalyCount,
  devices,
  groupBy,
  onGroupByChange,
}: {
  totalUsers: number;
  totalDevices: number;
  totalProfiles: number;
  totalOverrides: number;
  anomalyCount: number;
  devices: AdminDeviceSummary[];
  groupBy: GroupBy;
  onGroupByChange: (v: GroupBy) => void;
}) {
  const t = useT();
  // sorted override counts for the histogram
  const sortedCounts = useMemo(
    () => [...devices].map((d) => d.override_count ?? 0).sort((a, b) => b - a),
    [devices],
  );
  const maxCount = sortedCounts[0] ?? 0;

  return (
    <div className="surface-panel-subtle text-muted-foreground flex flex-wrap items-center gap-x-6 gap-y-3 rounded-xl px-4 py-3 text-[0.75rem]">
      <SeparatedRow wide separatorClassName="text-muted-foreground/30">
        <Stat
          label={t("web.admin.devices.stats.users", { count: totalUsers })}
          value={totalUsers}
        />
        <Stat
          label={t("web.admin.devices.stats.devices", { count: totalDevices })}
          value={totalDevices}
        />
        <Stat
          label={t("web.admin.devices.stats.profiles", { count: totalProfiles })}
          value={totalProfiles}
        />
        <Stat
          label={t("web.admin.devices.stats.overrides", { count: totalOverrides })}
          value={totalOverrides}
        />
        {anomalyCount > 0 && (
          <Stat
            label={t("web.admin.devices.stats.anomalies", { count: anomalyCount })}
            value={anomalyCount}
            tone="destructive"
          />
        )}
      </SeparatedRow>

      <div className="text-muted-foreground/80 flex items-center gap-2 font-mono text-[0.625rem] tracking-[0.06em] uppercase">
        <span>{t("web.admin.devices.stats.density")}</span>
        <Histogram counts={sortedCounts} max={maxCount} />
      </div>

      <div className="ms-auto flex flex-wrap items-center justify-end gap-2">
        <span className="text-muted-foreground text-[0.625rem] tracking-[0.08em] uppercase">
          {t("web.admin.devices.groupBy.label")}
        </span>
        <SegmentedControl
          label={t("web.admin.devices.groupBy.label")}
          value={groupBy}
          onChange={onGroupByChange}
          options={[
            { value: "user", label: t("web.admin.devices.groupBy.user") },
            { value: "platform", label: t("web.admin.devices.groupBy.platform") },
            { value: "activity", label: t("web.admin.devices.groupBy.activity") },
          ]}
        />
      </div>
    </div>
  );
}

function DeviceScopeControl({
  overridesOnly,
  totalDevices,
  devicesWithOverrides,
  onChange,
}: {
  overridesOnly: boolean;
  totalDevices: number;
  devicesWithOverrides: number;
  onChange: (overridesOnly: boolean) => void;
}) {
  const t = useT();
  return (
    <div className="border-border/70 bg-background/40 inline-flex overflow-hidden rounded-md border">
      <button
        type="button"
        onClick={() => onChange(false)}
        aria-pressed={!overridesOnly}
        className={cn(
          "inline-flex items-center gap-2 px-3.5 py-2 text-[0.8125rem] font-medium transition-colors",
          segmentClass(!overridesOnly),
        )}
      >
        <span>{t("web.admin.devices.scope.allDevices")}</span>
        <span className="text-muted-foreground font-mono text-[0.71875rem] tabular-nums">
          {numberText(totalDevices)}
        </span>
      </button>
      <button
        type="button"
        onClick={() => onChange(true)}
        aria-pressed={overridesOnly}
        className={cn(
          "border-border/60 inline-flex items-center gap-2 border-s px-3.5 py-2 text-[0.8125rem] font-medium transition-colors",
          segmentClass(overridesOnly),
        )}
      >
        <span>{t("web.admin.devices.scope.withOverrides")}</span>
        <span className="text-muted-foreground font-mono text-[0.71875rem] tabular-nums">
          {devicesWithOverrides}
        </span>
      </button>
    </div>
  );
}

function SettingsScopeControl({
  showAllSettings,
  totalSettings,
  overrideCount,
  disabled,
  lockToAllSettings,
  onChange,
}: {
  showAllSettings: boolean;
  totalSettings: number;
  overrideCount: number;
  disabled: boolean;
  lockToAllSettings: boolean;
  onChange: (showAllSettings: boolean) => void;
}) {
  const t = useT();
  const canShowOverrides = !disabled && !lockToAllSettings;

  return (
    <div
      className={cn(
        "border-border/70 bg-background/40 inline-flex overflow-hidden rounded-md border",
        disabled && "opacity-40",
      )}
      title={
        disabled
          ? t("web.admin.devices.settingsScope.noProfile")
          : lockToAllSettings
            ? t("web.admin.devices.settingsScope.noOverrides")
            : undefined
      }
    >
      <button
        type="button"
        onClick={() => {
          if (!disabled) onChange(true);
        }}
        disabled={disabled}
        aria-pressed={showAllSettings}
        className={cn(
          "inline-flex items-center gap-1.5 px-2.5 py-1 text-[0.71875rem] transition-colors disabled:cursor-not-allowed",
          segmentClass(showAllSettings),
        )}
      >
        <span>{t("web.admin.devices.settingsScope.allSettings")}</span>
        <span className="text-muted-foreground font-mono text-[0.65625rem] tabular-nums">
          {numberText(totalSettings)}
        </span>
      </button>
      <button
        type="button"
        onClick={() => {
          if (canShowOverrides) onChange(false);
        }}
        disabled={!canShowOverrides}
        aria-pressed={!showAllSettings}
        className={cn(
          "border-border/60 inline-flex items-center gap-1.5 border-s px-2.5 py-1 text-[0.71875rem] transition-colors disabled:cursor-not-allowed disabled:opacity-50",
          segmentClass(!showAllSettings),
        )}
      >
        <span>{t("web.admin.devices.settingsScope.overrides")}</span>
        <span className="text-muted-foreground font-mono text-[0.65625rem] tabular-nums">
          {numberText(overrideCount)}
        </span>
      </button>
    </div>
  );
}

function Stat({ label, value, tone }: { label: string; value: number; tone?: "destructive" }) {
  return (
    <span className="inline-flex items-baseline gap-1.5">
      <span
        className={cn(
          "font-medium tabular-nums",
          tone === "destructive" ? "text-destructive" : "text-foreground",
        )}
      >
        {value}
      </span>
      <span className="text-muted-foreground text-[0.625rem] tracking-[0.08em] uppercase">
        {label}
      </span>
    </span>
  );
}

/**
 * A wrapping row with a separator between its items. Each item carries the
 * separator before it, and the row starts one separator slot outside a
 * clipped box, so the separator that would lead a line is hidden and none
 * ends one. The slot has a fixed width so the offset always matches it; a
 * wider separator (the pseudo-locale's) is centred and clipped to the slot.
 * The padding and matching negative margin on the clip box keep a focus ring
 * at a line start visible. The admin user header lays out its meta line the
 * same way.
 */
function SeparatedRow({
  wide = false,
  separatorClassName,
  className,
  children,
}: {
  /** A wider slot around each separator, for spaced-out stats. */
  wide?: boolean;
  separatorClassName: string;
  className?: string;
  children: ReactNode;
}) {
  const t = useT();
  return (
    <div className={cn("-mx-1 min-w-0 overflow-x-clip px-1", className)}>
      <div className={cn("flex flex-wrap items-baseline gap-y-1", wide ? "-ms-9" : "-ms-5")}>
        {Children.toArray(children).map((child, i) => (
          <span
            key={isValidElement(child) ? child.key : i}
            className="inline-flex max-w-full min-w-0 items-baseline"
          >
            <span
              aria-hidden
              className={cn(
                "inline-flex shrink-0 justify-center overflow-hidden whitespace-nowrap",
                wide ? "w-9" : "w-5",
                separatorClassName,
              )}
            >
              {t("web.admin.devices.separator")}
            </span>
            <span className="min-w-0 wrap-anywhere">{child}</span>
          </span>
        ))}
      </div>
    </div>
  );
}

function Histogram({ counts, max }: { counts: number[]; max: number }) {
  // 28 bars feels right for the "fleet at a glance" — if there are more
  // devices we sample, fewer we just render what we have.
  const SLOTS = 28;
  const slots: number[] = useMemo(() => {
    if (counts.length === 0) return Array.from({ length: SLOTS }, () => 0);
    if (counts.length <= SLOTS) {
      return [...counts, ...Array(SLOTS - counts.length).fill(0)];
    }
    const step = counts.length / SLOTS;
    return Array.from({ length: SLOTS }, (_, i) => counts[Math.floor(i * step)] ?? 0);
  }, [counts]);

  const safeMax = Math.max(max, 1);
  return (
    <span className="flex h-6 items-end gap-[2px]" aria-hidden>
      {slots.map((n, i) => {
        const h = Math.max((n / safeMax) * 100, n > 0 ? 16 : 6);
        const tone =
          n === 0
            ? "bg-border/60"
            : n >= safeMax * 0.6
              ? "bg-foreground/85"
              : "bg-muted-foreground/70";
        return (
          <span
            key={i}
            className={cn("w-[3px] rounded-[1px] transition-colors", tone)}
            style={{ height: `${h}%` }}
          />
        );
      })}
    </span>
  );
}

/**
 * A segment of one of the page's segmented controls. The chosen one carries a
 * foreground bar along its bottom edge: a fill alone sits within 1.5:1 of its
 * neighbours, and in high contrast every label is the same colour. Forced
 * colors drops the shadow, so there the label is underlined instead.
 */
function segmentClass(selected: boolean) {
  return selected
    ? "bg-surface-hover text-foreground shadow-[inset_0_-2px_0_var(--foreground)] forced-colors:underline forced-colors:decoration-2 forced-colors:underline-offset-2"
    : "text-muted-foreground hover:bg-surface-hover/40 hover:text-foreground";
}

function SegmentedControl<T extends string>({
  label,
  value,
  onChange,
  options,
}: {
  /** The group's accessible name. */
  label: string;
  value: T;
  onChange: (v: T) => void;
  options: { value: T; label: string }[];
}) {
  return (
    <div
      role="group"
      aria-label={label}
      className="border-border/70 bg-background/40 inline-flex overflow-hidden rounded-md border"
    >
      {options.map((opt, i) => {
        const active = value === opt.value;
        return (
          <button
            key={opt.value}
            type="button"
            aria-pressed={active}
            onClick={() => onChange(opt.value)}
            className={cn(
              "px-2.5 py-1 text-[0.71875rem] transition-colors",
              i > 0 && "border-border/60 border-s",
              segmentClass(active),
            )}
          >
            {opt.label}
          </button>
        );
      })}
    </div>
  );
}

// ─────────────────────────────────────────────────────────────────────
// Filter rail — saved views + facets
// ─────────────────────────────────────────────────────────────────────

function FilterRail({
  activeView,
  onViewChange,
  savedViewCounts,
  platforms,
  onPlatformsChange,
  platformCounts,
  overrideRange,
  onOverrideRangeChange,
  overrideRangeCounts,
  recency,
  onRecencyChange,
  recencyCounts,
  hasAnyFilter,
  onClearAll,
}: {
  activeView: SavedView | null;
  onViewChange: (v: SavedView | null) => void;
  savedViewCounts: Record<SavedView, number>;
  platforms: Set<PlatformKind>;
  onPlatformsChange: (next: Set<PlatformKind>) => void;
  platformCounts: Map<PlatformKind, number>;
  overrideRange: Set<Exclude<OverrideRange, "all">>;
  onOverrideRangeChange: (next: Set<Exclude<OverrideRange, "all">>) => void;
  overrideRangeCounts: Map<Exclude<OverrideRange, "all">, number>;
  recency: Set<Exclude<RecencyBucket, "all">>;
  onRecencyChange: (next: Set<Exclude<RecencyBucket, "all">>) => void;
  recencyCounts: Map<Exclude<RecencyBucket, "all">, number>;
  hasAnyFilter: boolean;
  onClearAll: () => void;
}) {
  const t = useT();
  const togglePlatform = (k: PlatformKind) => {
    const next = new Set(platforms);
    if (next.has(k)) next.delete(k);
    else next.add(k);
    onPlatformsChange(next);
  };
  const toggleRange = (b: Exclude<OverrideRange, "all">) => {
    const next = new Set(overrideRange);
    if (next.has(b)) next.delete(b);
    else next.add(b);
    onOverrideRangeChange(next);
  };
  const toggleRecency = (b: Exclude<RecencyBucket, "all">) => {
    const next = new Set(recency);
    if (next.has(b)) next.delete(b);
    else next.add(b);
    onRecencyChange(next);
  };

  // available platforms (only render facets that have at least one device)
  const availablePlatforms = PLATFORM_ORDER.filter((k) => (platformCounts.get(k) ?? 0) > 0);

  return (
    <aside className="surface-panel hidden h-fit flex-col gap-5 overflow-hidden rounded-xl border-0 px-3 py-4 text-[0.78125rem] lg:flex">
      <FilterGroup
        label={t("web.admin.devices.filters.savedViews")}
        action={
          hasAnyFilter ? (
            <button
              type="button"
              onClick={onClearAll}
              className="text-muted-foreground hover:text-foreground italic transition-colors"
            >
              {t("web.admin.devices.filters.clear")}
            </button>
          ) : null
        }
      >
        <SavedViewRow
          icon={<AlertTriangle className="h-3.5 w-3.5" />}
          label={t("web.admin.devices.filters.anomalies")}
          count={savedViewCounts.anomalies}
          active={activeView === "anomalies"}
          tone="destructive"
          onClick={() => onViewChange(activeView === "anomalies" ? null : "anomalies")}
        />
        <SavedViewRow
          icon={<Clock className="h-3.5 w-3.5" />}
          label={t("web.admin.devices.filters.recent")}
          count={savedViewCounts.recent}
          active={activeView === "recent"}
          onClick={() => onViewChange(activeView === "recent" ? null : "recent")}
        />
        <SavedViewRow
          icon={<Sparkles className="h-3.5 w-3.5" />}
          label={t("web.admin.devices.filters.hdr")}
          count={savedViewCounts.hdr}
          active={activeView === "hdr"}
          onClick={() => onViewChange(activeView === "hdr" ? null : "hdr")}
        />
        <SavedViewRow
          icon={<Subtitles className="h-3.5 w-3.5" />}
          label={t("web.admin.devices.filters.heavyCustomizers")}
          count={savedViewCounts.subtitle}
          active={activeView === "subtitle"}
          onClick={() => onViewChange(activeView === "subtitle" ? null : "subtitle")}
        />
        <SavedViewRow
          icon={<Activity className="h-3.5 w-3.5" />}
          label={t("web.admin.devices.filters.dormant")}
          count={savedViewCounts.dormant}
          active={activeView === "dormant"}
          onClick={() => onViewChange(activeView === "dormant" ? null : "dormant")}
        />
      </FilterGroup>

      {availablePlatforms.length > 1 && (
        <FilterGroup label={t("web.admin.devices.filters.platform")}>
          {availablePlatforms.map((k) => (
            <FacetCheckbox
              key={k}
              label={platformKindLabel(k)}
              count={platformCounts.get(k) ?? 0}
              checked={platforms.has(k)}
              onToggle={() => togglePlatform(k)}
            />
          ))}
        </FilterGroup>
      )}

      <FilterGroup label={t("web.admin.devices.filters.overrideCount")}>
        {OVERRIDE_RANGES.map((b) => (
          <FacetCheckbox
            key={b}
            label={b === "none" ? t("web.admin.devices.filters.overrideNone") : b}
            count={overrideRangeCounts.get(b) ?? 0}
            checked={overrideRange.has(b)}
            onToggle={() => toggleRange(b)}
          />
        ))}
      </FilterGroup>

      <FilterGroup label={t("web.admin.devices.filters.lastSeen")}>
        {RECENCY_BUCKETS.map((b) => (
          <FacetCheckbox
            key={b}
            label={t(RECENCY_FILTER_LABELS[b])}
            count={recencyCounts.get(b) ?? 0}
            checked={recency.has(b)}
            onToggle={() => toggleRecency(b)}
          />
        ))}
      </FilterGroup>
    </aside>
  );
}

function FilterGroup({
  label,
  action,
  children,
}: {
  label: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div>
      <div className="text-muted-foreground mb-2 flex items-center justify-between px-1 text-[0.625rem] font-semibold tracking-[0.12em] uppercase">
        <span>{label}</span>
        {action}
      </div>
      <div className="space-y-0.5">{children}</div>
    </div>
  );
}

function SavedViewRow({
  icon,
  label,
  count,
  active,
  tone,
  onClick,
}: {
  icon: ReactNode;
  label: string;
  count: number;
  active: boolean;
  tone?: "destructive";
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={cn(
        "group flex w-full items-start gap-2 rounded-md px-2 py-1.5 text-start transition-colors",
        active
          ? "bg-surface-hover/70 text-foreground"
          : "text-muted-foreground hover:bg-surface-hover/40 hover:text-foreground",
      )}
    >
      <span
        className={cn(
          "flex h-lh shrink-0 items-center transition-colors",
          tone === "destructive"
            ? "text-destructive/85"
            : active
              ? "text-foreground/90"
              : "text-muted-foreground/70 group-hover:text-foreground/80",
        )}
      >
        {icon}
      </span>
      <span className="min-w-0 flex-1 break-words">{label}</span>
      <span className="flex h-lh items-center">
        <span
          className={cn(
            "font-mono text-[0.65625rem] tabular-nums",
            active ? "text-foreground" : "text-muted-foreground",
          )}
        >
          {numberText(count)}
        </span>
      </span>
    </button>
  );
}

function FacetCheckbox({
  label,
  count,
  checked,
  onToggle,
}: {
  label: string;
  count: number;
  checked: boolean;
  onToggle: () => void;
}) {
  return (
    <label
      className={cn(
        "group flex cursor-pointer items-center justify-between rounded-md px-2 py-1.5 transition-colors",
        checked
          ? "bg-surface-hover/60 text-foreground"
          : "text-muted-foreground hover:bg-surface-hover/30 hover:text-foreground",
      )}
    >
      <span className="flex items-center gap-2">
        <input
          type="checkbox"
          className="border-input bg-background/60 checked:bg-foreground checked:border-foreground checked:text-background h-3 w-3 cursor-pointer appearance-none rounded-[3px] border transition-colors checked:bg-[image:url('data:image/svg+xml;utf8,<svg%20xmlns=%22http://www.w3.org/2000/svg%22%20viewBox=%220%200%2012%2012%22%20fill=%22none%22%20stroke=%22%23141417%22%20stroke-width=%222.4%22%20stroke-linecap=%22round%22%20stroke-linejoin=%22round%22><polyline%20points=%222.5,6.5%205,9%209.5,3.5%22/></svg>')] checked:bg-[length:9px_9px] checked:bg-center checked:bg-no-repeat"
          checked={checked}
          onChange={onToggle}
        />
        <span>{label}</span>
      </span>
      <span
        className={cn(
          "font-mono text-[0.65625rem] tabular-nums",
          checked ? "text-foreground" : "text-muted-foreground",
        )}
      >
        {numberText(count)}
      </span>
    </label>
  );
}

// ─────────────────────────────────────────────────────────────────────
// Device list — grouped, with override gauge + anomaly indicator
// ─────────────────────────────────────────────────────────────────────

interface DeviceGroupData {
  key: string;
  label: string;
  href?: string;
  devices: AdminDeviceSummary[];
  meta: { devices: number; profiles: number; overrides: number; lastUpdated?: string };
  anomalyCount: number;
}

function buildGroups(
  devices: AdminDeviceSummary[],
  groupBy: GroupBy,
  t: Translate,
): DeviceGroupData[] {
  type Entry = { key: string; label: string; href?: string; list: AdminDeviceSummary[] };
  const byKey = new Map<string, Entry>();

  const keyFor = (d: AdminDeviceSummary): { key: string; label: string; href?: string } => {
    if (groupBy === "user") {
      return {
        key: `u:${d.user_id}`,
        label:
          d.username || d.email || t("web.admin.devices.group.userFallback", { id: d.user_id }),
        href: `/admin/users/${d.user_id}`,
      };
    }
    if (groupBy === "platform") {
      const k = classifyPlatform(d.device_platform);
      return { key: `p:${k}`, label: platformKindLabel(k) };
    }
    // activity
    const b = bucketRecency(d.last_updated);
    return { key: `a:${b}`, label: t(ACTIVITY_GROUP_LABELS[b]) };
  };

  devices.forEach((d) => {
    const { key, label, href } = keyFor(d);
    const existing = byKey.get(key);
    if (existing) {
      existing.list.push(d);
    } else {
      byKey.set(key, { key, label, href, list: [d] });
    }
  });

  const all = Array.from(byKey.values()).map<DeviceGroupData>((entry) => {
    const list = entry.list;
    const overrides = list.reduce((s, d) => s + (d.override_count ?? 0), 0);
    const profiles = list.reduce((s, d) => s + (d.profiles?.length ?? 0), 0);
    const lastUpdated = list
      .map((d) => d.last_updated)
      .filter(Boolean)
      .sort()
      .pop();
    return {
      key: entry.key,
      label: entry.label,
      href: entry.href,
      devices: list,
      meta: { devices: list.length, profiles, overrides, lastUpdated },
      anomalyCount: 0, // filled in by caller (it has the anomaly set)
    };
  });

  // Stable, useful ordering per pivot; platform and activity groups sort by
  // their key, so the order doesn't depend on the (translated) labels.
  if (groupBy === "user") {
    all.sort((a, b) => a.label.localeCompare(b.label));
  } else {
    const order = new Map<string, number>(
      groupBy === "platform"
        ? PLATFORM_ORDER.map((k, i) => [`p:${k}`, i])
        : RECENCY_BUCKETS.map((b, i) => [`a:${b}`, i]),
    );
    all.sort((a, b) => (order.get(a.key) ?? 99) - (order.get(b.key) ?? 99));
  }
  return all;
}

function DeviceGroup({
  group,
  anomalies,
  currentUserId,
  currentDeviceId,
  currentProfileId,
  forceOpen,
}: {
  group: DeviceGroupData;
  anomalies: Map<string, DeviceAnomalyReason>;
  currentUserId: number;
  currentDeviceId: string;
  currentProfileId: string | null;
  forceOpen: boolean;
}) {
  const t = useT();
  const groupAnomalies = group.devices.filter((d) => anomalies.has(d.device_id)).length;
  const containsActive = group.devices.some(
    (d) => d.user_id === currentUserId && d.device_id === currentDeviceId,
  );
  // Default behavior: collapsed. We override to open when (a) the active
  // device lives in this group, or (b) the parent told us to force open
  // (search/filter active, or only one group). User clicks toggle this
  // local state; whenever the external triggers change we resync, so a
  // newly-applied filter expands everything as expected. We use the
  // "adjusting state on prop change" pattern (rather than useEffect) to
  // avoid cascading renders.
  const externalOpen = forceOpen || containsActive;
  const [open, setOpen] = useState(externalOpen);
  const [prevExternal, setPrevExternal] = useState(externalOpen);
  if (prevExternal !== externalOpen) {
    setPrevExternal(externalOpen);
    setOpen(externalOpen);
  }

  return (
    <section>
      <header className="bg-surface border-border/40 sticky top-0 z-10 flex items-baseline justify-between gap-2 border-b px-3 py-2">
        <button
          type="button"
          onClick={() => setOpen((v) => !v)}
          aria-expanded={open}
          aria-controls={`device-group-${group.key}`}
          className="text-foreground hover:text-foreground/80 group flex min-w-0 flex-1 items-center gap-1.5 text-start transition-colors"
        >
          <ChevronRight
            className={cn(
              "text-muted-foreground/70 group-hover:text-foreground h-3 w-3 shrink-0 transition-transform",
              open && "rotate-90 rtl:-rotate-90",
            )}
          />
          <span className="truncate text-[0.78125rem] font-semibold">{group.label}</span>
        </button>
        <div className="flex shrink-0 items-center gap-2">
          {group.href && (
            <Link
              to={group.href}
              onClick={(e) => e.stopPropagation()}
              className="text-muted-foreground/70 hover:text-foreground inline-flex items-center transition-colors"
              aria-label={t("web.admin.devices.group.open", { name: group.label })}
            >
              <ArrowUpRight className="h-3 w-3" />
            </Link>
          )}
          {groupAnomalies > 0 && (
            <span className="text-destructive-label bg-destructive/10 inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[0.625rem] tracking-[0.04em]">
              <AlertTriangle className="h-2.5 w-2.5" />
              {groupAnomalies}
            </span>
          )}
          <span className="text-muted-foreground font-mono text-[0.65625rem] tabular-nums">
            {t("web.admin.devices.group.meta", {
              devices: group.meta.devices,
              profiles: group.meta.profiles,
              overrides: group.meta.overrides,
            })}
          </span>
        </div>
      </header>
      {open && (
        <ul id={`device-group-${group.key}`} className="space-y-0.5 px-1.5 pb-1.5">
          {group.devices.map((device) => (
            <li key={`${device.user_id}:${device.device_id}`}>
              <DeviceRow
                device={device}
                isAnomaly={anomalies.has(device.device_id)}
                active={device.user_id === currentUserId && device.device_id === currentDeviceId}
                activeProfileId={currentProfileId}
              />
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

/** How long after a pointer press or release a row's focus counts as coming from it. */
const POINTER_FOCUS_WINDOW_MS = 1000;

/** Scrolls the device list so its group's sticky header no longer covers `row`. */
function revealRowUnderHeader(row: HTMLElement) {
  const header = row.closest("section")?.querySelector("header");
  const list = row.closest<HTMLElement>("[data-device-list]");
  if (!header || !list) return;
  const overlap = header.getBoundingClientRect().bottom - row.getBoundingClientRect().top;
  if (overlap > 0) list.scrollTop -= overlap;
}

function DeviceRow({
  device,
  isAnomaly,
  active,
  activeProfileId,
}: {
  device: AdminDeviceSummary;
  isAnomaly: boolean;
  active: boolean;
  activeProfileId: string | null;
}) {
  const t = useT();
  const lastPointerDown = useRef(Number.NEGATIVE_INFINITY);
  const lastPointerUp = useRef(Number.NEGATIVE_INFINITY);
  const kind = classifyPlatform(device.device_platform);
  const profileSuffix = activeProfileId ? `?profile=${encodeURIComponent(activeProfileId)}` : "";
  const href = `/admin/devices/${device.user_id}/${encodeURIComponent(device.device_id)}${profileSuffix}`;
  const recency = bucketRecency(device.last_updated);

  return (
    <Link
      to={href}
      // The margin keeps a row that keyboard focus scrolls to clear of its
      // group's sticky header. Firefox doesn't scroll a partly covered row on
      // focus, and a larger minimum font can make the header taller than the
      // margin, so move the row out from under the header here. Not for a
      // pointer press: it focuses on mousedown (or on a tap), and moving the
      // row then would land the release elsewhere and lose the click. Times,
      // not a flag: a touch held longer than the window still focuses just
      // after its release, and a press that never focuses (a right-click, a
      // press on the focused row) ages out instead of blocking the keyboard.
      onPointerDown={() => {
        lastPointerDown.current = performance.now();
      }}
      onPointerUp={() => {
        lastPointerUp.current = performance.now();
      }}
      onFocus={(e) => {
        const now = performance.now();
        if (
          now - lastPointerDown.current < POINTER_FOCUS_WINDOW_MS ||
          now - lastPointerUp.current < POINTER_FOCUS_WINDOW_MS
        ) {
          return;
        }
        revealRowUnderHeader(e.currentTarget);
      }}
      className={cn(
        "group relative flex scroll-mt-10 items-center gap-2.5 rounded-md px-2 py-1.5 transition-colors",
        active ? "bg-surface-hover/70" : "hover:bg-surface-hover/40",
      )}
    >
      <span
        aria-hidden
        className={cn(
          "absolute start-0 top-1.5 bottom-1.5 w-[2px] rounded-e transition-opacity",
          active ? "bg-foreground opacity-100" : "opacity-0",
        )}
      />
      <PlatformTile kind={kind} />
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-1.5">
          <span dir="auto" className="text-foreground truncate text-[0.8125rem] font-medium">
            {device.device_name || t("web.admin.devices.unnamedDevice")}
          </span>
          {isAnomaly && (
            <span
              className="bg-destructive/90 ring-destructive/20 h-1.5 w-1.5 shrink-0 rounded-full ring-2"
              title={t("web.admin.devices.row.anomalyTitle")}
              aria-label={t("web.admin.devices.row.anomalyAriaLabel")}
            />
          )}
        </div>
        <div className="text-muted-foreground/80 mt-0.5 flex items-center gap-1.5 truncate text-[0.6875rem]">
          <span className="truncate">{platformLabel(device.device_platform)}</span>
          <span className="text-muted-foreground/40">{t("web.admin.devices.separator")}</span>
          <span className={cn("tabular-nums", recency === "<24h" && "text-success-label")}>
            {formatRelative(device.last_updated)}
          </span>
        </div>
      </div>
      <OverrideGauge count={device.override_count ?? 0} active={active} />
    </Link>
  );
}

function OverrideGauge({ count, active }: { count: number; active: boolean }) {
  const SLOTS = 5;
  // Map count to slots: 0→0, 1-2→1-2, 3→3, 4-5→4, 6+→5 (full)
  const filled = count === 0 ? 0 : count >= 6 ? 5 : Math.min(count, 5);
  return (
    <div className="flex shrink-0 items-center gap-1.5">
      <span className="flex items-end gap-[2px]" aria-hidden>
        {Array.from({ length: SLOTS }).map((_, i) => (
          <span
            key={i}
            className={cn(
              "h-3 w-[3px] rounded-[1px] transition-colors",
              i < filled ? "bg-foreground/85" : "bg-border",
            )}
          />
        ))}
      </span>
      <span
        className={cn(
          "min-w-[14px] text-end font-mono text-[0.6875rem] tabular-nums",
          active ? "text-foreground" : "text-muted-foreground/85",
        )}
      >
        {numberText(count)}
      </span>
    </div>
  );
}

// ─────────────────────────────────────────────────────────────────────
// Empty states
// ─────────────────────────────────────────────────────────────────────

function EmptyFleet({ hasDevices, onClear }: { hasDevices: boolean; onClear: () => void }) {
  const t = useT();
  return (
    <div className="flex flex-col items-center gap-3 px-4 py-14 text-center">
      <p className="text-foreground text-sm font-medium">
        {hasDevices
          ? t("web.admin.devices.empty.noMatchTitle")
          : t("web.admin.devices.empty.noDevicesTitle")}
      </p>
      <p className="text-muted-foreground max-w-xs text-[0.78125rem] leading-relaxed">
        {hasDevices
          ? t("web.admin.devices.empty.noMatchBody")
          : t("web.admin.devices.empty.noDevicesBody")}
      </p>
      {hasDevices && (
        <Button variant="outline" size="sm" onClick={onClear}>
          {t("web.admin.devices.empty.clearFilters")}
        </Button>
      )}
    </div>
  );
}

function EmptyDetail() {
  const t = useT();
  return (
    <div className="flex min-h-[420px] flex-col items-center justify-center gap-2 px-6 py-16 text-center">
      <h2 className="text-foreground text-base font-medium">
        {t("web.admin.devices.detail.emptyTitle")}
      </h2>
      <p className="text-muted-foreground max-w-sm text-[0.8125rem] leading-relaxed">
        {t("web.admin.devices.detail.emptyBody")}
      </p>
    </div>
  );
}

// ─────────────────────────────────────────────────────────────────────
// Detail panel — header with instrument readout + profile tabs
// ─────────────────────────────────────────────────────────────────────

function DeviceDetailPanel({
  userId,
  deviceId,
  initialProfileId,
  anomaly,
  defaultShowAllSettings,
}: {
  userId: number;
  deviceId: string;
  initialProfileId: string | null;
  /** Reason this device was flagged, or null if no anomaly. */
  anomaly: DeviceAnomalyReason | null;
  defaultShowAllSettings: boolean;
}) {
  const t = useT();
  useDateTimeFormat();
  const isAnomaly = anomaly !== null;
  // The detail endpoint supplies registration metadata — device name, owner,
  // which profiles have ever used it — which is not a setting and has no
  // canonical equivalent. The overrides themselves come from the canonical
  // values API, because the detail endpoint's `settings` array still reports
  // the legacy device-settings table that nothing writes to any more.
  const { data, isLoading } = useAdminDeviceDetail(userId, deviceId);
  const {
    data: overrides,
    isLoading: overridesLoading,
    isError: overridesError,
  } = useAdminDeviceOverrides(userId, deviceId);
  // The owner's stored values at every scope, so rows the device doesn't
  // override can show what they inherit. Same cached list the overrides read.
  const { data: storedSettings } = useAdminUserSettings(userId);
  const { data: capabilities } = useSettingsCapabilities();
  const manifestRevision = capabilities?.manifest_revision;
  const supportsSetting = (key: string) => {
    const definition = getSettingDefinition(key);
    return !definition || (manifestRevision ?? 0) >= definition.introducedIn;
  };
  const updateSetting = useUpdateAdminUserDeviceSetting();
  const deleteSetting = useDeleteAdminUserDeviceSetting();
  const deleteProfileOverrides = useDeleteAllAdminUserDeviceSettingsForDevice();
  const settingTarget = (setting: AdminDeviceSetting) => ({
    userId,
    profileId: setting.profile_id,
    deviceId: setting.device_id,
    key: setting.key,
  });
  const savePanelSetting = async (setting: AdminDeviceSetting, value: string) => {
    if (!supportsSetting(setting.key)) throw new Error("Setting is unavailable");
    await updateSetting.mutateAsync({ ...settingTarget(setting), value });
  };
  const resetPanelSetting = async (setting: AdminDeviceSetting) => {
    if (!supportsSetting(setting.key)) throw new Error("Setting is unavailable");
    await deleteSetting.mutateAsync(settingTarget(setting));
  };
  const [settingToReset, setSettingToReset] = useState<AdminDeviceSetting | null>(null);
  const [profileToReset, setProfileToReset] = useState<{ id: string; name: string } | null>(null);
  // The row the editor opened on: a real override or a synthesized default
  // row from the manifest. The subtitle appearance editor reads the live row
  // for the same target below, so it sees an override its own save created.
  const [jsonEditor, setJsonEditor] = useState<{ setting: AdminDeviceSetting } | null>(null);
  const [jsonValue, setJsonValue] = useState("");
  const closeJsonEditor = () => {
    setJsonEditor(null);
    setJsonValue("");
  };
  // When on, the profile tabs render every device-scoped setting from the
  // manifest — not just the ones currently overridden — so the admin can
  // create overrides on settings that haven't been touched yet.
  const [showAllSettings, setShowAllSettings] = useState(defaultShowAllSettings);
  const [prevDefaultShowAllSettings, setPrevDefaultShowAllSettings] =
    useState(defaultShowAllSettings);
  if (prevDefaultShowAllSettings !== defaultShowAllSettings) {
    setPrevDefaultShowAllSettings(defaultShowAllSettings);
    setShowAllSettings(defaultShowAllSettings);
  }

  const profileTabs = useMemo<DeviceProfileTabEntry[]>(() => {
    if (!data) return [];
    const grouped = new Map<string, DeviceProfileTabEntry>();
    // Registered profiles come first so a profile that has used the device but
    // overridden nothing still gets a (possibly empty) tab.
    for (const profile of data.profiles ?? []) {
      const profileId = profile.profile_id || UNKNOWN_PROFILE_ID;
      grouped.set(profileId, {
        profileId,
        profileName: profile.profile_name || profileId,
        settings: [],
      });
    }
    for (const setting of overrides) {
      const definition = getSettingDefinition(setting.key);
      if (definition && (manifestRevision ?? 0) < definition.introducedIn) continue;
      const profileId = setting.profile_id || UNKNOWN_PROFILE_ID;
      const existing = grouped.get(profileId);
      if (existing) {
        existing.settings.push(setting);
      } else {
        grouped.set(profileId, {
          profileId,
          profileName: setting.profile_name || profileId,
          settings: [setting],
        });
      }
    }
    return Array.from(grouped.values());
  }, [data, overrides, manifestRevision]);

  if (isLoading || overridesLoading) {
    return (
      <div className="space-y-4 p-5">
        <Skeleton className="h-16 w-full rounded-md" />
        <Skeleton className="h-32 w-full rounded-md" />
        <Skeleton className="h-32 w-full rounded-md" />
      </div>
    );
  }

  // Without the stored values every row would read as "app default" and
  // edits would start from values the account may not have.
  if (overridesError) {
    return (
      <div className="flex min-h-[320px] flex-col items-center justify-center gap-1 text-center">
        <div className="text-foreground text-sm font-medium">
          {t("web.admin.devices.detail.loadErrorTitle")}
        </div>
        <div className="text-muted-foreground max-w-xs text-xs">
          {t("web.admin.devices.detail.loadErrorBody")}
        </div>
      </div>
    );
  }

  if (!data) {
    return (
      <div className="flex min-h-[320px] flex-col items-center justify-center gap-1 text-center">
        <div className="text-foreground text-sm font-medium">
          {t("web.admin.devices.detail.notFoundTitle")}
        </div>
        <div className="text-muted-foreground max-w-xs text-xs">
          {t("web.admin.devices.detail.notFoundBody")}
        </div>
      </div>
    );
  }

  const editorOverride = jsonEditor
    ? overrides.find(
        (setting) =>
          setting.key === jsonEditor.setting.key &&
          (setting.profile_id || UNKNOWN_PROFILE_ID) ===
            (jsonEditor.setting.profile_id || UNKNOWN_PROFILE_ID),
      )
    : undefined;

  const kind = classifyPlatform(data.device_platform);
  // Counted from the canonical rows rather than the endpoint's override_count,
  // which is computed over the legacy table and would disagree with the rows
  // rendered below.
  const totalOverrides = overrides.length;
  const forceAllSettings = totalOverrides === 0;
  const effectiveShowAllSettings = forceAllSettings || showAllSettings;
  const lastUpdate = overrides
    .map((setting) => setting.updated_at)
    .filter(Boolean)
    .sort()
    .pop();

  return (
    <div className="flex h-full flex-col">
      <ConfirmDialog
        open={settingToReset !== null}
        onOpenChange={(open) => {
          if (!open) setSettingToReset(null);
        }}
        title={t("web.admin.devices.resetSetting.title")}
        description={t("web.admin.devices.resetSetting.description")}
        confirmLabel={t("web.admin.devices.resetSetting.confirm")}
        variant="destructive"
        onConfirm={() => {
          if (settingToReset && supportsSetting(settingToReset.key)) {
            deleteSetting.mutate(settingTarget(settingToReset));
          }
          setSettingToReset(null);
        }}
      />

      <ConfirmDialog
        open={profileToReset !== null}
        onOpenChange={(open) => {
          if (!open) setProfileToReset(null);
        }}
        title={
          profileToReset
            ? t("web.admin.devices.resetProfile.title", { name: profileToReset.name })
            : t("web.admin.devices.resetProfile.titleFallback")
        }
        description={t("web.admin.devices.resetProfile.description")}
        confirmLabel={t("web.admin.devices.resetProfile.confirm")}
        variant="destructive"
        onConfirm={() => {
          if (profileToReset) {
            deleteProfileOverrides.mutate({
              userId: data.user_id,
              profileId: profileToReset.id,
              deviceId: data.device_id,
              // There is no bulk canonical reset route; the mutation issues one
              // delete per key, so it needs the keys that actually exist.
              keys: overrides
                .filter(
                  (setting) =>
                    (setting.profile_id || UNKNOWN_PROFILE_ID) === profileToReset.id &&
                    supportsSetting(setting.key),
                )
                .map((setting) => setting.key),
            });
          }
          setProfileToReset(null);
        }}
      />

      {jsonEditor?.setting.key === SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE &&
        supportsSetting(jsonEditor.setting.key) && (
          <AdminSubtitleAppearanceDialog
            setting={editorOverride ?? jsonEditor.setting}
            isOverride={editorOverride !== undefined}
            onClose={closeJsonEditor}
            onSave={savePanelSetting}
            onReset={resetPanelSetting}
            inherited={subtitleAppearanceInherited(jsonEditor.setting, storedSettings)}
          />
        )}

      {jsonEditor?.setting.key === SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS &&
        supportsSetting(jsonEditor.setting.key) && (
          <AdminSubtitleBrightnessDialog
            setting={editorOverride ?? jsonEditor.setting}
            isOverride={editorOverride !== undefined}
            onClose={closeJsonEditor}
            onSave={savePanelSetting}
            onReset={resetPanelSetting}
          />
        )}

      <Dialog
        open={
          jsonEditor !== null &&
          supportsSetting(jsonEditor.setting.key) &&
          jsonEditor.setting.key !== SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE &&
          jsonEditor.setting.key !== SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS
        }
        onOpenChange={(open) => {
          if (!open) closeJsonEditor();
        }}
      >
        <DialogContent className="sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle className="font-mono text-sm">
              {jsonEditor?.setting.key ?? t("web.admin.devices.jsonEditor.titleFallback")}
            </DialogTitle>
          </DialogHeader>
          <div className="space-y-3">
            <p className="text-muted-foreground text-[0.78125rem]">
              {t("web.admin.devices.jsonEditor.help")}
            </p>
            <textarea
              spellCheck={false}
              className="border-input bg-background focus:border-foreground/40 min-h-[260px] w-full rounded-md border px-3 py-2 font-mono text-[0.8125rem] leading-relaxed transition-colors outline-none"
              value={jsonValue}
              onChange={(event) => setJsonValue(event.target.value)}
            />
            <div className="flex justify-end gap-2">
              <Button variant="outline" size="sm" onClick={closeJsonEditor}>
                {t("common.cancel")}
              </Button>
              <Button
                size="sm"
                onClick={() => {
                  if (!jsonEditor || !supportsSetting(jsonEditor.setting.key)) return;
                  updateSetting.mutate(
                    { ...settingTarget(jsonEditor.setting), value: jsonValue },
                    {
                      onSuccess: () => closeJsonEditor(),
                    },
                  );
                }}
              >
                {t("web.admin.devices.jsonEditor.save")}
              </Button>
            </div>
          </div>
        </DialogContent>
      </Dialog>

      <header className="border-border/60 flex flex-wrap items-start justify-between gap-4 border-b px-5 py-4 sm:px-6">
        <div className="flex min-w-0 items-start gap-3">
          <PlatformTile kind={kind} size="lg" />
          <div className="min-w-0 space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-foreground text-lg leading-tight font-semibold sm:text-xl">
                {data.device_name || t("web.admin.devices.unnamedDevice")}
              </h2>
              {isAnomaly && (
                <span className="text-destructive-label border-destructive/30 bg-destructive/10 inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[0.65625rem] tracking-[0.04em] uppercase">
                  <AlertTriangle className="h-3 w-3" />
                  {t("web.admin.devices.detail.anomalyBadge")}
                </span>
              )}
            </div>
            <SeparatedRow
              separatorClassName="text-muted-foreground/40"
              className="text-muted-foreground text-[0.75rem]"
            >
              <span className="text-foreground/80 font-mono">{data.device_id}</span>
              <span>{platformLabel(data.device_platform)}</span>
              <Link
                to={`/admin/users/${data.user_id}`}
                className="text-foreground/85 hover:text-foreground inline-flex items-center gap-0.5 font-medium transition-colors"
              >
                {data.username}
                <ArrowUpRight className="h-3 w-3" />
              </Link>
              <span>
                {t("web.admin.devices.detail.updated", {
                  time: formatRelative(data.last_updated),
                })}
              </span>
            </SeparatedRow>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <SettingsScopeControl
            showAllSettings={effectiveShowAllSettings}
            totalSettings={
              deviceSettingKeysForPlatform(
                data.device_platform,
                manifestRevision,
                overrides.map((setting) => setting.key),
              ).length
            }
            overrideCount={totalOverrides}
            disabled={profileTabs.length === 0}
            lockToAllSettings={forceAllSettings}
            onChange={setShowAllSettings}
          />
          <Button variant="outline" size="sm" asChild>
            <Link to={`/admin/users/${data.user_id}`}>
              {t("web.admin.devices.detail.openUser")}
              <ArrowUpRight className="h-3 w-3" />
            </Link>
          </Button>
        </div>
      </header>

      <DeviceConnections device={data} />

      {/* instrument readout */}
      <div className="border-border/60 grid grid-cols-2 gap-x-6 gap-y-3 border-b px-5 py-4 sm:grid-cols-4 sm:px-6">
        <ReadoutCell
          label={t("web.admin.devices.readout.overrides")}
          value={numberText(totalOverrides)}
          sub={t("web.admin.devices.readout.acrossProfiles", {
            count: profileTabs.length,
            count_text: profileTabs.length,
          })}
          tone="primary"
        />
        <ReadoutCell
          label={t("web.admin.devices.readout.profilesTouched")}
          value={joinList(profileTabs.slice(0, 2).map((p) => p.profileName)) || "—"}
          sub={
            profileTabs.length > 2
              ? t("web.admin.devices.readout.moreProfiles", {
                  count: profileTabs.length - 2,
                })
              : profileTabs.map((p) => numberText(p.settings.length)).join(" / ")
          }
        />
        <ReadoutCell
          label={t("web.admin.devices.readout.status")}
          value={
            isAnomaly
              ? t("web.admin.devices.readout.statusAnomaly")
              : t("web.admin.devices.readout.statusNormal")
          }
          sub={
            anomaly
              ? anomaly.summary
              : t("web.admin.devices.readout.aligned", {
                  platform: platformKindLabel(kind).toLowerCase(),
                })
          }
          subTitle={anomaly?.detail}
          tone={isAnomaly ? "destructive" : undefined}
        />
        <ReadoutCell
          label={t("web.admin.devices.readout.lastUpdate")}
          value={formatRelative(lastUpdate || data.last_updated)}
          sub={lastUpdate ? formatDate(lastUpdate) : "—"}
        />
      </div>

      {/*
        flex-1 + min-h-0 lets the tabs component own its own scroll region.
        DeviceProfileTabs pins the tab strip + profile metadata bar at the
        top and scrolls only the override rows below — so the scrollbar
        appears next to the rows, not next to the profiles strip.
      */}
      <div className="flex min-h-0 flex-1 flex-col">
        {profileTabs.length === 0 ? (
          <div className="px-5 py-5 sm:px-6">
            <div className="border-border/60 rounded-md border border-dashed px-6 py-12 text-center">
              <p className="text-foreground text-sm font-medium">
                {t("web.admin.devices.detail.noProfilesTitle")}
              </p>
              <p className="text-muted-foreground mx-auto mt-1 max-w-sm text-xs leading-relaxed">
                {t("web.admin.devices.detail.noProfilesBody")}
              </p>
            </div>
          </div>
        ) : (
          <DeviceProfileTabs
            key={initialProfileId ?? "default"}
            profiles={profileTabs}
            initialProfileId={initialProfileId}
            showAllSettings={effectiveShowAllSettings}
            manifestRevision={manifestRevision}
            storedSettings={storedSettings}
            device={{
              userId: data.user_id,
              deviceId: data.device_id,
              deviceName: data.device_name,
              devicePlatform: data.device_platform,
            }}
            deviceStaleDays={anomaly?.staleDays ?? null}
            onResetProfile={(profileId, profileName) =>
              setProfileToReset({ id: profileId, name: profileName })
            }
            onEditJson={(setting) => {
              if (!supportsSetting(setting.key)) return;
              setJsonEditor({ setting });
              setJsonValue(setting.value);
            }}
            onResetSetting={(setting) => setSettingToReset(setting)}
            onChangeSetting={(setting, value) => {
              if (supportsSetting(setting.key)) {
                updateSetting.mutate({ ...settingTarget(setting), value });
              }
            }}
            updatePending={updateSetting.isPending}
            resetPending={deleteProfileOverrides.isPending}
          />
        )}
      </div>
    </div>
  );
}

function ReadoutCell({
  label,
  value,
  sub,
  /**
   * Optional override for the sub-line tooltip. When omitted, the sub text
   * is used as the title — fine for short subs, but inadequate when the
   * sub is a one-line summary that has a longer detail explanation behind
   * it (e.g., the Status cell on an anomaly).
   */
  subTitle,
  tone,
}: {
  label: string;
  value: string;
  sub?: string;
  subTitle?: string;
  tone?: "primary" | "destructive";
}) {
  return (
    <div className="min-w-0">
      <div className="text-muted-foreground text-[0.625rem] font-semibold tracking-[0.12em] uppercase">
        {label}
      </div>
      <div
        className={cn(
          "mt-1 truncate font-mono text-[0.875rem]",
          tone === "primary"
            ? "text-foreground"
            : tone === "destructive"
              ? "text-destructive"
              : "text-foreground/90",
        )}
        title={value}
      >
        {value}
      </div>
      {sub && (
        <div
          className="text-muted-foreground mt-0.5 truncate text-[0.6875rem]"
          title={subTitle ?? sub}
        >
          {sub}
        </div>
      )}
    </div>
  );
}

/**
 * What the device resolves subtitle appearance to without its override, as
 * the settings list shows for a row the device doesn't override: the
 * profile's stored value, else the app default.
 */
function subtitleAppearanceInherited(
  setting: AdminDeviceSetting,
  storedSettings: readonly AdminUserSettingEntry[] = [],
): string {
  const profileAllEntries = storedSettings.filter(
    (entry) => entry.profile_id === setting.profile_id,
  );
  const profileEntries = profileAllEntries.filter((entry) => entry.scope === "profile");
  return deviceInheritedValue(
    SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE,
    setting.profile_name ?? "",
    profileEntries,
    profileAllEntries,
  ).raw;
}
