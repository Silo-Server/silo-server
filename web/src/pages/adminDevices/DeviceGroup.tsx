import { useMemo, useRef, useState, type ReactNode } from "react";
import { Link } from "react-router";
import { AlertTriangle, ArrowUpRight, ChevronRight } from "lucide-react";
import {
  classifyPlatform,
  formatRelative,
  PlatformTile,
  platformLabel,
} from "@/components/admin/deviceOverrides";
import { formatAppVersion } from "@/lib/appVersion";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminUserDevices } from "@/hooks/queries/admin/userActivity";
import type { AdminDeviceAccount } from "@/api/v2/adminDevices";
import { cn } from "@/lib/utils";
import { numberText, useT } from "@/i18n";
import {
  accountDevices,
  accountGroup,
  bucketRecency,
  detectAnomalies,
  deviceKey,
  type DeviceAnomalyReason,
  type DeviceGroupData,
  type ListedDevice,
} from "./fleet";
import type { PlatformKind } from "@/components/admin/deviceOverrides";

/** The device whose detail is open. */
interface CurrentDevice {
  currentUserId: number;
  currentDeviceId: string;
  currentProfileId: string | null;
}

/** A group whose devices are loaded. */
export function DeviceGroup({
  group,
  anomalies,
  forceOpen,
  ...current
}: {
  group: DeviceGroupData;
  anomalies: Map<string, DeviceAnomalyReason>;
  forceOpen: boolean;
} & CurrentDevice) {
  return (
    <GroupSection
      group={group}
      anomalyCount={
        group.devices.filter((d) => anomalies.has(deviceKey(d.user_id, d.device_id))).length
      }
      containsActive={group.devices.some(
        (d) => d.user_id === current.currentUserId && d.device_id === current.currentDeviceId,
      )}
      forceOpen={forceOpen}
    >
      <DeviceRows devices={group.devices} anomalies={anomalies} {...current} />
    </GroupSection>
  );
}

/** A user whose devices load when the group opens. */
export function AccountDeviceGroup({
  account,
  medians,
  forceOpen,
  ...current
}: {
  account: AdminDeviceAccount;
  medians: Map<PlatformKind, number>;
  forceOpen: boolean;
} & CurrentDevice) {
  const t = useT();
  return (
    <GroupSection
      group={accountGroup(account, t)}
      anomalyCount={account.flagged_count}
      containsActive={account.user_id === current.currentUserId && current.currentDeviceId !== ""}
      forceOpen={forceOpen}
    >
      <AccountDeviceRows account={account} medians={medians} {...current} />
    </GroupSection>
  );
}

function AccountDeviceRows({
  account,
  medians,
  ...current
}: { account: AdminDeviceAccount; medians: Map<PlatformKind, number> } & CurrentDevice) {
  const t = useT();
  const { data, isError, refetch } = useAdminUserDevices(account.user_id);
  const devices = useMemo(() => accountDevices(data ?? [], account), [data, account]);
  const anomalies = useMemo(() => detectAnomalies(devices, t, medians), [devices, t, medians]);

  if (data) return <DeviceRows devices={devices} anomalies={anomalies} {...current} />;
  if (isError) {
    return (
      <div className="flex items-center justify-between gap-2 px-2 py-1.5">
        <p role="alert" className="text-muted-foreground text-[0.78125rem]">
          {t("web.admin.users.detail.activity.devices.failed")}
        </p>
        <Button variant="outline" size="sm" onClick={() => void refetch()}>
          {t("common.retry")}
        </Button>
      </div>
    );
  }
  return Array.from({ length: Math.min(account.device_count, 5) }).map((_, i) => (
    <Skeleton key={i} className="my-0.5 h-11 w-full rounded-md" />
  ));
}

function DeviceRows({
  devices,
  anomalies,
  currentUserId,
  currentDeviceId,
  currentProfileId,
}: {
  devices: ListedDevice[];
  anomalies: Map<string, DeviceAnomalyReason>;
} & CurrentDevice) {
  return (
    <ul className="space-y-0.5">
      {devices.map((device) => (
        <li key={`${device.user_id}:${device.device_id}`}>
          <DeviceRow
            device={device}
            isAnomaly={anomalies.has(deviceKey(device.user_id, device.device_id))}
            active={device.user_id === currentUserId && device.device_id === currentDeviceId}
            activeProfileId={currentProfileId}
          />
        </li>
      ))}
    </ul>
  );
}

function GroupSection({
  group,
  anomalyCount,
  containsActive,
  forceOpen,
  children,
}: {
  group: DeviceGroupData;
  anomalyCount: number;
  containsActive: boolean;
  forceOpen: boolean;
  /** The devices; rendered, and so loaded, only while the group is open. */
  children: ReactNode;
}) {
  const t = useT();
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
          {anomalyCount > 0 && (
            <span className="text-destructive-label bg-destructive/10 inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[0.625rem] tracking-[0.04em]">
              <AlertTriangle className="h-2.5 w-2.5" />
              {anomalyCount}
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
        <div id={`device-group-${group.key}`} className="px-1.5 pb-1.5">
          {children}
        </div>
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
  device: ListedDevice;
  isAnomaly: boolean;
  active: boolean;
  activeProfileId: string | null;
}) {
  const t = useT();
  const appVersion = formatAppVersion(device.client_version, device.client_build);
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
          {appVersion ? (
            <>
              <span className="text-muted-foreground/40">{t("web.admin.devices.separator")}</span>
              <bdi className="tabular-nums">{appVersion}</bdi>
            </>
          ) : null}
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
