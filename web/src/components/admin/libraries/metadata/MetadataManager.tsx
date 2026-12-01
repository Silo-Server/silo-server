// Metadata Manager: browse a library's movies and series and edit their text,
// artwork and locks: /admin/metadata (under Libraries in the admin sidebar),
// and /metadata for a metadata curator.
import { useEffect, useEffectEvent, useMemo, useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useSearchParams } from "react-router";
import { Film, ImageOff, Lock, Search, Tv } from "lucide-react";
import type { Library } from "@/api/types";
import type { AdminMetadataItemFilter } from "@/api/v2/adminMetadataItems";
import { useAdminMetadataItems } from "@/hooks/queries/admin/metadataItems";
import { prefetchCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useDebounce } from "@/hooks/useDebounce";
import { ArtworkImg } from "@/components/ArrangeSeasonsRows";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { LoadMoreOnScroll } from "@/components/LoadMoreOnScroll";
import { findLibraryType } from "@/components/admin/libraries/libraryTypes";
import { useHasUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { FloatingSaveBarSlot } from "@/components/FloatingSaveBar";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { numberText, useT } from "@/i18n";
import { cn } from "@/lib/utils";

import { ItemWorkspace, SEPARATOR } from "./ItemWorkspace";

// The listing holds movies and series in enabled libraries.
const VIDEO_LIBRARY_TYPES = new Set(["movies", "series", "mixed"]);

type TypeFilter = "all" | "movie" | "series";

/** A library for the filter: the admin list, or a curator's own libraries. */
type ManagerLibrary = Pick<Library, "id" | "name" | "type"> & { enabled?: boolean };

export function MetadataManager({ libraries }: { libraries: ManagerLibrary[] }) {
  const t = useT();
  const [params, setParams] = useSearchParams();
  const videoLibraries = libraries.filter(
    (l) => l.enabled !== false && VIDEO_LIBRARY_TYPES.has(findLibraryType(l.type)?.value ?? l.type),
  );
  const hasUnsavedChanges = useHasUnsavedChanges();
  // Another title replaces every editor on the page, so its edits go only
  // after a confirm. Tabs, seasons and episodes keep their editors mounted.
  const [pendingSwitch, setPendingSwitch] = useState<(() => void) | null>(null);
  const switchTitle = (run: () => void) => {
    if (hasUnsavedChanges) setPendingSwitch(() => run);
    else run();
  };
  const libraryParam = params.get("mlib") ?? "all";
  const selectedId = params.get("item") ?? undefined;
  const [typeFilter, setTypeFilter] = useState<TypeFilter>("all");

  const update = (patch: Record<string, string | null>) => {
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        for (const [k, v] of Object.entries(patch)) {
          if (v === null) next.delete(k);
          else next.set(k, v);
        }
        return next;
      },
      { replace: true },
    );
  };

  return (
    <FloatingSaveBarSlot>
      <div className="grid gap-4 pt-4 pb-40 lg:grid-cols-[minmax(300px,360px)_minmax(0,1fr)] lg:items-start">
        <ItemList
          className={cn(selectedId && "max-lg:hidden")}
          libraries={videoLibraries}
          libraryParam={libraryParam}
          initialQuery={params.get("mq") ?? ""}
          typeFilter={typeFilter}
          selectedId={selectedId}
          onLibraryChange={(v) => update({ mlib: v === "all" ? null : v })}
          onQueryCommit={(v) => update({ mq: v || null })}
          onTypeChange={setTypeFilter}
          onSelect={(id) => switchTitle(() => update({ item: id, season: null }))}
        />
        <div className={cn("min-w-0", !selectedId && "max-lg:hidden")}>
          {selectedId ? (
            <ItemWorkspace
              key={selectedId}
              id={selectedId}
              seasonParam={params.get("season")}
              onSeasonChange={(n) => update({ season: String(n) })}
              onBack={() => switchTitle(() => update({ item: null, season: null }))}
            />
          ) : (
            <EmptyWorkspace />
          )}
        </div>
      </div>
      {/* Leaving the page with an unsaved editor asks first, as switching titles does. */}
      <UnsavedChangesGuard />
      <ConfirmDialog
        open={pendingSwitch !== null}
        onOpenChange={(open) => !open && setPendingSwitch(null)}
        title={t("web.shell.unsavedChanges.title")}
        description={t("web.shell.unsavedChanges.description")}
        confirmLabel={t("web.shell.unsavedChanges.discard")}
        variant="destructive"
        onConfirm={() => {
          pendingSwitch?.();
          setPendingSwitch(null);
        }}
      />
    </FloatingSaveBarSlot>
  );
}

function EmptyWorkspace() {
  const t = useT();
  return (
    <div className="bg-card border-border/60 text-muted-foreground flex min-h-[420px] flex-col items-center justify-center gap-3 rounded-xl border p-8 text-center">
      <Film className="size-8 opacity-60" aria-hidden />
      <p className="text-foreground text-sm font-medium">{t("web.admin.metadata.empty.title")}</p>
      <p className="max-w-sm text-sm">{t("web.admin.metadata.empty.body")}</p>
    </div>
  );
}

interface ItemListProps {
  className?: string;
  libraries: ManagerLibrary[];
  libraryParam: string;
  /** The search the page opened with, from the URL. */
  initialQuery: string;
  typeFilter: TypeFilter;
  selectedId?: string;
  onLibraryChange: (value: string) => void;
  /** The settled search, for the URL; typing alone re-renders only the list. */
  onQueryCommit: (value: string) => void;
  onTypeChange: (value: TypeFilter) => void;
  onSelect: (id: string) => void;
}

function ItemList(props: ItemListProps) {
  const t = useT();
  const [query, setQuery] = useState(props.initialQuery);
  const debounced = useDebounce(query.trim(), 250);
  const commitQuery = useEffectEvent(props.onQueryCommit);
  useEffect(() => commitQuery(debounced), [debounced]);
  const [filters, setFilters] = useState<AdminMetadataItemFilter[]>([]);
  const list = useAdminMetadataItems({
    libraryId: props.libraryParam === "all" ? undefined : props.libraryParam,
    q: debounced,
    type: props.typeFilter === "all" ? undefined : props.typeFilter,
    filters,
  });
  const items = useMemo(() => list.data?.pages.flatMap((page) => page.items) ?? [], [list.data]);
  const { hasNextPage } = list;

  const queryClient = useQueryClient();
  // Hovering a title loads it, so choosing it shows it without a placeholder.
  const prefetchTitle = (id: string) => void prefetchCatalogItemDetail(queryClient, id);
  const toggleFilter = (f: AdminMetadataItemFilter) =>
    setFilters((prev) => (prev.includes(f) ? prev.filter((x) => x !== f) : [...prev, f]));

  return (
    <aside
      className={cn(
        "bg-card border-border/60 flex flex-col overflow-hidden rounded-xl border lg:sticky lg:top-4 lg:max-h-[calc(100dvh-2rem)]",
        props.className,
      )}
    >
      <div className="border-border/60 space-y-3 border-b p-3">
        <Select value={props.libraryParam} onValueChange={props.onLibraryChange}>
          <SelectTrigger className="w-full" aria-label={t("web.admin.metadata.library")}>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">{t("web.admin.metadata.allLibraries")}</SelectItem>
            {props.libraries.map((l) => (
              <SelectItem key={l.id} value={String(l.id)}>
                {l.name}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <div className="relative">
          <Search
            className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2"
            aria-hidden
          />
          <Input
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder={t("web.admin.metadata.search")}
            aria-label={t("web.admin.metadata.search")}
            className="ps-9"
          />
        </div>
        <div className="flex flex-wrap items-center gap-1.5">
          {(
            [
              ["all", "web.admin.metadata.filter.all"],
              ["movie", "web.admin.metadata.filter.movies"],
              ["series", "web.admin.metadata.filter.shows"],
            ] as const
          ).map(([value, label]) => (
            <FilterChip
              key={value}
              active={props.typeFilter === value}
              onClick={() => props.onTypeChange(value)}
            >
              {t(label)}
            </FilterChip>
          ))}
          <span className="bg-border mx-0.5 h-4 w-px" aria-hidden />
          <FilterChip active={filters.includes("locked")} onClick={() => toggleFilter("locked")}>
            <Lock className="me-1 size-3" aria-hidden /> {t("web.admin.metadata.filter.locked")}
          </FilterChip>
          <FilterChip
            active={filters.includes("missing_artwork")}
            onClick={() => toggleFilter("missing_artwork")}
          >
            <ImageOff className="me-1 size-3" aria-hidden />
            {t("web.admin.metadata.filter.missingArtwork")}
          </FilterChip>
        </div>
      </div>
      <div className="text-muted-foreground px-4 pt-3 pb-1 text-[0.6875rem] font-medium tracking-wide uppercase tabular-nums">
        {list.isLoading
          ? t("web.admin.metadata.loading")
          : t(hasNextPage ? "web.admin.metadata.countMore" : "web.admin.metadata.count", {
              count: numberText(items.length),
            })}
      </div>
      <ul className="min-h-0 flex-1 overflow-y-auto px-2 pb-2 max-lg:max-h-[70vh]">
        {list.isLoading
          ? Array.from({ length: 8 }, (_, i) => (
              <li key={i} className="flex items-center gap-3 p-2">
                <Skeleton className="h-[60px] w-10 rounded" />
                <div className="flex-1 space-y-2">
                  <Skeleton className="h-3.5 w-3/4" />
                  <Skeleton className="h-3 w-1/3" />
                </div>
              </li>
            ))
          : items.map((item) => {
              const selected = item.content_id === props.selectedId;
              return (
                <li key={item.content_id}>
                  <button
                    type="button"
                    onClick={() => props.onSelect(item.content_id)}
                    onPointerEnter={() => prefetchTitle(item.content_id)}
                    onFocus={() => prefetchTitle(item.content_id)}
                    aria-current={selected ? "true" : undefined}
                    className={cn(
                      "flex w-full items-center gap-3 rounded-lg p-2 text-start transition-colors",
                      selected ? "bg-accent text-accent-foreground" : "hover:bg-accent/50",
                    )}
                  >
                    <div className="bg-muted h-[60px] w-10 shrink-0 overflow-hidden rounded">
                      <ArtworkImg src={item.poster_url} className="h-full w-full object-cover" />
                    </div>
                    <div className="min-w-0 flex-1">
                      <div dir="auto" className="bidi-text truncate text-sm font-medium">
                        {item.title}
                      </div>
                      <div className="text-muted-foreground flex items-center gap-1.5 text-xs">
                        {item.type === "series" ? (
                          <Tv className="size-3" aria-hidden />
                        ) : (
                          <Film className="size-3" aria-hidden />
                        )}
                        <span>
                          {t(
                            item.type === "series"
                              ? "web.admin.metadata.type.show"
                              : "web.admin.metadata.type.movie",
                          )}
                        </span>
                        {item.year ? (
                          <span>
                            {SEPARATOR} {item.year}
                          </span>
                        ) : null}
                      </div>
                    </div>
                    <div className="flex shrink-0 flex-col items-end gap-1">
                      {item.status === "unmatched" && (
                        <span className="bg-warning/15 text-warning rounded px-1.5 py-0.5 text-[0.625rem] font-semibold">
                          {t("web.admin.metadata.unmatched")}
                        </span>
                      )}
                      {item.lock_count > 0 && (
                        <span
                          className="inline-flex items-center gap-1 rounded bg-amber-500/15 px-1.5 py-0.5 text-[0.625rem] font-semibold text-amber-500 tabular-nums"
                          title={t("web.admin.metadata.lockCount", {
                            count: numberText(item.lock_count),
                          })}
                        >
                          <Lock className="size-2.5" aria-hidden />
                          {item.lock_count}
                        </span>
                      )}
                      {item.missing_artwork && (
                        <span
                          className="text-muted-foreground inline-flex items-center"
                          title={t("web.admin.metadata.filter.missingArtwork")}
                        >
                          <ImageOff
                            className="size-3.5"
                            aria-label={t("web.admin.metadata.filter.missingArtwork")}
                          />
                        </span>
                      )}
                    </div>
                  </button>
                </li>
              );
            })}
        {hasNextPage && (
          <li>
            <LoadMoreOnScroll
              hasNextPage={hasNextPage}
              isFetchingNextPage={list.isFetchingNextPage}
              isError={list.isFetchNextPageError}
              onLoadMore={() => void list.fetchNextPage()}
              errorMessage={t("web.admin.metadata.listFailed")}
              showSpinner
            />
          </li>
        )}
        {list.isError && items.length === 0 && (
          <li className="text-muted-foreground flex flex-col items-center gap-2 p-6 text-center text-sm">
            {t("web.admin.metadata.listFailed")}
            <Button size="sm" variant="outline" onClick={() => void list.refetch()}>
              {t("web.admin.metadata.retry")}
            </Button>
          </li>
        )}
        {!list.isLoading && !list.isError && items.length === 0 && (
          <li className="text-muted-foreground p-6 text-center text-sm">
            {t("web.admin.metadata.noMatches")}
          </li>
        )}
      </ul>
    </aside>
  );
}

function FilterChip({
  active,
  onClick,
  children,
}: {
  active?: boolean;
  onClick?: () => void;
  children: ReactNode;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      aria-pressed={active}
      className={cn(
        "inline-flex h-7 items-center rounded-full border px-3 text-xs font-medium transition-colors",
        active
          ? "bg-foreground text-background border-foreground"
          : "border-border text-muted-foreground hover:text-foreground",
      )}
    >
      {children}
    </button>
  );
}
