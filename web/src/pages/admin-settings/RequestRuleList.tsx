import { useMemo, type ReactNode } from "react";
import { DndContext, type Announcements, type UniqueIdentifier } from "@dnd-kit/core";
import { arrayMove, SortableContext, verticalListSortingStrategy } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { AlertTriangle, GripVertical, MoreHorizontal } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Switch } from "@/components/ui/switch";
import { useMotionSafeSortable, useSortableList } from "@/hooks/useSortableList";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

interface ListedRule {
  id: string;
  name: string;
  enabled: boolean;
}

/** One amber line under a rule, with a button when something can be done about it. */
export function RuleWarning({ text, action }: { text: ReactNode; action?: ReactNode }) {
  return (
    <li className="flex items-start gap-2 text-xs text-amber-600 dark:text-amber-400">
      <AlertTriangle className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
      <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-1">
        <span className="min-w-0 flex-[1_1_12rem] wrap-anywhere">{text}</span>
        {action}
      </div>
    </li>
  );
}

interface RuleRowProps {
  rule: ListedRule;
  index: number;
  count: number;
  /** What the rule matches and does, under its name. */
  details: ReactNode;
  /** RuleWarning lines. */
  warnings: ReactNode;
  highlighted: boolean;
  busy: boolean;
  /** Unset when the rule cannot be edited. */
  onEdit?: () => void;
  onToggle: (enabled: boolean) => void;
  onMove: (delta: -1 | 1) => void;
  onDelete: () => void;
}

function RuleRow({
  rule,
  index,
  count,
  details,
  warnings,
  highlighted,
  busy,
  onEdit,
  onToggle,
  onMove,
  onDelete,
}: RuleRowProps) {
  const t = useT();
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } =
    useMotionSafeSortable({
      id: rule.id,
      disabled: busy,
    });
  const text = (
    <>
      <span
        className={cn(
          "flex flex-wrap items-center gap-2 text-sm font-medium group-hover:underline",
          !rule.enabled && "text-muted-foreground",
        )}
      >
        {rule.name}
        {!rule.enabled ? (
          <Badge variant="secondary">{t("web.admin.settings.requests.list.off")}</Badge>
        ) : null}
      </span>
      <span
        className={cn(
          "text-muted-foreground block text-xs leading-relaxed",
          !rule.enabled && "opacity-70",
        )}
      >
        {details}
      </span>
    </>
  );

  return (
    <li
      ref={setNodeRef}
      style={{
        transform: CSS.Transform.toString(transform),
        transition,
        opacity: isDragging ? 0.5 : 1,
      }}
      data-highlighted={highlighted || undefined}
      className={cn(
        "rounded-lg px-1 py-3 transition-colors duration-700",
        highlighted && "bg-[var(--settings-accent-soft)]",
      )}
    >
      <div className="flex items-start gap-2">
        <button
          type="button"
          aria-label={t("web.admin.settings.requests.list.drag", { rule: rule.name })}
          className="text-muted-foreground hover:bg-accent mt-0.5 shrink-0 cursor-grab touch-none rounded-md p-1 disabled:cursor-not-allowed disabled:opacity-50"
          disabled={busy}
          {...attributes}
          {...listeners}
        >
          <GripVertical className="size-4" aria-hidden="true" />
        </button>
        <span
          className="text-muted-foreground mt-1 w-5 shrink-0 text-end text-xs tabular-nums"
          aria-hidden="true"
        >
          {index + 1}
        </span>
        <div className="min-w-0 flex-1">
          {onEdit ? (
            <button
              type="button"
              onClick={onEdit}
              className="focus-visible:ring-ring group block w-full rounded-sm text-start focus-visible:ring-2 focus-visible:outline-none"
            >
              {text}
            </button>
          ) : (
            text
          )}
        </div>
        <Switch
          className="mt-0.5 shrink-0"
          checked={rule.enabled}
          onCheckedChange={onToggle}
          disabled={busy}
          aria-label={t("web.admin.settings.requests.list.enabled", { rule: rule.name })}
        />
        {/* Not modal: Edit and Delete open a dialog, and a modal menu closing
          under it can leave the page unclickable. */}
        <DropdownMenu modal={false}>
          <DropdownMenuTrigger asChild>
            <Button
              type="button"
              size="icon-sm"
              variant="ghost"
              className="-mt-1 shrink-0"
              aria-label={t("web.admin.settings.requests.list.more", { rule: rule.name })}
            >
              <MoreHorizontal />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end">
            {onEdit ? (
              <DropdownMenuItem onSelect={onEdit}>
                {t("web.admin.settings.requests.shared.edit")}
              </DropdownMenuItem>
            ) : null}
            <DropdownMenuItem disabled={busy || index === 0} onSelect={() => onMove(-1)}>
              {t("web.admin.settings.requests.list.moveUp")}
            </DropdownMenuItem>
            <DropdownMenuItem disabled={busy || index === count - 1} onSelect={() => onMove(1)}>
              {t("web.admin.settings.requests.list.moveDown")}
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" disabled={busy} onSelect={onDelete}>
              {t("web.admin.settings.requests.shared.delete")}
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
      {/* Under the rule's text, but across to the row's end edge, so a fix
          button lines up with the switches above it. */}
      {warnings ? <ul className="ms-15 mt-1.5 flex list-none flex-col gap-1">{warnings}</ul> : null}
    </li>
  );
}

/**
 * Rules in the order they are checked, reordered by dragging or with the ⋯
 * menu. Screen readers hear names and positions.
 */
export function RequestRuleList<T extends ListedRule>({
  label,
  rules,
  busy,
  highlighted,
  details,
  warnings,
  onReorder,
  onEdit,
  onToggle,
  onDelete,
}: {
  label: string;
  rules: T[];
  busy: boolean;
  highlighted: string | null;
  details: (rule: T, index: number) => ReactNode;
  /** The rule's RuleWarning lines, or null. */
  warnings: (rule: T) => ReactNode;
  onReorder: (ids: string[]) => void;
  /** Unset when the rules cannot be edited now. */
  onEdit?: (rule: T) => void;
  onToggle: (rule: T, enabled: boolean) => void;
  onDelete: (rule: T) => void;
}) {
  const t = useT();
  const ids = useMemo(() => rules.map((rule) => rule.id), [rules]);
  const sortable = useSortableList(rules, (rule: T) => rule.id, onReorder);

  const nameOf = (id: UniqueIdentifier) =>
    rules.find((rule) => rule.id === id)?.name ??
    t("web.admin.settings.requests.list.dragUnknownRule");
  const at = (id: UniqueIdentifier, position: UniqueIdentifier = id) => ({
    rule: nameOf(id),
    position: ids.indexOf(String(position)) + 1,
    total: ids.length,
  });
  const announcements: Announcements = {
    onDragStart: ({ active }) => t("web.admin.settings.requests.list.dragStart", at(active.id)),
    onDragOver: ({ active, over }) =>
      over
        ? t("web.admin.settings.requests.list.dragOver", at(active.id, over.id))
        : t("web.admin.settings.requests.list.dragOutside", { rule: nameOf(active.id) }),
    onDragEnd: ({ active, over }) =>
      over
        ? t("web.admin.settings.requests.list.dragEnd", at(active.id, over.id))
        : t("web.admin.settings.requests.list.dragDropped", { rule: nameOf(active.id) }),
    onDragCancel: ({ active }) =>
      t("web.admin.settings.requests.list.dragCancel", { rule: nameOf(active.id) }),
  };

  return (
    <DndContext
      sensors={sortable.sensors}
      collisionDetection={sortable.collisionDetection}
      onDragEnd={sortable.handleDragEnd}
      accessibility={{
        announcements,
        screenReaderInstructions: { draggable: t("web.common.sortable.instructions") },
      }}
    >
      <SortableContext items={ids} strategy={verticalListSortingStrategy}>
        <ol aria-label={label} className="divide-border/60 list-none divide-y">
          {rules.map((rule, index) => (
            <RuleRow
              key={rule.id}
              rule={rule}
              index={index}
              count={rules.length}
              details={details(rule, index)}
              warnings={warnings(rule)}
              highlighted={highlighted === rule.id}
              busy={busy}
              onEdit={onEdit && (() => onEdit(rule))}
              onToggle={(enabled) => onToggle(rule, enabled)}
              onMove={(delta) => onReorder(arrayMove(ids, index, index + delta))}
              onDelete={() => onDelete(rule)}
            />
          ))}
        </ol>
      </SortableContext>
    </DndContext>
  );
}
