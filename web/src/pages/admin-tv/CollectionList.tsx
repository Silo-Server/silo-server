import { useState } from "react";
import { DndContext, closestCenter, type DragEndEvent } from "@dnd-kit/core";
import { SortableContext, arrayMove, verticalListSortingStrategy } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { ChevronRight, GripVertical, Layers, Link2 } from "lucide-react";
import { Link } from "react-router";
import { toast } from "sonner";

import {
  isTvEditConflict,
  reorderAdminTvCollections,
  type AdminTvCollection,
} from "@/api/v2/adminTv";
import type { LiveAccessCollection } from "@/api/v2/adminTvLiveAccess";
import { BulkSelectionCheckbox } from "@/components/BulkSelectionCheckbox";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { useLiveAccessActive, useLiveAccessCollections } from "@/hooks/queries/admin/liveAccess";
import { useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useSortableAccessibility } from "@/hooks/useSortableAccessibility";
import {
  rowByRowKeyboardCoordinates,
  useGripDragSensors,
  useMotionSafeSortable,
} from "@/hooks/useSortableList";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { cn } from "@/lib/utils";
import { SubjectLink } from "@/pages/admin-tv/liveAccess/SubjectLink";
import { CollectionAccessDialog } from "@/pages/admin-tv/liveAccess/CollectionAccessDialog";

import {
  CHANNEL_LIST_CONTAINER,
  LIST_CELL,
  LIST_HEAD_ROW,
  LIST_PANEL,
  LIST_ROW,
} from "./channelListLayout";
import { COLLECTION_ORDER_LABEL } from "./tvDrafts";
import { LinkedFact } from "./tvPresentation";
import { useSingleFlight } from "./useGuardedEditor";

const TABLE = `${LIST_PANEL} @min-[48rem]/channels:grid-cols-[0.25rem_auto_minmax(0,2fr)_minmax(0,1fr)_minmax(0,1.4fr)_minmax(0,1.2fr)_minmax(0,1fr)_auto_0.25rem]`;
/** With live access settings: a checkbox, and who has access by name. */
const ACCESS_TABLE = `${LIST_PANEL} @min-[48rem]/channels:grid-cols-[0.25rem_auto_minmax(0,2fr)_minmax(0,0.8fr)_minmax(0,1.1fr)_minmax(0,1.6fr)_minmax(0,1fr)_auto_0.25rem]`;

export function CollectionList({ collections }: { collections: AdminTvCollection[] }) {
  const t = useT();
  const invalidate = useInvalidateAdminTv();
  const save = useSingleFlight();
  const [moving, setMoving] = useState<AdminTvCollection[] | null>(null);
  const rows = moving ?? collections;
  const sensors = useGripDragSensors(rowByRowKeyboardCoordinates);
  const accessibility = useSortableAccessibility(rows);
  const active = useLiveAccessActive();
  const access = useLiveAccessCollections(active);
  const [selected, setSelected] = useState<ReadonlySet<string>>(new Set());
  const [anchor, setAnchor] = useState<string | null>(null);
  const [changing, setChanging] = useState<"add" | "remove" | null>(null);
  // One deleted elsewhere is no longer selected.
  const chosen = collections.filter(({ id }) => selected.has(id));

  /** Shift takes every row from the last one ticked. */
  function select(id: string, on: boolean, range: boolean) {
    const ids = rows.map((row) => row.id);
    const to = ids.indexOf(id);
    const from = range && anchor !== null ? ids.indexOf(anchor) : -1;
    const span = from < 0 ? [id] : ids.slice(Math.min(from, to), Math.max(from, to) + 1);
    setSelected((old) => {
      const next = new Set(old);
      for (const row of span) {
        if (on) next.add(row);
        else next.delete(row);
      }
      return next;
    });
    setAnchor(id);
  }

  function drop({ active, over }: DragEndEvent) {
    const before = rows.map((row) => row.id);
    const from = before.indexOf(String(active.id));
    const to = over ? before.indexOf(String(over.id)) : -1;
    if (from < 0 || to < 0 || from === to) return;
    const next = arrayMove(rows, from, to);
    void save.run(async () => {
      setMoving(next);
      try {
        const saved = await reorderAdminTvCollections(
          before,
          next.map((row) => row.id),
        );
        if (!saved) toast.error(t("web.admin.tv.collections.reorder.orderChanged"));
      } catch (error) {
        toast.error(
          t(
            isTvEditConflict(error)
              ? "web.admin.tv.collections.reorder.orderChanged"
              : "web.admin.tv.collections.reorder.orderFailed",
          ),
        );
      } finally {
        await invalidate();
        setMoving(null);
      }
    });
  }

  return (
    <div className={CHANNEL_LIST_CONTAINER}>
      <span role="status" className="sr-only">
        {save.pending ? t("web.ui.saving") : null}
      </span>
      {active ? (
        <div className="mb-3 flex min-h-9 flex-wrap items-center gap-x-4 gap-y-2 text-sm">
          <label className="flex items-center gap-2">
            <BulkSelectionCheckbox
              label={t("web.admin.tv.liveAccess.collections.selectAllNamed")}
              selected={chosen.length === collections.length}
              partial={chosen.length > 0}
              onSelectionChange={(on) =>
                setSelected(new Set(on ? collections.map(({ id }) => id) : []))
              }
            />
            <span aria-hidden="true">{t("web.admin.tv.liveAccess.collections.selectAll")}</span>
          </label>
          <span role="status" className="text-muted-foreground">
            {chosen.length > 0
              ? t("web.admin.tv.liveAccess.collections.selected", {
                  count_text: formatCount(chosen.length),
                })
              : t("web.admin.tv.liveAccess.collections.selectHint")}
          </span>
          {chosen.length > 0 ? (
            <span className="flex flex-wrap gap-2">
              <Button type="button" size="sm" variant="outline" onClick={() => setChanging("add")}>
                {t("web.admin.tv.liveAccess.shortcut.add")}
              </Button>
              <Button
                type="button"
                size="sm"
                variant="outline"
                onClick={() => setChanging("remove")}
              >
                {t("web.admin.tv.liveAccess.shortcut.remove")}
              </Button>
            </span>
          ) : null}
        </div>
      ) : null}
      {changing && chosen.length > 0 ? (
        <CollectionAccessDialog
          collections={chosen}
          add={changing === "add"}
          onClose={() => setChanging(null)}
          onSaved={() => setSelected(new Set())}
        />
      ) : null}
      <DndContext
        sensors={sensors}
        accessibility={accessibility}
        collisionDetection={closestCenter}
        onDragStart={() => setMoving(collections)}
        onDragCancel={() => setMoving(null)}
        onDragEnd={(event) => {
          setMoving(null);
          drop(event);
        }}
      >
        <SortableContext items={rows} strategy={verticalListSortingStrategy}>
          <div
            role="table"
            aria-label={t("web.admin.tv.nav.collections")}
            aria-busy={save.pending}
            className={active ? ACCESS_TABLE : TABLE}
          >
            <div role="row" className={LIST_HEAD_ROW}>
              <span role="columnheader" className={LIST_CELL.first}>
                <span className="sr-only">{t("web.admin.tv.channels.arrange.toggle")}</span>
              </span>
              <span role="columnheader">{t("web.admin.tv.access.card.collection")}</span>
              <span role="columnheader">{t("web.admin.tv.nav.channels")}</span>
              <span role="columnheader">{t("web.admin.tv.collections.filter.title")}</span>
              <span role="columnheader">
                {active
                  ? t("web.admin.tv.liveAccess.who.title")
                  : t("web.admin.tv.builder.grants.held")}
              </span>
              <span role="columnheader">{t("web.admin.tv.collections.field.order")}</span>
              <span role="columnheader">
                <span className="sr-only">{t("web.admin.tv.channels.column.actions")}</span>
              </span>
            </div>
            {rows.map((row) => (
              <CollectionRow
                key={row.id}
                collection={row}
                disabled={save.pending || rows.length < 2}
                live={
                  active
                    ? {
                        access: access.data?.get(row.id),
                        failed: access.isError,
                        selected: selected.has(row.id),
                        onSelect: (on, range) => select(row.id, on, range),
                      }
                    : undefined
                }
              />
            ))}
          </div>
        </SortableContext>
      </DndContext>
    </div>
  );
}

function CollectionRow({
  collection,
  disabled,
  live,
}: {
  collection: AdminTvCollection;
  disabled: boolean;
  /** With live access settings: who has it, and whether its row is ticked. */
  live?: {
    access?: LiveAccessCollection;
    failed: boolean;
    selected: boolean;
    onSelect: (on: boolean, range: boolean) => void;
  };
}) {
  const t = useT();
  const {
    attributes,
    listeners,
    setNodeRef,
    setActivatorNodeRef,
    transform,
    transition,
    isDragging,
  } = useMotionSafeSortable({ id: collection.id, disabled });
  const Icon = collection.groups.length > 0 ? Link2 : Layers;
  const name = collection.name;
  const path = `/admin/live/collections/${encodeURIComponent(collection.id)}`;
  return (
    <div
      role="row"
      ref={setNodeRef}
      style={{ transform: CSS.Translate.toString(transform), transition }}
      className={cn(LIST_ROW, "relative text-sm", isDragging && "bg-card z-10 shadow-lg")}
    >
      <span
        role="cell"
        className={cn(
          "col-start-1 row-span-5 row-start-1 @min-[48rem]/channels:row-span-1",
          live && "flex flex-col items-center gap-2 @min-[48rem]/channels:flex-row",
          LIST_CELL.first,
        )}
      >
        {live ? (
          <span className="relative z-10 flex">
            <BulkSelectionCheckbox
              label={t("web.admin.tv.liveAccess.collections.selectOne", { name })}
              selected={live.selected}
              onSelectionChange={live.onSelect}
            />
          </span>
        ) : null}
        <button
          type="button"
          {...attributes}
          {...listeners}
          ref={setActivatorNodeRef}
          aria-disabled={disabled}
          aria-label={t("web.admin.tv.collections.reorder.drag", { name })}
          className="text-muted-foreground hover:bg-accent focus-visible:ring-ring/60 relative z-10 flex size-8 cursor-grab touch-none items-center justify-center rounded-md select-none focus-visible:ring-2 active:cursor-grabbing aria-disabled:cursor-default aria-disabled:opacity-40"
        >
          <GripVertical className="size-4" aria-hidden="true" />
        </button>
      </span>
      <span role="cell" className={LIST_CELL.channel}>
        <Icon className="text-muted-foreground size-5" aria-hidden="true" />
        <span className="flex min-w-0 flex-wrap items-center gap-2">
          <Link
            dir="auto"
            className="min-w-0 truncate font-semibold after:absolute after:inset-0 hover:underline"
            to={path}
          >
            {name}
          </Link>
          <LinkedFact groups={collection.groups} />
          {live?.access && live.access.waiting > 0 ? (
            <Badge variant="outline">
              {t("web.admin.tv.liveAccess.editor.waiting", {
                count_text: formatCount(live.access.waiting),
              })}
            </Badge>
          ) : null}
        </span>
      </span>
      <span role="cell" className={cn(LIST_CELL.type, "tabular-nums")}>
        {t("web.admin.tv.collections.card.channels", {
          count: collection.channel_count,
          count_text: formatCount(collection.channel_count),
        })}
      </span>
      <span role="cell" className={cn(LIST_CELL.now, "text-muted-foreground")}>
        {live ? (
          t(
            collection.default_visible
              ? "web.admin.tv.liveAccess.collections.filter"
              : "web.admin.tv.liveAccess.collections.noFilter",
          )
        ) : (
          <>
            <span className="@max-[48rem]/channels:hidden">
              {t(
                collection.default_visible
                  ? "web.admin.tv.collections.filter.show"
                  : "web.admin.tv.collections.create.visibility.grantedOnly",
              )}
            </span>
            <span className="@min-[48rem]/channels:hidden">
              {t(
                collection.default_visible
                  ? "web.admin.tv.collections.filter.shown"
                  : "web.admin.tv.collections.filter.limited",
              )}
            </span>
          </>
        )}
      </span>
      <span
        role="cell"
        className="text-muted-foreground col-start-2 row-start-4 text-xs @min-[48rem]/channels:col-auto @min-[48rem]/channels:row-auto"
      >
        {live ? (
          <Holders access={live.access} failed={live.failed} path={path} />
        ) : (
          t("web.admin.tv.collections.card.granted", {
            count: collection.granted_profile_count,
            count_text: formatCount(collection.granted_profile_count),
          })
        )}
      </span>
      <span
        role="cell"
        className="text-muted-foreground col-start-2 row-start-5 text-xs @min-[48rem]/channels:col-auto @min-[48rem]/channels:row-auto"
      >
        {t(COLLECTION_ORDER_LABEL[collection.channel_order])}
      </span>
      <span role="cell" className={LIST_CELL.actions}>
        <ChevronRight className="text-muted-foreground size-4 rtl:rotate-180" aria-hidden="true" />
      </span>
    </div>
  );
}

/** Who was given a collection: the first few by name, each opening its page. */
function Holders({
  access,
  failed,
  path,
}: {
  access?: LiveAccessCollection;
  failed: boolean;
  path: string;
}) {
  const t = useT();
  if (!access) return failed ? t("web.admin.tv.liveAccess.sees.failed") : null;
  if (access.holder_count === 0) return t("web.admin.tv.liveAccess.who.nobody");
  const rest = access.holder_count - access.holders.length;
  return (
    <span className="relative z-10 flex w-fit max-w-full flex-wrap gap-x-2 gap-y-1 wrap-anywhere">
      {access.holders.map((holder) => (
        <SubjectLink
          key={`${holder.kind}/${holder.group_id ?? ""}/${holder.user_id ?? ""}/${holder.profile_id ?? ""}`}
          subject={holder}
          className="text-foreground"
        />
      ))}
      {rest > 0 ? (
        <Link className="underline underline-offset-2" to={path}>
          {t("web.admin.tv.liveAccess.who.more", { count_text: formatCount(rest) })}
        </Link>
      ) : null}
    </span>
  );
}
