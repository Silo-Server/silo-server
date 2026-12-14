import { useMemo, useState } from "react";
import type { KeyboardEvent } from "react";
import { useSearchParams } from "react-router";
import { RefreshCw, Search, X } from "lucide-react";
import type { MediaRequest } from "@/api/types";
import { RequestOptionsDialog } from "@/components/RequestOptionsDialog";
import { useRequestOptionPrompt } from "@/hooks/useRequestOptionPrompt";
import { listAdminRequestOptionsV2, type AdminRequestCounts } from "@/api/v2/adminRequests";
import { Checkbox } from "@/components/ui/checkbox";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useAdminUsers } from "@/hooks/queries/admin/users";
import {
  useAdminCancelMediaRequest,
  useCloseQueuedRequest,
  useAdminRequestCapabilities,
  useAdminRequestCounts,
  useAdminRequestQueue,
  useApproveMediaRequest,
  useBulkRequestAction,
  useDeclineMediaRequest,
  useRefreshRequestQueue,
  useRetryMediaRequest,
} from "@/hooks/queries/admin/requests";
import { useDebounce } from "@/hooks/useDebounce";
import { useT, useServerText, type MessageKey, type Translate } from "@/i18n";
import { cn } from "@/lib/utils";
import { RequestQueueRow } from "./RequestQueueRow";
import type { RequestQueueActionHandlers } from "./RequestActionButtons";
import { RequestQueueDialog } from "./RequestQueueDialog";
import { BulkProgress } from "./BulkProgress";
import { EmptyPanel, ReasonDialog, RowsSkeleton } from "./queueParts";
import {
  ADMIN_VIEWS,
  accountFallback,
  DELIVERY_VIEWS,
  parseRequestQueueUser,
  parseRequestQueueView,
  type RequestQueueAction,
  type RequestQueueMediaFilter,
  type RequestQueueView,
} from "./requestQueueModel";

const SEARCH_DEBOUNCE_MS = 300;

const MEDIA_FILTERS: { value: RequestQueueMediaFilter; label: MessageKey }[] = [
  { value: "all", label: "web.admin.history.filter.allMediaTypes" },
  { value: "movie", label: "web.admin.requests.queue.media.movies" },
  { value: "series", label: "web.admin.requests.queue.media.series" },
];

// A separate admin view may be active, so tabbing into these filters
// must not select one. Only explicit navigation changes the queue URL.
function navigateDeliveryViews(event: KeyboardEvent<HTMLDivElement>) {
  if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
  const { key, currentTarget, target } = event;
  if (!(target instanceof HTMLButtonElement)) return;
  if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(key)) return;
  const buttons = Array.from(currentTarget.querySelectorAll("button"));
  const rtl = getComputedStyle(currentTarget).direction === "rtl";
  const delta = (key === "ArrowRight") !== rtl ? 1 : -1;
  const next =
    key === "Home"
      ? buttons[0]
      : key === "End"
        ? buttons.at(-1)
        : buttons[(buttons.indexOf(target) + delta + buttons.length) % buttons.length];
  if (!next || next === target) return;
  event.preventDefault();
  next.focus();
  next.click();
}

/** A decline or cancellation waiting for its optional reason. */
type ReasonPrompt =
  | { action: "decline" | "cancel"; request: MediaRequest }
  | { action: "bulk-decline"; requests: MediaRequest[]; onDone: BulkDone };

/** Told which requests of a bulk action failed, once every answer is in. */
type BulkDone = (failedIds: string[]) => void;

/**
 * The request queue: one filter per view with its count, a search and type
 * filter, and the rows of the chosen view with the actions it allows.
 * `?view=` names the view and `?user=` limits the rows to one account.
 */
export function RequestQueue() {
  const t = useT();
  const [searchParams, setSearchParams] = useSearchParams();
  const capabilities = useAdminRequestCapabilities();
  const fulfillmentViews = capabilities.data?.fulfillment_views === true;
  const urlView = parseRequestQueueView(searchParams.get("view"), fulfillmentViews);
  const adminView = ADMIN_VIEWS.find((view) => view.value === urlView);
  const text = useServerText();
  const userId = parseRequestQueueUser(searchParams.get("user"));
  const counts = useAdminRequestCounts({ fulfillment: fulfillmentViews });
  const refresh = useRefreshRequestQueue();

  const [search, setSearch] = useState("");
  const q = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  const [mediaType, setMediaType] = useState<RequestQueueMediaFilter>("all");
  const users = useAdminUsers();
  const usernames = useMemo(
    () => new Map((users.data ?? []).map((user) => [user.id, user.username])),
    [users.data],
  );

  const queue = useAdminRequestQueue(
    {
      view: urlView,
      q,
      mediaType: mediaType === "all" ? undefined : mediaType,
      requestedByUserId: userId,
    },
    { enabled: !capabilities.isPending },
  );
  const rows = useMemo(() => queue.data?.pages.flatMap((page) => page.items) ?? [], [queue.data]);
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() => new Set());
  const expandable = rows.filter((row) => row.targets?.length);
  const anyExpanded = expandable.some((row) => expanded.has(row.id));
  function toggleExpanded(id: string) {
    setExpanded((current) => {
      const next = new Set(current);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }

  // The dialog holds the open request's id, not a copy: it shows the view's
  // current row, or this page's own action's answer when that is newer (the
  // request may have left the view). When neither exists, because another
  // admin moved the request out of the view first, the dialog closes rather
  // than offer actions that no longer apply.
  const [opened, setOpened] = useState<{ id: string; acted?: MediaRequest } | null>(null);
  const openRequest = opened
    ? newerRequest(
        rows.find((row) => row.id === opened.id),
        opened.acted,
      )
    : null;
  if (opened !== null && openRequest === null) setOpened(null);
  const [prompt, setPrompt] = useState<ReasonPrompt | null>(null);
  const [busy, setBusy] = useState<ReadonlyMap<string, RequestQueueAction | "close">>(
    () => new Map(),
  );
  const approve = useApproveMediaRequest();
  const approval = useRequestOptionPrompt();
  const decline = useDeclineMediaRequest();
  const retry = useRetryMediaRequest();
  const cancel = useAdminCancelMediaRequest();
  const closeQueued = useCloseQueuedRequest();
  const bulk = useBulkRequestAction();

  function updateParams(change: (params: URLSearchParams) => void) {
    const next = new URLSearchParams(searchParams);
    change(next);
    setSearchParams(next, { replace: true });
  }

  /** Runs one request's action, keeping its buttons busy until the server answers. */
  function track(
    request: MediaRequest,
    action: RequestQueueAction | "close",
    send: () => Promise<MediaRequest>,
  ) {
    setBusy((current) => new Map(current).set(request.id, action));
    send()
      .then((updated) => {
        // The dialog follows the request, which may have left this view.
        setOpened((open) => (open?.id === updated.id ? { id: open.id, acted: updated } : open));
      })
      // The mutation already said what went wrong. Whatever the dialog knew
      // is now suspect: it shows the refetched row, or closes.
      .catch(() => setOpened((open) => (open?.id === request.id ? { id: open.id } : open)))
      .finally(() =>
        setBusy((current) => {
          const next = new Map(current);
          next.delete(request.id);
          return next;
        }),
      );
  }

  const handlers: RequestQueueActionHandlers = {
    locked: bulk.isRunning || approval.busy,
    busyAction: (id) => busy.get(id),
    close: (request, target) =>
      track(request, "close", () => closeQueued.mutateAsync({ id: request.id, target })),
    run: (action: RequestQueueAction, request: MediaRequest) => {
      switch (action) {
        case "approve":
          if (
            !capabilities.data?.request_options_supported &&
            !request.options?.length &&
            !request.requested_version
          ) {
            return track(request, action, () => approve.mutateAsync({ id: request.id }));
          }
          return void approval.start({
            title: request.title,
            load: (signal) => listAdminRequestOptionsV2(request.id, signal),
            send: async (chosen) => {
              const updated = await approve.mutateAsync({ id: request.id, chosen });
              setOpened((open) =>
                open?.id === updated.id ? { id: open.id, acted: updated } : open,
              );
            },
          });
        case "retry":
          return track(request, action, () => retry.mutateAsync(request.id));
        case "decline":
        case "cancel":
          return setPrompt({ action, request });
      }
    },
  };

  function confirmPrompt(reason: string) {
    if (!prompt) return;
    const note = reason || undefined;
    if (prompt.action === "bulk-decline") {
      const { onDone } = prompt;
      bulk.run(
        { action: "decline", requests: prompt.requests, reason: note },
        { onSuccess: ({ failures }) => onDone(failures.map((failure) => failure.id)) },
      );
    } else {
      const { request } = prompt;
      track(request, prompt.action, () =>
        (prompt.action === "decline" ? decline : cancel).mutateAsync({
          id: request.id,
          reason: note,
        }),
      );
    }
    setPrompt(null);
  }

  const username = (id?: number) => (id === undefined ? undefined : usernames.get(id));
  const filterByUser = (id: number) => updateParams((params) => params.set("user", String(id)));
  const filtered = q !== "" || mediaType !== "all" || userId !== undefined;

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <div
          role="group"
          aria-label={t("web.admin.requests.queue.viewsLabel")}
          onKeyDown={navigateDeliveryViews}
          className="bg-muted flex max-w-full flex-wrap gap-1 rounded-lg p-1"
        >
          {DELIVERY_VIEWS.filter((view) => fulfillmentViews || view.value === "all").map((view) => (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              key={view.value}
              aria-pressed={urlView === view.value}
              tabIndex={(adminView ? view.value === "all" : urlView === view.value) ? 0 : -1}
              className="text-muted-foreground aria-pressed:bg-accent aria-pressed:text-foreground h-7 px-2 text-[0.8125rem] aria-pressed:shadow-sm sm:px-3"
              onClick={() => updateParams((params) => params.set("view", view.value))}
            >
              {t(view.label)} <ViewCount view={view.value} counts={counts.data} />
            </Button>
          ))}
        </div>
        <div className="flex flex-auto flex-wrap items-center gap-2">
          <Select
            value={adminView?.value ?? ""}
            onValueChange={(value) => updateParams((params) => params.set("view", value))}
          >
            <SelectTrigger
              size="sm"
              className="max-w-full"
              aria-label={text("web.admin.requests.queue.adminViews", undefined, "Admin views")}
            >
              <SelectValue
                placeholder={text("web.admin.requests.queue.adminViews", undefined, "Admin views")}
              />
              {!adminView && counts.data && counts.data.needs_approval + counts.data.failed > 0 ? (
                <Badge className="rounded-full px-1.5 py-0 tabular-nums">
                  {counts.data.needs_approval + counts.data.failed}
                </Badge>
              ) : null}
            </SelectTrigger>
            <SelectContent>
              {ADMIN_VIEWS.map((view) => (
                <SelectItem key={view.value} value={view.value}>
                  {t(view.label)} <ViewCount view={view.value} counts={counts.data} />
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {expandable.length > 1 ? (
            <Button
              className="ms-auto"
              size="sm"
              variant="outline"
              type="button"
              onClick={() =>
                setExpanded(new Set(anyExpanded ? [] : expandable.map((row) => row.id)))
              }
            >
              {anyExpanded
                ? text("web.admin.requests.queue.collapseAll", undefined, "Collapse all")
                : text("web.admin.requests.queue.expandAll", undefined, "Expand all")}
            </Button>
          ) : null}
        </div>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-[220px] flex-1 sm:max-w-sm">
          <Search
            className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2"
            aria-hidden="true"
          />
          <Input
            type="search"
            aria-label={t("web.admin.requests.queue.searchLabel")}
            placeholder={t("web.admin.requests.queue.searchPlaceholder")}
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            className="h-8 ps-9 text-[0.8125rem]"
          />
        </div>
        <div
          role="group"
          aria-label={t("web.admin.requests.queue.mediaTypeLabel")}
          className="flex gap-1"
        >
          {MEDIA_FILTERS.map((option) => (
            <Button
              key={option.value}
              type="button"
              size="sm"
              variant={mediaType === option.value ? "secondary" : "ghost"}
              aria-pressed={mediaType === option.value}
              onClick={() => setMediaType(option.value)}
            >
              {t(option.label)}
            </Button>
          ))}
        </div>
        {userId !== undefined ? (
          <Badge variant="outline" className="h-7 gap-1.5 pe-1 text-xs">
            {t("web.admin.requests.queue.requestedByFilter", {
              name: username(userId) ?? accountFallback(t, userId),
            })}
            <button
              type="button"
              aria-label={t("web.admin.requests.queue.clearUserFilter")}
              className="hover:bg-accent rounded-sm p-0.5"
              onClick={() => updateParams((params) => params.delete("user"))}
            >
              <X className="h-3 w-3" />
            </button>
          </Badge>
        ) : null}
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="ms-auto"
          aria-label={t("web.admin.requests.queue.refresh")}
          disabled={refresh.isRefreshing}
          onClick={refresh.refresh}
        >
          <RefreshCw aria-hidden="true" className={cn(refresh.isRefreshing && "animate-spin")} />
          <span className="hidden min-[380px]:inline">{t("web.admin.requests.queue.refresh")}</span>
        </Button>
      </div>

      <QueueList
        key={urlView}
        view={urlView}
        emptyText={adminView ? t(adminView.empty) : t("web.admin.requests.queue.noMatches.detail")}
        queue={queue}
        rows={rows}
        expanded={expanded}
        toggleExpanded={toggleExpanded}
        filtered={filtered}
        username={username}
        handlers={handlers}
        bulk={bulk}
        onOpen={(request) => setOpened({ id: request.id })}
        onFilterUser={filterByUser}
        onBulkDecline={(requests, onDone) =>
          setPrompt({ action: "bulk-decline", requests, onDone })
        }
      />
      <RequestQueueDialog
        request={openRequest}
        requesterName={username(openRequest?.requested_by_user_id)}
        handlers={handlers}
        onOpenChange={(open) => {
          if (!open) {
            approval.close();
            setOpened(null);
          }
        }}
      />
      <RequestOptionsDialog {...approval} approve={t("web.admin.requests.action.approve")} />
      <ReasonDialog
        open={prompt !== null}
        {...reasonDialogText(t, prompt)}
        pending={bulk.isRunning}
        onConfirm={confirmPrompt}
        onOpenChange={(open) => {
          if (!open) setPrompt(null);
        }}
      />
    </div>
  );
}

/** The later of two copies of one request, or null when there is neither. */
function newerRequest(a: MediaRequest | undefined, b: MediaRequest | undefined) {
  if (!a || !b) return a ?? b ?? null;
  return Date.parse(b.updated_at) > Date.parse(a.updated_at) ? b : a;
}

function reasonDialogText(t: Translate, prompt: ReasonPrompt | null) {
  if (prompt?.action === "bulk-decline") {
    const n = prompt.requests.length;
    const values = { count: n, count_text: n };
    return {
      title: t("web.admin.requests.reasonDialog.bulkDecline.title", values),
      description: t("web.admin.requests.reasonDialog.bulkDecline.description", values),
      confirmLabel: t("web.admin.requests.reasonDialog.bulkDecline.confirm", values),
    };
  }
  if (prompt?.action === "cancel" && prompt.request.outcome === "failed") {
    return {
      title: t("web.admin.requests.reasonDialog.close.title"),
      description: t("web.admin.requests.reasonDialog.close.description", {
        title: prompt.request.title,
      }),
      confirmLabel: t("web.admin.requests.reasonDialog.close.confirm"),
    };
  }
  if (prompt?.action === "cancel") {
    return {
      title: t("web.admin.requests.reasonDialog.cancel.title"),
      description: t("web.admin.requests.reasonDialog.cancel.description", {
        title: prompt.request.title,
      }),
      confirmLabel: t("web.admin.requests.reasonDialog.cancel.confirm"),
    };
  }
  return {
    title: t("web.admin.requests.reasonDialog.decline.title"),
    description: prompt
      ? t("web.admin.requests.reasonDialog.decline.description", { title: prompt.request.title })
      : "",
    confirmLabel: t("web.admin.requests.reasonDialog.decline.confirm"),
  };
}

function ViewCount({
  view,
  counts,
}: {
  view: RequestQueueView;
  counts: AdminRequestCounts | undefined;
}) {
  if (!counts) return null;
  const count = counts[view];
  if (count === undefined) return null;
  return (
    <Badge
      variant={
        count > 0 && view === "needs_approval"
          ? "default"
          : count > 0 && view === "failed"
            ? "destructive"
            : "secondary"
      }
      className="data-[variant=secondary]:bg-foreground/10 rounded-full px-1.5 py-0 tabular-nums data-[variant=secondary]:text-inherit"
    >
      {count}
    </Badge>
  );
}

function QueueList({
  view,
  emptyText,
  queue,
  rows,
  expanded,
  toggleExpanded,
  filtered,
  username,
  handlers,
  bulk,
  onOpen,
  onFilterUser,
  onBulkDecline,
}: {
  view: RequestQueueView;
  emptyText: string;
  queue: ReturnType<typeof useAdminRequestQueue>;
  rows: MediaRequest[];
  expanded: ReadonlySet<string>;
  toggleExpanded: (id: string) => void;
  filtered: boolean;
  username: (id?: number) => string | undefined;
  handlers: RequestQueueActionHandlers;
  bulk: ReturnType<typeof useBulkRequestAction>;
  onOpen: (request: MediaRequest) => void;
  onFilterUser: (id: number) => void;
  onBulkDecline: (requests: MediaRequest[], onDone: BulkDone) => void;
}) {
  const t = useT();
  const selectable = view === "needs_approval";
  const [selected, setSelected] = useState<ReadonlySet<string>>(() => new Set());
  const selectedRows = rows.filter((row) => selected.has(row.id));
  // The ones that failed stay selected, so they can be tried again.
  const keepFailed: BulkDone = (failedIds) => setSelected(new Set(failedIds));

  function toggle(id: string, checked: boolean) {
    setSelected((current) => {
      const next = new Set(current);
      if (checked) next.add(id);
      else next.delete(id);
      return next;
    });
  }

  function approveSelected() {
    bulk.run(
      { action: "approve", requests: selectedRows },
      { onSuccess: ({ failures }) => keepFailed(failures.map((failure) => failure.id)) },
    );
  }

  if (queue.isPending) return <RowsSkeleton />;
  if (queue.isError && rows.length === 0) {
    return (
      <EmptyPanel
        title={t("web.admin.requests.queue.loadFailed.title")}
        detail={
          queue.error instanceof Error
            ? queue.error.message
            : t("web.admin.requests.queue.loadFailed.detail")
        }
      >
        <Button variant="outline" size="sm" onClick={() => void queue.refetch()}>
          {t("common.tryAgain")}
        </Button>
      </EmptyPanel>
    );
  }

  const allSelected = rows.length > 0 && selectedRows.length === rows.length;

  return (
    <div className="space-y-3">
      {selectable ? (
        <BulkBar
          rows={rows}
          selectedRows={selectedRows}
          allSelected={allSelected}
          bulk={bulk}
          onSelectAll={(checked) => setSelected(new Set(checked ? rows.map((row) => row.id) : []))}
          onApprove={approveSelected}
          onDecline={() => onBulkDecline(selectedRows, keepFailed)}
        />
      ) : null}

      {rows.length === 0 ? (
        <EmptyPanel
          title={
            filtered
              ? t("web.admin.requests.queue.noMatches.title")
              : t("web.admin.requests.queue.allClear")
          }
          detail={filtered ? t("web.admin.requests.queue.noMatches.detail") : emptyText}
        />
      ) : (
        <div
          className={cn("space-y-2 transition-opacity", queue.isPlaceholderData && "opacity-60")}
        >
          <ul aria-label={t("web.admin.requests.queue.listLabel")} className="space-y-2">
            {rows.map((request) => (
              <RequestQueueRow
                key={request.id}
                request={request}
                requester={username(request.requested_by_user_id)}
                expandable={!!request.targets?.length}
                expanded={expanded.has(request.id)}
                onToggle={() => toggleExpanded(request.id)}
                selectable={selectable}
                selected={selected.has(request.id)}
                handlers={handlers}
                onSelect={(checked) => toggle(request.id, checked)}
                onOpen={() => onOpen(request)}
                onFilterUser={onFilterUser}
              />
            ))}
          </ul>
        </div>
      )}

      {queue.isError && rows.length > 0 ? (
        <p role="alert" className="text-destructive text-sm">
          {queue.error instanceof Error
            ? queue.error.message
            : t("web.admin.requests.queue.moreFailed")}
        </p>
      ) : null}
      {queue.hasNextPage ? (
        <Button
          variant="outline"
          disabled={queue.isFetchingNextPage}
          onClick={() => void queue.fetchNextPage()}
        >
          {queue.isFetchingNextPage
            ? t("web.admin.requests.queue.loadingMore")
            : t("web.admin.requests.queue.loadMore")}
        </Button>
      ) : null}
    </div>
  );
}

function BulkBar({
  rows,
  selectedRows,
  allSelected,
  bulk,
  onSelectAll,
  onApprove,
  onDecline,
}: {
  rows: MediaRequest[];
  selectedRows: MediaRequest[];
  allSelected: boolean;
  bulk: ReturnType<typeof useBulkRequestAction>;
  onSelectAll: (checked: boolean) => void;
  onApprove: () => void;
  onDecline: () => void;
}) {
  const t = useT();
  const count = selectedRows.length;
  const countValues = { count, count_text: count };
  const someSelected = count > 0 && !allSelected;
  return (
    <div className="space-y-2">
      <div className="flex min-h-9 flex-wrap items-center gap-3">
        <label className="flex items-center gap-2 text-sm">
          <Checkbox
            checked={someSelected ? "indeterminate" : allSelected}
            disabled={rows.length === 0 || bulk.isRunning}
            onCheckedChange={(checked) => onSelectAll(checked === true)}
          />
          {count > 0
            ? t("web.admin.requests.bulk.selected", countValues)
            : t("web.admin.requests.bulk.selectAll", {
                count: rows.length,
                count_text: rows.length,
              })}
        </label>
        {count > 0 ? (
          <div className="flex flex-wrap gap-2">
            <Button size="sm" disabled={bulk.isRunning} onClick={onApprove}>
              {t("web.admin.requests.bulk.approve", countValues)}
            </Button>
            <Button size="sm" variant="outline" disabled={bulk.isRunning} onClick={onDecline}>
              {t("web.admin.requests.reasonDialog.bulkDecline.confirm", countValues)}
            </Button>
            <Button
              size="sm"
              variant="ghost"
              disabled={bulk.isRunning}
              onClick={() => onSelectAll(false)}
            >
              {t("web.admin.requests.bulk.clear")}
            </Button>
          </div>
        ) : null}
      </div>
      {bulk.progress ? (
        <BulkProgress progress={bulk.progress} running={bulk.isRunning} onDismiss={bulk.reset} />
      ) : null}
    </div>
  );
}
