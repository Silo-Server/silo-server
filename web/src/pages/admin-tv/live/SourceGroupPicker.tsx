import { Check, ChevronDown } from "lucide-react";
import { useId, useState } from "react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import type { useAdminTvGroupPage } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { ChannelListPager } from "../ChannelListPager";

/**
 * The source's group the list is narrowed to. A source can have thousands of
 * groups, so the server searches and pages them; both are in the menu, and
 * the page shows one control.
 */
export function SourceGroupPicker<Cursor>({
  value,
  onChange,
  groups,
  browse,
  nextCursor,
  loading,
  searchable,
}: {
  /** The group's name in the source; null for every group. */
  value: string | null;
  onChange: (group: string | null) => void;
  /** The page of groups read. */
  groups: readonly string[];
  browse: ReturnType<typeof useAdminTvGroupPage<Cursor>>;
  nextCursor?: Cursor;
  loading: boolean;
  /** There are more groups than one page: they can be searched. */
  searchable: boolean;
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const listId = useId();
  const all = t("web.admin.tv.live.channels.allGroups");
  const option = (group: string | null, label: string) => (
    <button
      key={group ?? "\u0000all"}
      type="button"
      role="option"
      aria-selected={value === group}
      className={cn(
        "hover:bg-accent focus-visible:bg-accent flex w-full items-center gap-2 rounded-lg px-2 py-1.5 text-start text-sm outline-none",
        value === group && "font-medium",
      )}
      onClick={() => {
        onChange(group);
        setOpen(false);
      }}
    >
      <Check className={cn("size-4 shrink-0", value !== group && "opacity-0")} aria-hidden="true" />
      <span dir="auto" className="min-w-0 truncate" title={label}>
        {label}
      </span>
    </button>
  );
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button
          type="button"
          variant="outline"
          role="combobox"
          aria-expanded={open}
          aria-controls={listId}
          aria-label={t("web.admin.tv.live.channels.group")}
          className="border-input bg-background w-44 max-w-full justify-between font-normal sm:w-56"
        >
          <span dir="auto" className="min-w-0 truncate" title={value ?? undefined}>
            {value ?? all}
          </span>
          <ChevronDown className="size-4 opacity-50" aria-hidden="true" />
        </Button>
      </PopoverTrigger>
      <PopoverContent
        align="end"
        aria-label={t("web.admin.tv.live.channels.group")}
        className={cn("w-80 max-w-[calc(100vw-2rem)] space-y-2 p-2", TOUCH_TARGETS)}
      >
        {searchable ? (
          <Input
            type="search"
            autoComplete="off"
            value={browse.typed}
            aria-label={t("web.admin.tv.live.field.followedGroupsFind")}
            placeholder={t("web.admin.tv.live.field.followedGroupsFind")}
            maxLength={200}
            onChange={(event) => browse.search(event.target.value)}
          />
        ) : null}
        <div
          id={listId}
          role="listbox"
          aria-label={t("web.admin.tv.live.channels.group")}
          aria-busy={loading}
          className={cn("max-h-72 overflow-y-auto overscroll-contain", loading && "opacity-60")}
        >
          {option(null, all)}
          {/* The one chosen, when it is on another page or outside the search. */}
          {value !== null && !groups.includes(value) ? option(value, value) : null}
          {groups.map((group) => option(group, group))}
        </div>
        {!loading && searchable && groups.length === 0 ? (
          <p role="status" className="text-muted-foreground px-2 text-sm">
            {t("web.admin.tv.live.field.followedGroupsNoMatch")}
          </p>
        ) : null}
        {browse.page > 1 || nextCursor ? (
          <ChannelListPager
            page={browse.page}
            label={t("web.admin.tv.live.channels.group")}
            settled={!loading}
            onPrevious={browse.previous}
            onNext={nextCursor && !browse.searching ? () => browse.next(nextCursor) : undefined}
          />
        ) : null}
      </PopoverContent>
    </Popover>
  );
}
