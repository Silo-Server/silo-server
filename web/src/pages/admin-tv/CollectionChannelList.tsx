import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { useEffect, useRef, useState } from "react";
import { DndContext, closestCenter, type DragEndEvent } from "@dnd-kit/core";
import { SortableContext, arrayMove, verticalListSortingStrategy } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { ArrowDown, ArrowUp, GripVertical, X } from "lucide-react";

import { Button } from "@/components/ui/button";
import type { AdminTvChannel } from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { useAdminTvChannelsById } from "@/hooks/queries/admin/tv";
import { useSortableAccessibility } from "@/hooks/useSortableAccessibility";
import { useGripDragSensors, useMotionSafeSortable } from "@/hooks/useSortableList";
import { useT } from "@/i18n";

import { ChannelListPager } from "./ChannelListPager";
import { NO_NUMBER } from "./tvText";

interface Row {
  id: string;
  name: string;
  number?: string;
  logo_url?: string;
  color?: AdminTvChannel["color"];
  missing: boolean;
}

function SortableRow({
  row,
  index,
  total,
  disabled,
  onMove,
  onRemove,
}: {
  row: Row;
  index: number;
  total: number;
  disabled: boolean;
  onMove: (from: number, to: number) => void;
  onRemove: () => void;
}) {
  const t = useT();
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } =
    useMotionSafeSortable({ id: row.id, disabled });
  return (
    <li
      ref={setNodeRef}
      style={{ transform: CSS.Translate.toString(transform), transition }}
      className={
        "bg-card border-border flex items-center gap-2 rounded-xl border px-2 py-1.5" +
        (isDragging ? " relative z-10 shadow-lg" : "")
      }
    >
      <button
        type="button"
        {...attributes}
        {...listeners}
        disabled={disabled}
        aria-label={t("web.admin.tv.collections.channels.drag", { name: row.name })}
        className="text-muted-foreground hover:bg-accent focus-visible:bg-accent focus-visible:ring-ring/60 cursor-grab touch-none rounded-md p-1.5 outline-none select-none focus-visible:ring-2 active:cursor-grabbing disabled:cursor-default disabled:opacity-50"
      >
        <GripVertical className="size-4" aria-hidden="true" />
      </button>
      {row.missing ? null : <ChannelBadge channel={row} size="sm" />}
      {/* The number goes under the name where they do not fit side by side. */}
      <span className="flex min-w-0 flex-1 flex-col-reverse sm:flex-row sm:items-center sm:gap-2">
        <span className="text-muted-foreground shrink-0 text-xs tabular-nums sm:w-10">
          {row.number ?? NO_NUMBER}
        </span>
        <span
          dir="auto"
          className={
            "min-w-0 truncate text-sm font-medium sm:flex-1" +
            (row.missing ? " text-destructive" : "")
          }
        >
          {row.missing ? t("web.admin.tv.collections.channels.missing", { id: row.id }) : row.name}
        </span>
      </span>
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        disabled={disabled || index === 0}
        data-move="up"
        aria-label={t("web.admin.tv.collections.channels.moveUp", { name: row.name })}
        onClick={() => onMove(index, index - 1)}
      >
        <ArrowUp aria-hidden="true" />
      </Button>
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        disabled={disabled || index === total - 1}
        data-move="down"
        aria-label={t("web.admin.tv.collections.channels.moveDown", { name: row.name })}
        onClick={() => onMove(index, index + 1)}
      >
        <ArrowDown aria-hidden="true" />
      </Button>
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        disabled={disabled}
        aria-label={t("web.admin.tv.collections.channels.remove", { name: row.name })}
        onClick={onRemove}
      >
        <X aria-hidden="true" />
      </Button>
    </li>
  );
}

/** Channels of the list shown at a time: one read of their rows, by id. */
export const COLLECTION_PAGE_SIZE = 50;

/**
 * A collection's channels in manual order, a page of them at a time. The
 * list itself is the ids, which the page holds whole; the rows of the page
 * shown are read by id, so a collection of thousands reads fifty channels
 * and the lineup is never read. Reorder by dragging a grip within the page,
 * with the grip's keyboard mode (Space, arrows, Space), or with the Move up
 * and Move down buttons, which work in a screen reader's browse mode too and
 * carry a channel over the edge of a page. The list is controlled: every
 * change hands back the whole ordered id list.
 *
 * A channel the server no longer has is shown as deleted, and told to the
 * page through onMissing, since a list that names one is refused.
 */
export function CollectionChannelList({
  ids,
  disabled = false,
  onChange,
  onMissing,
}: {
  ids: readonly string[];
  disabled?: boolean;
  onChange: (ids: string[]) => void;
  /** The ids of the page shown that name no channel any more. */
  onMissing?: (ids: string[]) => void;
}) {
  const t = useT();
  const listRef = useRef<HTMLUListElement>(null);
  const [announcement, setAnnouncement] = useState("");
  const pages = Math.max(1, Math.ceil(ids.length / COLLECTION_PAGE_SIZE));
  const [wanted, setPage] = useState(0);
  // A list that shrank under the page shown: its last page, which is then
  // the page asked for. A list that grows again does not turn the page.
  if (wanted > pages - 1) setPage(pages - 1);
  const page = Math.min(wanted, pages - 1);
  const start = page * COLLECTION_PAGE_SIZE;
  const pageIds = ids.slice(start, start + COLLECTION_PAGE_SIZE);
  const read = useAdminTvChannelsById(pageIds);
  // The rows read are of these ids, not of the page before, still on screen while this one loads.
  const current = read.data && !read.isPlaceholderData ? read.data : null;
  // Every channel a page has read, kept while the list is open: a channel
  // that comes back into view (another page, another admin's order, this
  // admin's own put back) is named at once, and read again behind its name.
  const [seen, setSeen] = useState<{
    from: ReadonlyMap<string, AdminTvChannel> | null;
    rows: ReadonlyMap<string, AdminTvChannel>;
  }>({ from: null, rows: new Map() });
  if (current && seen.from !== current) {
    // A channel the read no longer has is forgotten: it is not named again
    // from before while a later read is on its way.
    const known = new Map(seen.rows);
    for (const id of pageIds) if (!current.has(id)) known.delete(id);
    for (const [id, channel] of current) known.set(id, channel);
    setSeen({ from: current, rows: known });
  }
  // The page could not be read and nothing stands for it: it is shown as
  // failed, not as loading.
  const failed = read.isError && current === null;
  // The keyboard was on a Retry that is gone now that the page is back: it
  // is put on the list, unless it went somewhere meanwhile.
  const retried = useRef(false);
  const back = current !== null && !read.isError;
  useEffect(() => {
    if (!retried.current || !back) return;
    retried.current = false;
    const active = document.activeElement;
    if (active === null || active === document.body) listRef.current?.focus();
  }, [back]);
  const rows: Row[] = pageIds.map((id) => {
    const channel = current ? current.get(id) : seen.rows.get(id);
    return {
      id,
      name: channel?.name ?? (current ? id : t("web.admin.tv.channels.loadingOne")),
      number: channel?.number,
      logo_url: channel?.logo_url ?? undefined,
      color: channel?.color,
      missing: current !== null && !channel,
    };
  });
  const missing = rows.filter((row) => row.missing).map((row) => row.id);
  const missingKey = missing.join(",");
  useEffect(() => {
    if (missingKey) onMissing?.(missingKey.split(","));
    // eslint-disable-next-line react-hooks/exhaustive-deps -- told once for each set of ids, whatever function the page passes
  }, [missingKey]);
  const sensors = useGripDragSensors();
  const accessibility = useSortableAccessibility(rows);

  /** Moves the channel at a place in the whole list to another, and follows it to its page. */
  function move(from: number, to: number) {
    const row = rows[from - start];
    if (!row || to < 0 || to >= ids.length) return;
    onChange(arrayMove([...ids], from, to));
    setPage(Math.floor(to / COLLECTION_PAGE_SIZE));
    setAnnouncement(
      t("web.admin.tv.collections.channels.moved", {
        name: row.name,
        position: to + 1,
        total: ids.length,
      }),
    );
    // The pressed button may now be disabled (first or last row): keep focus
    // on the row's other move button so the keyboard stays on the item.
    requestAnimationFrame(() => {
      const item = listRef.current?.children[to % COLLECTION_PAGE_SIZE];
      const direction = to < from ? "up" : "down";
      const same = item?.querySelector<HTMLButtonElement>(`[data-move="${direction}"]`);
      const other = item?.querySelector<HTMLButtonElement>(
        `[data-move="${direction === "up" ? "down" : "up"}"]`,
      );
      (same && !same.disabled ? same : other)?.focus();
    });
  }

  function handleDragEnd(event: DragEndEvent) {
    const { active, over } = event;
    if (!over || active.id === over.id) return;
    const from = ids.indexOf(String(active.id));
    const to = ids.indexOf(String(over.id));
    if (from !== -1 && to !== -1) onChange(arrayMove([...ids], from, to));
  }

  if (ids.length === 0)
    return (
      <p className="text-muted-foreground text-sm">
        {t("web.admin.tv.collections.channels.empty")}
      </p>
    );
  return (
    <div className="space-y-3">
      {read.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          {readableErrorText(read.error, t("web.admin.tv.channels.loadFailed"))}
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={(event) => {
              retried.current = document.activeElement === event.currentTarget;
              // The page that failed holds nothing: this read goes to the server.
              void read.refetch();
            }}
          >
            {t("common.retry")}
          </Button>
        </div>
      ) : null}
      {failed ? null : (
        <DndContext
          // Rows turn themselves off while saving; the sensor list keeps its size.
          sensors={sensors}
          collisionDetection={closestCenter}
          accessibility={accessibility}
          onDragEnd={handleDragEnd}
        >
          <SortableContext items={[...pageIds]} strategy={verticalListSortingStrategy}>
            <ul
              ref={listRef}
              aria-label={t("web.admin.tv.collections.channels.listLabel")}
              aria-busy={current === null}
              tabIndex={-1}
              className="space-y-1.5 outline-none"
            >
              {rows.map((row, index) => (
                <SortableRow
                  key={row.id}
                  row={row}
                  index={start + index}
                  total={ids.length}
                  disabled={disabled}
                  onMove={move}
                  onRemove={() => {
                    onChange(ids.filter((id) => id !== row.id));
                    setAnnouncement(
                      t("web.admin.tv.collections.channels.removed", { name: row.name }),
                    );
                  }}
                />
              ))}
            </ul>
          </SortableContext>
        </DndContext>
      )}
      {pages > 1 ? (
        <ChannelListPager
          page={page + 1}
          pages={pages}
          // A page that failed is the page asked for: there is no other on its way.
          settled={current !== null || failed}
          label={t("web.admin.tv.collections.channels.pager")}
          onPrevious={() => setPage(page - 1)}
          onNext={page < pages - 1 ? () => setPage(page + 1) : undefined}
        />
      ) : null}
      <p role="status" className="sr-only">
        {announcement}
      </p>
    </div>
  );
}
