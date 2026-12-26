import {
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
} from "react";
import { defaultRangeExtractor, useVirtualizer, type Range } from "@tanstack/react-virtual";
import { Check, Search } from "lucide-react";

import type { TVGroup } from "@/api/v2/tv";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { matchingGroups, sameGroup } from "@/lib/tv/groups";
import { cn } from "@/lib/utils";

/** A row's height in px: one line, and a finger's reach. */
const ROW_PX = 44;

/** How the picker is drawn: on the app's page, or over the picture in the player. */
const TONES = {
  page: {
    box: "border-border bg-surface focus-within:border-ring",
    faint: "text-muted-foreground",
    option: "hover:bg-accent",
    active: "bg-accent ring-1 ring-inset ring-ring",
    chosen: "text-foreground font-semibold",
  },
  hud: {
    box: "border-[var(--hud-hairline)] bg-[var(--hud-hover)] focus-within:border-[var(--hud-paper)]",
    faint: "text-[var(--hud-ash)]",
    option: "hover:bg-[var(--hud-hover)]",
    active: "bg-[var(--hud-hover)]",
    chosen: "text-[var(--hud-paper)] font-semibold",
  },
} as const;

/** A collection the picker lists before the groups: the administrator's own set of channels. */
export interface PickerCollection {
  id: string;
  name: string;
  /** How many of the viewer's channels it holds. */
  count: number;
}

interface GroupPickerProps {
  /** Every group of the profile's lineup, in the server's order. */
  groups: readonly TVGroup[];
  /** The group chosen now; null for every group. */
  value: string | null;
  /** A group was picked, by the name the server lists it under; null is "All groups". */
  onChoose: (group: string | null) => void;
  /**
   * The collections offered to the profile, listed first, under a heading of
   * their own, before the groups under theirs. Given, the picker is the one
   * control for both: its first entry is every channel, and a pick is a
   * collection or a group, never the two.
   */
  collections?: {
    items: readonly PickerCollection[];
    /** The collection chosen now, if any; it is marked rather than a group. */
    value: string | null;
    onChoose: (id: string) => void;
  };
  tone?: keyof typeof TONES;
  className?: string;
}

/** A row of the list: the first entry, a heading, a collection or a group. */
type Row =
  | { kind: "all" }
  | { kind: "heading"; label: string }
  | { kind: "collection"; collection: PickerCollection }
  | { kind: "group"; group: TVGroup };

function rowKey(row: Row): string {
  switch (row.kind) {
    case "all":
      return "all";
    case "heading":
      return `heading:${row.label}`;
    case "collection":
      return `collection:${row.collection.id}`;
    case "group":
      return `group:${row.group.name}`;
  }
}

/** An option's name and the count beside it; the first entry has no count. */
function optionFacts(row: Exclude<Row, { kind: "heading" }>, allName: string) {
  switch (row.kind) {
    case "all":
      return { name: allName, count: null };
    case "collection":
      return { name: row.collection.name, count: row.collection.count };
    case "group":
      return { name: row.group.name, count: row.group.channel_count };
  }
}

/**
 * The lineup's groups to pick one from: a source's own names for sets of
 * its channels, each with how many of the viewer's channels it holds. A
 * lineup can have thousands, so only the rows in view are drawn, and typing
 * narrows them. The first entry, "All groups", clears the choice.
 *
 * With collections, they come first, and the first entry is every channel.
 *
 * It is a combobox: focus stays in the box, the arrows, Page Up and Down,
 * Home and End move through the list, and Enter picks. The one in use is
 * marked, and in view when the picker opens. Headings are passed over.
 */
export function GroupPicker({
  groups,
  value,
  onChoose,
  collections,
  tone = "page",
  className,
}: GroupPickerProps) {
  const t = useT();
  const look = TONES[tone];
  const listId = useId();
  const [typed, setTyped] = useState("");
  const both = collections !== undefined;
  // With no group in the lineup, or none offered, the words are of collections alone.
  const words = !both
    ? ({
        find: "web.tv.groups.find",
        title: "web.tv.groups.title",
        none: "web.tv.groups.none",
      } as const)
    : groups.length > 0
      ? ({
          find: "web.tv.picker.find",
          title: "web.tv.picker.title",
          none: "web.tv.picker.none",
        } as const)
      : ({
          find: "web.tv.picker.findCollection",
          title: "web.tv.picker.collections",
          none: "web.tv.picker.noCollection",
        } as const);
  // The first entry, then the collections and the groups the typing leaves;
  // each kind under its heading when both are listed.
  const rows = useMemo<Row[]>(() => {
    const foundCollections = collections ? matchingGroups(collections.items, typed) : [];
    const foundGroups = matchingGroups(groups, typed);
    const headed = foundCollections.length > 0 && foundGroups.length > 0;
    return [
      { kind: "all" },
      ...(headed ? [{ kind: "heading", label: t("web.tv.picker.collections") } as const] : []),
      ...foundCollections.map((collection) => ({ kind: "collection", collection }) as const),
      ...(headed ? [{ kind: "heading", label: t("web.tv.groups.title") } as const] : []),
      ...foundGroups.map((group) => ({ kind: "group", group }) as const),
    ];
  }, [collections, groups, typed, t]);
  // Each row's place among the options, from 1, which a screen reader counts; headings have none.
  const positions = useMemo(() => {
    let place = 0;
    return rows.map((row) => (row.kind === "heading" ? 0 : ++place));
  }, [rows]);
  const optionCount = positions.at(-1) ?? 0;
  const noMatch = optionCount === 1 && typed.trim() !== "";
  const chosenCollection = collections?.value ?? null;
  const chosenIndex = rows.findIndex((row) =>
    row.kind === "all"
      ? value === null && chosenCollection === null
      : row.kind === "collection"
        ? row.collection.id === chosenCollection
        : row.kind === "group" && chosenCollection === null && sameGroup(row.group.name, value),
  );
  const firstMatch = rows.findIndex((row, index) => index > 0 && row.kind !== "heading");
  /** The option nearest index, looking the way the arrows went first: headings cannot be pointed at. */
  const optionAt = (index: number, step: 1 | -1) => {
    const last = rows.length - 1;
    for (const direction of [step, -step]) {
      for (let at = Math.max(0, Math.min(last, index)); at >= 0 && at <= last; at += direction) {
        if (rows[at]?.kind !== "heading") return at;
      }
    }
    return 0;
  };
  // Where the arrows are: the one in use when the picker opens, the first match once typing starts.
  const [moved, setMoved] = useState<number | null>(null);
  const active = optionAt(
    moved ?? (typed.trim() ? Math.max(0, firstMatch) : Math.max(0, chosenIndex)),
    1,
  );
  const choose = (row: Row | undefined) => {
    if (row === undefined || row.kind === "heading") return;
    if (row.kind === "collection") collections?.onChoose(row.collection.id);
    else onChoose(row.kind === "group" ? row.group.name : null);
  };

  const scrollRef = useRef<HTMLDivElement>(null);
  const virtualizer = useVirtualizer({
    count: rows.length,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => ROW_PX,
    overscan: 8,
    // The row the arrows are on stays drawn, for the box to point at.
    rangeExtractor: useCallback(
      (range: Range) => {
        const indexes = defaultRangeExtractor(range);
        if (active < rows.length && !indexes.includes(active)) {
          indexes.push(active);
          indexes.sort((a, b) => a - b);
        }
        return indexes;
      },
      [active, rows.length],
    ),
  });
  // The one in use is in view when the picker opens; the arrows keep theirs in view.
  const opened = useRef(false);
  useEffect(() => {
    virtualizer.scrollToIndex(active, { align: opened.current ? "auto" : "center" });
    opened.current = true;
  }, [active, virtualizer]);

  const page = () =>
    Math.max(1, Math.floor((scrollRef.current?.clientHeight || 8 * ROW_PX) / ROW_PX) - 1);
  const onKeyDown = (event: KeyboardEvent<HTMLInputElement>) => {
    // Enter that confirms a candidate of an input method is not a pick.
    if (event.nativeEvent.isComposing || event.altKey || event.ctrlKey || event.metaKey) return;
    const last = rows.length - 1;
    const to = (index: number, step: 1 | -1) => setMoved(optionAt(index, step));
    if (event.key === "ArrowDown") to(active + 1, 1);
    else if (event.key === "ArrowUp") to(active - 1, -1);
    else if (event.key === "PageDown") to(active + page(), 1);
    else if (event.key === "PageUp") to(active - page(), -1);
    else if (event.key === "Home" && typed === "") to(0, 1);
    else if (event.key === "End" && typed === "") to(last, -1);
    else if (event.key === "Enter") {
      // Nothing has the name typed: Enter must not pick "All groups" for a slip of the hand.
      if (!noMatch) choose(rows[active]);
    } else return;
    event.preventDefault();
  };
  const optionId = (index: number) => `${listId}-${index}`;

  return (
    <div className={cn("flex min-h-0 flex-col gap-2", className)}>
      <div
        className={cn("flex h-10 shrink-0 items-center gap-2 rounded-full border px-3.5", look.box)}
      >
        <Search aria-hidden="true" className={cn("size-4 shrink-0", look.faint)} />
        <input
          type="search"
          role="combobox"
          aria-expanded="true"
          aria-controls={listId}
          aria-activedescendant={optionId(active)}
          aria-autocomplete="list"
          aria-label={t(words.find)}
          placeholder={t(words.find)}
          data-autofocus=""
          autoFocus
          value={typed}
          onChange={(event) => {
            setTyped(event.target.value);
            setMoved(null);
          }}
          onKeyDown={onKeyDown}
          className={cn(
            "min-w-0 flex-1 bg-transparent text-base outline-none md:text-sm [&::-webkit-search-cancel-button]:hidden",
            tone === "hud"
              ? "placeholder:text-[var(--hud-ash)]"
              : "placeholder:text-muted-foreground",
          )}
        />
      </div>
      <div
        ref={scrollRef}
        className={cn(
          "min-h-0 flex-1 overflow-y-auto overscroll-contain",
          tone === "page" &&
            "[scrollbar-color:var(--muted-foreground)_transparent] [scrollbar-width:thin]",
          tone === "page" &&
            virtualizer.range &&
            virtualizer.range.endIndex < rows.length - 1 &&
            "[mask-image:linear-gradient(to_bottom,black_calc(100%-1.5rem),transparent)]",
        )}
      >
        <div
          id={listId}
          role="listbox"
          aria-label={t(words.title)}
          className="relative"
          style={{ height: virtualizer.getTotalSize() }}
        >
          {virtualizer.getVirtualItems().map((item) => {
            const row = rows[item.index];
            if (row === undefined) return null;
            const place = { height: ROW_PX, transform: `translateY(${item.start}px)` };
            if (row.kind === "heading")
              return (
                <div
                  key={rowKey(row)}
                  role="presentation"
                  className={cn(
                    "absolute inset-x-0 top-0 flex items-end px-3 pb-1.5 text-xs font-semibold tracking-wide uppercase",
                    look.faint,
                  )}
                  style={place}
                >
                  {row.label}
                </div>
              );
            const chosen = item.index === chosenIndex;
            const { name, count } = optionFacts(
              row,
              t(both ? "web.tv.picker.all" : "web.tv.groups.all"),
            );
            return (
              <div
                key={rowKey(row)}
                id={optionId(item.index)}
                role="option"
                aria-selected={chosen}
                aria-setsize={optionCount}
                aria-posinset={positions[item.index]}
                data-active={item.index === active || undefined}
                // A press picks; focus stays in the box, where the keys are.
                onPointerDown={(event) => event.preventDefault()}
                onClick={() => choose(row)}
                className={cn(
                  "absolute inset-x-0 top-0 flex cursor-pointer items-center gap-2 rounded-lg px-3 text-sm",
                  look.option,
                  item.index === active && look.active,
                  chosen ? look.chosen : null,
                )}
                style={place}
              >
                <Check
                  aria-hidden="true"
                  className={cn("size-4 shrink-0", !chosen && "invisible")}
                />
                <span dir="auto" className="min-w-0 flex-1 truncate">
                  {name}
                </span>
                {count !== null ? (
                  <>
                    <span
                      aria-hidden="true"
                      className={cn("shrink-0 text-xs tabular-nums", look.faint)}
                    >
                      {formatCount(count)}
                    </span>
                    <span className="sr-only">{t("web.tv.guide.channelCount", { count })}</span>
                  </>
                ) : null}
              </div>
            );
          })}
        </div>
        {noMatch ? (
          <p role="status" className={cn("px-3 py-6 text-center text-sm", look.faint)}>
            {t(words.none)}
          </p>
        ) : null}
      </div>
    </div>
  );
}
