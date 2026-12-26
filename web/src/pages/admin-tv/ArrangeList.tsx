import { useState, type ComponentProps, type ReactNode } from "react";
import { closestCenter, DndContext, DragOverlay } from "@dnd-kit/core";
import { SortableContext, verticalListSortingStrategy } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";

import type { AdminTvChannel } from "@/api/v2/adminTv";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { Badge } from "@/components/ui/badge";
import { useSortableAccessibility } from "@/hooks/useSortableAccessibility";
import {
  useGripDragSensors,
  useMotionSafeOverlay,
  useMotionSafeSortable,
} from "@/hooks/useSortableList";

import { dropPlace } from "./channelList";
import { ChannelRow } from "./ChannelListRow";
import { counted } from "./live/liveText";
import { NO_NUMBER } from "./tvText";

/** Where dragged channels were let go: beside one that stays, or among none with a number. */
export type Dropped = { side: "before" | "after"; anchor: AdminTvChannel } | null;

/**
 * The channel list while its rows can be dragged: one row, or all that is
 * ticked when the row is one of those. They are drawn as one under the
 * pointer, with how many they are, and faded where they were.
 */
export function ArrangeList({
  rows,
  isChosen,
  chosenCount,
  onDrop,
  children,
}: {
  rows: readonly AdminTvChannel[];
  isChosen: (channel: AdminTvChannel) => boolean;
  /** Ticked channels in all, on other pages too. */
  chosenCount: number;
  /** `together` when all that is ticked was dragged with the row. */
  onDrop: (channel: AdminTvChannel, together: boolean, place: Dropped) => void;
  /** Draws the rows; `lifted` says which are being dragged. */
  children: (lifted: (channel: AdminTvChannel) => boolean) => ReactNode;
}) {
  const [dragged, setDragged] = useState<AdminTvChannel | null>(null);
  const sensors = useGripDragSensors();
  const accessibility = useSortableAccessibility(rows);
  const overlay = useMotionSafeOverlay();
  const goesWith = (channel: AdminTvChannel) => isChosen(channel) && chosenCount > 1;
  const lifted = (channel: AdminTvChannel) =>
    dragged !== null && (channel.id === dragged.id || (goesWith(dragged) && isChosen(channel)));
  return (
    <DndContext
      sensors={sensors}
      collisionDetection={closestCenter}
      accessibility={accessibility}
      onDragStart={({ active }) => setDragged(rows.find((row) => row.id === active.id) ?? null)}
      onDragCancel={() => setDragged(null)}
      onDragEnd={({ active, over }) => {
        setDragged(null);
        const from = rows.findIndex((row) => row.id === active.id);
        const to = rows.findIndex((row) => row.id === over?.id);
        const channel = rows[from];
        if (!channel || to < 0 || from === to) return;
        const together = goesWith(channel);
        const moves = (row: AdminTvChannel) => (together ? isChosen(row) : row.id === channel.id);
        onDrop(channel, together, dropPlace(rows, from, to, moves));
      }}
    >
      <SortableContext items={rows as AdminTvChannel[]} strategy={verticalListSortingStrategy}>
        {children(lifted)}
      </SortableContext>
      <DragOverlay {...overlay}>
        {dragged ? (
          <div className="border-primary/50 bg-surface-raised flex w-fit max-w-md items-center gap-3 rounded-xl border px-3 py-2 text-sm shadow-xl">
            <span className="text-muted-foreground text-xs tabular-nums">
              {dragged.number ?? NO_NUMBER}
            </span>
            <ChannelBadge channel={dragged} size="sm" />
            <span dir="auto" className="min-w-0 truncate font-medium">
              {dragged.name}
            </span>
            {goesWith(dragged) ? <Badge>{counted(chosenCount).count_text}</Badge> : null}
          </div>
        ) : null}
      </DragOverlay>
    </DndContext>
  );
}

/** A channel's row that can be dragged by its handle, or moved by the keyboard on it. */
export function ArrangedChannelRow({
  lifted,
  ...props
}: ComponentProps<typeof ChannelRow> & { lifted: boolean }) {
  const { attributes, listeners, setNodeRef, transform, transition } = useMotionSafeSortable({
    id: props.channel.id,
    disabled: props.busy,
  });
  return (
    <ChannelRow
      {...props}
      drag={{
        ref: setNodeRef,
        style: { transform: CSS.Translate.toString(transform), transition },
        lifted,
        handle: { ...attributes, ...listeners },
      }}
    />
  );
}
