import { createPortal } from "react-dom";
import { useEffect, useMemo, useState, type ReactNode } from "react";
import { DndContext, type Announcements, type UniqueIdentifier } from "@dnd-kit/core";
import { SortableContext, verticalListSortingStrategy } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import {
  AlertTriangle,
  ArrowRight,
  CornerDownRight,
  GripVertical,
  MoreHorizontal,
  Pencil,
  Plus,
} from "lucide-react";

import type { RequestIntegration } from "@/api/types";
import type { RequestRoute, RequestRouteDestination } from "@/api/v2/adminRequests";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent } from "@/components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import {
  useReorderRequestRoutes,
  useRequestIntegrationOptions,
  useUpdateRequestRoute,
} from "@/hooks/queries/admin/requests";
import { useMotionSafeSortable, useSortableList } from "@/hooks/useSortableList";
import { useAppLanguage, useServerText, useT } from "@/i18n";
import { cn } from "@/lib/utils";

import { ActionSummary } from "./RequestRouteActions";
import { RequestRouteDestinationSummary } from "./RequestRouteDestinationSummary";
import { RequestFallbackEditor } from "./RequestFallbackEditor";
import { DeleteRuleDialog, RequestRuleEditor, type RoutingScope } from "./RequestRuleEditor";
import { AddRuleFlow } from "./RequestRulePresets";
import {
  overridesSummary,
  fallbackBody,
  passThroughLabel,
  routeBody,
  singleFallbackServer,
  ruleSentence,
  sameDestination,
  SERVER_NAMED_OVERRIDES,
  serverOverrideFields,
} from "./requestRoutingModel";
import { serverFitsTier } from "./requestServerModel";
import {
  animeSeriesTypeTiers,
  fixLabel,
  routingWarnings,
  type RoutingWarning,
  type RoutingWarningFix,
  type RoutingWarningInput,
} from "./requestRoutingWarnings";

const KIND_NAMES = { movie: "Radarr", series: "Sonarr" } as const;

type DialogState =
  | { kind: "add" }
  | { kind: "custom" }
  | { kind: "edit"; id: string }
  | { kind: "fallback" }
  | null;

const rowGrid =
  "grid grid-cols-[2rem_minmax(0,1fr)_2rem] items-center gap-x-2 gap-y-2 px-2 py-3 sm:grid-cols-[2.5rem_minmax(0,1.15fr)_1rem_minmax(0,1fr)_6.5rem] sm:gap-x-3 sm:px-4";

function LegacyDestination({
  dest,
  scope,
  uhd = false,
}: {
  dest: RequestRouteDestination;
  scope: RoutingScope;
  uhd?: boolean;
}) {
  const t = useT();
  const server = scope.allServers.find((candidate) => candidate.id === dest.integration_id);
  const needsNames = Object.keys(dest.overrides ?? {}).some((key) =>
    SERVER_NAMED_OVERRIDES.has(key),
  );
  const options = useRequestIntegrationOptions(needsNames && server ? server.id : undefined);
  const fields = server ? serverOverrideFields(server, scope.installations) : [];
  const label = t(
    uhd
      ? "web.admin.settings.requests.destination.uhdVersion"
      : "web.admin.settings.requests.destination.hdVersion",
  );
  const overrides = overridesSummary(dest.overrides, { options: options.data, fields });
  return (
    <RequestRouteDestinationSummary
      server={server}
      scope={scope}
      version={[label, overrides].filter(Boolean).join(" · ")}
    />
  );
}

function Destinations({
  route,
  scope,
  index,
}: {
  route: RequestRoute;
  scope: RoutingScope;
  index: number;
}) {
  const t = useT();
  if (route.actions?.length) return <ActionSummary actions={route.actions} scope={scope} />;
  const fallback = scope.fallback;
  const showUhd = route.is_fallback || !sameDestination(route.uhd, fallback?.uhd ?? {});
  return (
    <>
      {route.hd.integration_id ? (
        <LegacyDestination dest={route.hd} scope={scope} />
      ) : (
        <span>
          {t("web.admin.settings.requests.list.hdTo", {
            destination: passThroughLabel(
              "hd",
              scope.rules.slice(index + 1),
              fallback,
              scope.allServers,
            ),
          })}
        </span>
      )}
      {route.skip_uhd || (route.is_fallback && !route.uhd.integration_id) ? (
        <span>{t("web.admin.settings.requests.list.uhdNone")}</span>
      ) : route.uhd.integration_id && showUhd ? (
        <LegacyDestination dest={route.uhd} scope={scope} uhd />
      ) : null}
    </>
  );
}

/** The edit button covers the row except for the drag handle and independent controls. */
function RuleSummary({
  route,
  scope,
  index,
  onEdit,
  controls,
}: {
  route: RequestRoute;
  scope: RoutingScope;
  index: number;
  onEdit: () => void;
  controls?: ReactNode;
}) {
  const t = useT();
  const text = useServerText();
  const name = route.is_fallback
    ? t("web.admin.settings.requests.shared.everythingElse")
    : route.name;
  const fallbackServer =
    route.is_fallback && !scope.rules.length && singleFallbackServer(route, scope.allServers);
  return (
    <>
      <div className="min-w-0 wrap-anywhere">
        <div className="flex flex-wrap items-center gap-1.5 text-sm font-medium">
          <button
            type="button"
            className="cursor-pointer text-start after:absolute after:inset-0 after:rounded-md"
            aria-label={text("web.admin.settings.requests.list.editRule", { name }, `Edit ${name}`)}
            title={
              fallbackServer
                ? t("web.admin.settings.requests.list.noRules", {
                    media_type: scope.mediaType,
                    server: fallbackServer.name,
                  })
                : undefined
            }
            onClick={onEdit}
          >
            <span className="relative z-10 group-hover:underline">{name}</span>
          </button>
          {!route.enabled && !route.is_fallback ? (
            <Badge variant="secondary">{t("web.admin.settings.requests.list.off")}</Badge>
          ) : null}
        </div>
        <div className="text-muted-foreground text-xs leading-relaxed">
          {!route.is_fallback || !scope.rules.length
            ? ruleSentence(route.conditions, scope.mediaType, scope.names)
            : scope.mediaType === "movie"
              ? text(
                  "web.admin.settings.requests.list.unmatchedMovies",
                  undefined,
                  "Unmatched movies",
                )
              : text(
                  "web.admin.settings.requests.list.unmatchedSeries",
                  undefined,
                  "Unmatched series",
                )}
        </div>
      </div>
      <ArrowRight
        className="text-muted-foreground hidden size-4 sm:block rtl:rotate-180"
        aria-hidden="true"
      />
      <div className="text-muted-foreground col-start-2 row-start-2 grid min-w-0 gap-2 text-xs wrap-anywhere sm:col-auto sm:row-auto">
        <Destinations route={route} scope={scope} index={index} />
      </div>
      <div className="col-start-3 row-span-2 row-start-1 flex flex-col-reverse items-center justify-end gap-1 self-start sm:col-auto sm:row-auto sm:flex-row sm:self-center">
        {controls}
        <span className="text-muted-foreground flex size-8 items-center justify-center">
          <Pencil className="size-4" aria-hidden="true" />
        </span>
      </div>
    </>
  );
}

/** Amber warnings under a row, each with its fix when it has one. */
function RowWarnings({
  warnings,
  onFix,
  busy,
}: {
  warnings: readonly RoutingWarning[];
  onFix: (fix: RoutingWarningFix) => void;
  busy: boolean;
}) {
  useAppLanguage();
  if (warnings.length === 0) return null;
  return (
    <ul className="mt-1.5 flex list-none flex-col gap-1">
      {warnings.map((warning) => (
        <li
          key={warning.key}
          className="flex items-start gap-2 text-xs text-amber-600 dark:text-amber-400"
        >
          <AlertTriangle className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-1">
            <span className="min-w-0 flex-[1_1_12rem]">{warning.text}</span>
            {warning.fix ? (
              <Button
                type="button"
                size="xs"
                variant="outline"
                className="ms-auto h-6 border-amber-500/40 text-amber-600 dark:text-amber-300"
                disabled={busy}
                onClick={() => onFix(warning.fix!)}
              >
                {fixLabel(warning.fix)}
              </Button>
            ) : null}
          </div>
        </li>
      ))}
    </ul>
  );
}

function RuleRow({
  rule,
  index,
  count,
  scope,
  warnings,
  highlighted,
  busy,
  onEdit,
  onToggle,
  onMove,
  onDelete,
  onFix,
}: {
  rule: RequestRoute;
  index: number;
  count: number;
  scope: RoutingScope;
  warnings: readonly RoutingWarning[];
  highlighted: boolean;
  busy: boolean;
  onEdit: () => void;
  onToggle: (enabled: boolean) => void;
  onMove: (delta: -1 | 1) => void;
  onDelete: () => void;
  onFix: (fix: RoutingWarningFix) => void;
}) {
  const t = useT();
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } =
    useMotionSafeSortable({
      id: rule.id,
      disabled: busy,
    });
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
        "transition-colors duration-700",
        highlighted && "bg-[var(--settings-accent-soft)]",
      )}
    >
      <div
        className={cn(
          rowGrid,
          "group hover:bg-accent/30 relative",
          !rule.enabled && "text-muted-foreground",
        )}
      >
        <button
          type="button"
          aria-label={t("web.admin.settings.requests.list.drag", { rule: rule.name })}
          className="text-muted-foreground hover:bg-accent relative z-10 flex cursor-grab touch-none items-center gap-1 self-start rounded-md py-1 text-xs tabular-nums disabled:cursor-not-allowed disabled:opacity-50 sm:self-center"
          disabled={busy}
          {...attributes}
          {...listeners}
        >
          <GripVertical className="size-4" aria-hidden="true" />
          <span aria-hidden="true">{index + 1}</span>
        </button>
        <RuleSummary
          route={rule}
          scope={scope}
          index={index}
          onEdit={onEdit}
          controls={
            <>
              <Switch
                className="relative z-10 shrink-0"
                checked={rule.enabled}
                onCheckedChange={onToggle}
                disabled={busy}
                aria-label={t("web.admin.settings.requests.list.enabled", { rule: rule.name })}
              />
              {/* A modal menu closing under the editor can leave the page unclickable. */}
              <DropdownMenu modal={false}>
                <DropdownMenuTrigger asChild>
                  <Button
                    type="button"
                    size="icon-sm"
                    variant="ghost"
                    className="relative z-10 shrink-0"
                    aria-label={t("web.admin.settings.requests.list.more", { rule: rule.name })}
                  >
                    <MoreHorizontal />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem onSelect={onEdit}>
                    {t("web.admin.settings.requests.shared.edit")}
                  </DropdownMenuItem>
                  <DropdownMenuItem disabled={busy || index === 0} onSelect={() => onMove(-1)}>
                    {t("web.admin.settings.requests.list.moveUp")}
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    disabled={busy || index === count - 1}
                    onSelect={() => onMove(1)}
                  >
                    {t("web.admin.settings.requests.list.moveDown")}
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem variant="destructive" disabled={busy} onSelect={onDelete}>
                    {t("web.admin.settings.requests.shared.delete")}
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </>
          }
        />
      </div>
      <div className="px-3 pb-3 empty:hidden sm:ps-17">
        <RowWarnings warnings={warnings} onFix={onFix} busy={busy} />
      </div>
    </li>
  );
}

/** Everything else, pinned last: a sentence once saved, a server picker until then. */
function FallbackRow({
  scope,
  warnings,
  busy,
  onEdit,
  onFix,
}: {
  scope: RoutingScope;
  warnings: readonly RoutingWarning[];
  busy: boolean;
  onEdit: () => void;
  onFix: (fix: RoutingWarningFix) => void;
}) {
  const t = useT();
  const fallback = scope.fallback;
  const save = useUpdateRequestRoute();
  const mediaType = { media_type: scope.mediaType };
  if (!fallback) return null;
  const saved = Boolean(fallback.hd.integration_id || fallback.actions?.length);

  return (
    <div
      role="group"
      aria-label={t("web.admin.settings.requests.shared.everythingElse")}
      className="bg-muted/30"
    >
      <div className={cn(rowGrid, "relative", saved && "group hover:bg-accent/30")}>
        <CornerDownRight
          className="text-muted-foreground mt-1 size-4 self-start justify-self-center sm:mt-0 sm:self-center rtl:scale-x-[-1]"
          aria-hidden="true"
        />
        {saved ? (
          <RuleSummary route={fallback} scope={scope} index={scope.rules.length} onEdit={onEdit} />
        ) : (
          <div className="col-start-2 col-end-[-1] min-w-0 space-y-2">
            <p className="text-sm font-medium">
              {t("web.admin.settings.requests.shared.everythingElse")}
            </p>
            <p className="text-muted-foreground text-xs">
              {t("web.admin.settings.requests.list.fallbackChoose", mediaType)}
            </p>
            <Select
              value=""
              disabled={save.isPending || busy}
              onValueChange={(id) =>
                save.mutate({
                  route: fallback,
                  body: fallbackBody(fallback, {
                    hd: { integration_id: id, overrides: {} },
                    uhd: { integration_id: "", overrides: {} },
                  }),
                })
              }
            >
              <SelectTrigger
                aria-label={t("web.admin.settings.requests.list.fallbackServer")}
                className="w-full sm:w-64"
              >
                <SelectValue placeholder={t("web.admin.settings.requests.shared.chooseServer")} />
              </SelectTrigger>
              <SelectContent>
                {scope.servers
                  .filter((server) => serverFitsTier(server, "hd"))
                  .map((server) => (
                    <SelectItem key={server.id} value={server.id}>
                      {server.name}
                    </SelectItem>
                  ))}
              </SelectContent>
            </Select>
            {scope.planning ? (
              <Button type="button" variant="outline" size="sm" onClick={onEdit}>
                {t("web.admin.requests.queue.column.actions")}
              </Button>
            ) : null}
          </div>
        )}
      </div>
      <div className="px-3 pb-3 empty:hidden sm:ps-17">
        <RowWarnings warnings={warnings} onFix={onFix} busy={busy} />
      </div>
    </div>
  );
}

/**
 * One media type's routing: its rules in order (drag, or the ⋯ menu, to
 * reorder), Everything else pinned last, and "Add a rule". Every change saves
 * right away.
 */
export function RequestRoutingList({
  scope,
  routesFetching,
  toolbar,
}: {
  toolbar: HTMLDivElement | null;
  scope: RoutingScope;
  /** The list is being read again; its order and validators may be stale. */
  routesFetching: boolean;
}) {
  const t = useT();
  const text = useServerText();
  const { mediaType, rules, fallback } = scope;
  const [dialog, setDialog] = useState<DialogState>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [highlight, setHighlight] = useState<string | null>(null);
  const toggleRule = useUpdateRequestRoute();
  const reorder = useReorderRequestRoutes();

  // Until the reread lands, the order and validators on screen are the ones a
  // reorder or save just replaced, so nothing may be computed from them.
  const busy = reorder.isPending || toggleRule.isPending || routesFetching;
  const ids = useMemo(() => rules.map((rule) => rule.id), [rules]);
  const sortable = useSortableList(
    rules,
    (rule: RequestRoute) => rule.id,
    (next: string[]) => reorder.mutate({ mediaType, ids: next }),
  );

  // Screen readers hear rule names and positions, not IDs.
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

  useEffect(() => {
    if (!highlight) return;
    const timer = window.setTimeout(() => setHighlight(null), 2500);
    return () => window.clearTimeout(timer);
  }, [highlight]);

  const warningInput: RoutingWarningInput = {
    mediaType,
    rules,
    fallback,
    servers: scope.allServers,
    installations: scope.installations,
    serverFields: (server: RequestIntegration) => serverOverrideFields(server, scope.installations),
    language: scope.language,
    forceDual: scope.forceDual,
  };
  const warnings = routingWarnings(warningInput);

  function move(index: number, target: number) {
    if (target < 0 || target >= ids.length || target === index) return;
    const next = [...ids];
    const [moved] = next.splice(index, 1);
    next.splice(target, 0, moved!);
    reorder.mutate({ mediaType, ids: next });
  }

  function fix(rule: RequestRoute | undefined, action: RoutingWarningFix) {
    if (action.kind === "edit-fallback") {
      setDialog({ kind: "fallback" });
      return;
    }
    if (!rule) return;
    if (action.kind === "move-above") {
      const index = ids.indexOf(rule.id);
      const target = ids.indexOf(action.targetId);
      if (index > target && target !== -1) move(index, target);
      return;
    }
    const tiers = animeSeriesTypeTiers(rule, warningInput);
    const body = routeBody(rule);
    for (const tier of tiers) {
      const dest = body[tier];
      body[tier] = { ...dest, overrides: { ...(dest.overrides ?? {}), series_type: "anime" } };
    }
    toggleRule.mutate({ route: rule, body });
  }

  function closeDialog(addedId?: string) {
    setDialog(null);
    if (addedId) setHighlight(addedId);
  }

  const deleting = deletingId ? rules.find((rule) => rule.id === deletingId) : undefined;
  const editing = dialog?.kind === "edit" ? rules.find((rule) => rule.id === dialog.id) : undefined;
  const fallbackReady = Boolean(fallback?.hd.integration_id || fallback?.actions?.length);
  const kindName = KIND_NAMES[mediaType];

  if (scope.servers.length === 0 && rules.length === 0) {
    return (
      <p className="text-muted-foreground py-3.5 text-sm">
        {t("web.admin.settings.requests.list.noServers", { kind: kindName, media_type: mediaType })}
      </p>
    );
  }

  return (
    <div className="pt-2">
      {toolbar
        ? createPortal(
            <Button
              type="button"
              size="sm"
              className="min-w-[7rem]"
              variant="outline"
              disabled={!fallbackReady}
              onClick={() => setDialog({ kind: "add" })}
            >
              <Plus aria-hidden="true" />
              {t("web.admin.settings.requests.list.addRule")}
            </Button>,
            toolbar,
          )
        : null}
      <div className="border-border bg-card divide-border divide-y overflow-hidden rounded-xl border">
        <div
          className={cn(
            rowGrid,
            "bg-muted/30 text-muted-foreground hidden py-2 text-xs font-medium sm:grid",
          )}
          aria-hidden="true"
        >
          <span className="col-start-2">
            {text("web.admin.settings.requests.list.match", undefined, "Match")}
          </span>
          <span className="col-start-4">
            {text("web.admin.settings.requests.list.destination", undefined, "Destination")}
          </span>
        </div>
        {rules.length > 0 ? (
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
              <ol
                aria-label={t("web.admin.settings.requests.list.rules", { media_type: mediaType })}
                className="divide-border/60 list-none divide-y"
              >
                {rules.map((rule, index) => (
                  <RuleRow
                    key={rule.id}
                    rule={rule}
                    index={index}
                    count={rules.length}
                    scope={scope}
                    warnings={rule.actions?.length ? [] : (warnings.get(rule.id) ?? [])}
                    highlighted={highlight === rule.id}
                    busy={busy}
                    onEdit={() => setDialog({ kind: "edit", id: rule.id })}
                    onToggle={(enabled) =>
                      toggleRule.mutate({ route: rule, body: { ...routeBody(rule), enabled } })
                    }
                    onMove={(delta) => move(index, index + delta)}
                    onDelete={() => setDeletingId(rule.id)}
                    onFix={(action) => fix(rule, action)}
                  />
                ))}
              </ol>
            </SortableContext>
          </DndContext>
        ) : null}

        <FallbackRow
          scope={scope}
          warnings={fallback && !fallback.actions?.length ? (warnings.get(fallback.id) ?? []) : []}
          busy={busy}
          onEdit={() => setDialog({ kind: "fallback" })}
          onFix={(action) => fix(undefined, action)}
        />
      </div>
      {!fallbackReady ? (
        <p className="text-muted-foreground mt-2 text-xs">
          {t("web.admin.settings.requests.list.fallbackFirst")}
        </p>
      ) : null}

      <Dialog
        open={dialog !== null && (dialog.kind !== "edit" || Boolean(editing))}
        onOpenChange={(open) => {
          if (!open) setDialog(null);
        }}
      >
        <DialogContent className="sm:max-w-2xl [&>*]:min-w-0">
          {dialog?.kind === "add" ? (
            <AddRuleFlow
              scope={scope}
              onCustom={() => setDialog({ kind: "custom" })}
              onDone={closeDialog}
            />
          ) : dialog?.kind === "custom" ? (
            <RequestRuleEditor key="new" scope={scope} source={null} onDone={closeDialog} />
          ) : dialog?.kind === "edit" && editing ? (
            // Keyed by id alone: a refresh that brings a newer revision must
            // not throw away edits; the save's 412 reports it instead.
            <RequestRuleEditor
              key={editing.id}
              scope={scope}
              source={editing}
              onDone={closeDialog}
            />
          ) : dialog?.kind === "fallback" && fallback ? (
            <RequestFallbackEditor scope={scope} route={fallback} onDone={() => setDialog(null)} />
          ) : null}
        </DialogContent>
      </Dialog>

      {deleting ? (
        // Read from the list each render, so a refresh brings its newest
        // validator; a refused (412) delete closes and the list is read again.
        <DeleteRuleDialog
          rule={deleting}
          open
          onOpenChange={(open) => {
            if (!open) setDeletingId(null);
          }}
        />
      ) : null}
    </div>
  );
}
