import { useEffect, useState, type ReactNode } from "react";
import { Search, X } from "lucide-react";
import type { AdminDeviceListSummary } from "@/api/v2/adminDevices";
import { PlatformIcon } from "@/components/admin/deviceOverrides";
import { platformKindLabel } from "@/components/admin/devicePlatformLabels";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import { formatDecimal } from "@/lib/numberFormat";
import { cn } from "@/lib/utils";
import { DEVICE_KINDS, INACTIVE_DAYS, type DeviceListFilters } from "./deviceListParams";

const SEARCH_DEBOUNCE_MS = 300;
/** The overrides menu's threshold for a heavily customized device. */
const MANY_OVERRIDES = 6;

export function DeviceListToolbar({
  filters,
  kindCounts,
  onChange,
}: {
  filters: DeviceListFilters;
  /** Devices of each kind the other filters select; absent until the list loads. */
  kindCounts: AdminDeviceListSummary["platform_kinds"] | undefined;
  onChange: (change: Partial<DeviceListFilters>) => void;
}) {
  const t = useT();
  const kinds = DEVICE_KINDS.filter(
    (kind) => kind !== "unknown" || filters.kinds.includes(kind) || (kindCounts?.unknown ?? 0) > 0,
  );
  const total = kindCounts && DEVICE_KINDS.reduce((sum, kind) => sum + kindCounts[kind], 0);
  return (
    <div className="space-y-3">
      <div className="flex flex-col gap-2 md:flex-row">
        <DeviceSearch value={filters.search} onSearch={(search) => onChange({ search })} />
        <div className="grid grid-cols-2 gap-2 md:contents">
          <FilterSelect
            label={t("web.admin.devices.column.lastActive")}
            value={filters.activity}
            options={[
              { value: "any", label: t("web.admin.devices.filters.activityAny") },
              { value: "1", label: t("web.admin.devices.filters.activityDay") },
              ...(["7", "30"] as const).map((value) => ({
                value,
                label: t("web.admin.devices.filters.activityDays", {
                  days: Number(value),
                  days_text: value,
                }),
              })),
              {
                value: "inactive",
                label: t("web.admin.devices.filters.inactiveDays", {
                  days: INACTIVE_DAYS,
                  days_text: INACTIVE_DAYS,
                }),
              },
            ]}
            onChange={(activity) => onChange({ activity })}
          />
          <FilterSelect
            label={t("web.admin.devices.column.overrides")}
            value={String(filters.minOverrides)}
            options={[
              { value: "0", label: t("web.admin.devices.filters.overridesAny") },
              // A shared link can carry a threshold the menu doesn't offer.
              ...[...new Set([1, MANY_OVERRIDES, filters.minOverrides])]
                .filter((count) => count > 0)
                .sort((a, b) => a - b)
                .map((count) => ({
                  value: String(count),
                  label: t("web.admin.devices.filters.overridesAtLeast", { count }),
                })),
            ]}
            onChange={(value) => onChange({ minOverrides: Number(value) })}
          />
        </div>
      </div>
      <div
        role="group"
        aria-label={t("web.admin.devices.filters.kindLabel")}
        className="flex flex-wrap gap-2"
      >
        <KindButton
          label={t("web.admin.devices.filters.allKinds")}
          count={total}
          pressed={filters.kinds.length === 0}
          onClick={() => onChange({ kinds: [] })}
        />
        {kinds.map((kind) => {
          const pressed = filters.kinds.includes(kind);
          return (
            <KindButton
              key={kind}
              icon={<PlatformIcon kind={kind} />}
              label={platformKindLabel(kind)}
              count={kindCounts?.[kind]}
              pressed={pressed}
              onClick={() =>
                onChange({
                  kinds: pressed
                    ? filters.kinds.filter((other) => other !== kind)
                    : [...filters.kinds, kind],
                })
              }
            />
          );
        })}
      </div>
    </div>
  );
}

/** A menu that shows what it filters by before the chosen option. */
function FilterSelect<T extends string>({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: T;
  options: { value: T; label: string }[];
  onChange: (value: T) => void;
}) {
  return (
    <Select
      value={value}
      onValueChange={(next) => {
        const option = options.find((entry) => entry.value === next);
        if (option) onChange(option.value);
      }}
    >
      <SelectTrigger
        aria-label={label}
        className="w-full min-w-0 max-md:h-auto! md:w-auto md:max-w-xs md:min-w-48"
      >
        {/* On a phone the label sits above the option, which would not fit beside it. */}
        <span className="flex min-w-0 flex-col items-start md:flex-row md:gap-1.5">
          <span className="text-muted-foreground max-w-full truncate max-md:text-xs md:shrink-0">
            {label}
          </span>
          <span className="max-w-full truncate">
            <SelectValue />
          </span>
        </span>
      </SelectTrigger>
      <SelectContent>
        {options.map((option) => (
          <SelectItem key={option.value} value={option.value} className="max-lg:min-h-11">
            {option.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

function KindButton({
  icon,
  label,
  count,
  pressed,
  onClick,
}: {
  /** The icon a user's row counts this kind with. */
  icon?: ReactNode;
  label: string;
  count: number | undefined;
  pressed: boolean;
  onClick: () => void;
}) {
  return (
    <Button
      variant="outline"
      size="sm"
      aria-pressed={pressed}
      onClick={onClick}
      className={cn(
        "rounded-full",
        pressed
          ? "border-foreground bg-surface-hover text-foreground forced-colors:underline"
          : "text-muted-foreground",
      )}
    >
      {icon}
      {label}
      {count === undefined ? null : (
        <span className="text-xs tabular-nums">{formatDecimal(count, 0)}</span>
      )}
    </Button>
  );
}

/** The search field. It shows what is typed at once and searches when typing pauses. */
function DeviceSearch({ value, onSearch }: { value: string; onSearch: (value: string) => void }) {
  const t = useT();
  const [draft, setDraft] = useState<string | null>(null);
  // The URL can take a moment to follow a search, so what was typed stays until
  // it does, and through anything typed in between.
  if (draft !== null && draft === value) setDraft(null);
  const text = draft ?? value;

  useEffect(() => {
    if (draft === null) return;
    const timer = setTimeout(() => onSearch(draft), SEARCH_DEBOUNCE_MS);
    return () => clearTimeout(timer);
  }, [draft, onSearch]);

  return (
    <div className="relative min-w-0 md:flex-1">
      <Search
        aria-hidden="true"
        className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2"
      />
      <Input
        aria-label={t("web.admin.devices.search.placeholder")}
        placeholder={t("web.admin.devices.search.placeholder")}
        value={text}
        maxLength={200}
        onChange={(event) => setDraft(event.target.value)}
        // 16px below sm so focusing it does not zoom the page on iOS.
        className="ps-9 pe-10 text-ellipsis max-sm:text-base"
      />
      {text ? (
        <button
          type="button"
          aria-label={t("web.admin.devices.search.clear")}
          onClick={() => {
            setDraft(null);
            onSearch("");
          }}
          className="text-muted-foreground hover:text-foreground absolute end-0 top-1/2 flex size-9 -translate-y-1/2 items-center justify-center max-lg:size-11"
        >
          <X aria-hidden="true" className="size-4" />
        </button>
      ) : null}
    </div>
  );
}
