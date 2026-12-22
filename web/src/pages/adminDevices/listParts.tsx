import type { ReactNode } from "react";
import { ChevronDown, ChevronUp } from "lucide-react";
import type { SortDir } from "@/components/admin/libraries/diagnosticsListState";
import { useT } from "@/i18n";
import { formatDecimal } from "@/lib/numberFormat";
import { cn } from "@/lib/utils";
import { SORT_FIELDS, type DeviceListFilters, type DeviceSortField } from "./deviceListParams";

/** Columns from `md` up; below it a row stacks its cells into two lines. */
const COLUMNS =
  "md:grid-cols-[minmax(0,2fr)_minmax(0,1.5fr)_minmax(6rem,0.6fr)_minmax(8rem,0.8fr)] md:gap-x-4";

/** Not translated: a separator glyph. */
export const SEPARATOR = " · ";

/**
 * The frame of either list. Users and their devices share its columns, so a
 * device under its user lines up with the totals above it.
 */
export function ListTable({
  filters,
  busy,
  onSort,
  children,
}: {
  filters: DeviceListFilters;
  busy: boolean;
  onSort: (field: DeviceSortField) => void;
  children: ReactNode;
}) {
  const t = useT();
  return (
    <div
      role="table"
      aria-label={t("web.admin.devices.title")}
      aria-busy={busy}
      className={cn(
        "surface-panel overflow-clip rounded-2xl border-0 transition-opacity",
        busy && "opacity-60",
      )}
    >
      <div role="rowgroup" className="hidden md:block">
        <div
          role="row"
          className={cn("border-border/60 grid border-b px-4 py-2.5 text-xs", COLUMNS)}
        >
          {SORT_FIELDS[filters.view].map(({ value, label }) => (
            <SortHeading
              key={value}
              direction={value === filters.sortField ? filters.sortDir : undefined}
              onSort={() => onSort(value)}
            >
              {t(label)}
            </SortHeading>
          ))}
        </div>
      </div>
      {/* In the list of users each user is a row group of its own. */}
      <div
        role={filters.view === "devices" ? "rowgroup" : undefined}
        className="divide-border/60 divide-y"
      >
        {children}
      </div>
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

/**
 * A row of either list. Rows off screen are not laid out (content-visibility),
 * so a list scrolled through thousands of rows stays quick. The height reserved
 * for one is a row's without its padding, so the list is as tall on the way
 * Back as it was.
 */
export function ListRow({ className, children }: { className?: string; children: ReactNode }) {
  return (
    <div
      role="row"
      className={cn(
        "hover:bg-accent/40 focus-within:bg-accent/40 relative grid min-h-15 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 px-4 py-2.5 [contain-intrinsic-block-size:auto_2.25rem] [content-visibility:auto]",
        COLUMNS,
        className,
      )}
    >
      {children}
    </div>
  );
}

/** Stretches a row's link or button over the whole row. */
export const ROW_TARGET =
  "focus-visible:after:ring-ring/50 outline-none after:absolute after:inset-0 focus-visible:after:ring-[3px] focus-visible:after:ring-inset";

export function OverridesCell({ count }: { count: number }) {
  const t = useT();
  return (
    <div
      role="cell"
      className={cn(
        "text-end text-xs tabular-nums max-md:order-last md:text-start md:text-sm",
        count > 0 ? "text-foreground" : "text-muted-foreground",
      )}
    >
      <span className="hidden md:inline">{formatDecimal(count, 0)}</span>
      {count > 0 ? (
        <span className="md:hidden">
          {t("web.admin.devices.row.overrides", { count, count_text: count })}
        </span>
      ) : null}
    </div>
  );
}

export function LastActiveCell({ children }: { children: string }) {
  return (
    <div
      role="cell"
      className="text-muted-foreground text-end text-xs whitespace-nowrap md:text-start md:text-sm"
    >
      {children}
    </div>
  );
}
