import { useMemo, useState } from "react";
import { useParams, useSearchParams } from "react-router";
import { Search, X } from "lucide-react";
import { useAdminDevices } from "@/hooks/queries/admin/users";
import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { classifyPlatform, type PlatformKind } from "@/components/admin/deviceOverrides";
import { SEARCH_SHORTCUT_LABEL } from "@/lib/keyboardShortcut";
import { formatAppVersion } from "@/lib/appVersion";
import { useT } from "@/i18n";
import { DeviceScopeControl, FilterRail, FleetPulse } from "./adminDevices/DeviceFilters";
import { DeviceGroup } from "./adminDevices/DeviceGroup";
import { DeviceDetailPanel } from "./adminDevices/DeviceDetailPanel";
import {
  ageInDays,
  bucketOverrideCount,
  bucketRecency,
  buildGroups,
  detectAnomalies,
  deviceKeyHints,
  type GroupBy,
  type OverrideRange,
  type RecencyBucket,
  type SavedView,
} from "./adminDevices/fleet";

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
          formatAppVersion(device.client_version, device.client_build),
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
