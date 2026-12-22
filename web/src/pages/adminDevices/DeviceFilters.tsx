import { Children, isValidElement, useMemo, type ReactNode } from "react";
import { Activity, AlertTriangle, Clock, Sparkles, Subtitles } from "lucide-react";
import type { AdminDeviceSummary } from "@/api/types";
import { platformKindLabel, type PlatformKind } from "@/components/admin/deviceOverrides";
import { cn } from "@/lib/utils";
import { numberText, useT } from "@/i18n";
import {
  PLATFORM_ORDER,
  OVERRIDE_RANGES,
  RECENCY_BUCKETS,
  RECENCY_FILTER_LABELS,
  type GroupBy,
  type OverrideRange,
  type RecencyBucket,
  type SavedView,
} from "./fleet";

export function FleetPulse({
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

export function DeviceScopeControl({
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

export function SettingsScopeControl({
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
export function SeparatedRow({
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

export function FilterRail({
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
