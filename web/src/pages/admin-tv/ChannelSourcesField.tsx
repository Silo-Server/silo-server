import { useId, useState } from "react";
import { useQueries, useQuery } from "@tanstack/react-query";
import { Check, ExternalLink, Layers, Plus, Tv, X } from "lucide-react";

import type { LibraryCollection } from "@/api/types";
import { v2 } from "@/api/v2/request";
import { SEPARATOR } from "@/components/tv/channelName";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useDebounce } from "@/hooks/useDebounce";
import { codeNumber, numberText, useT } from "@/i18n";
import { TOUCH_HIT_AREA, TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { collectionTypeLabel, isListBackedCollectionType } from "@/lib/collections/types";

import { TV_RULE_LIMITS, usableAsSource, type RuleDraft } from "./channelRule";
import { SeasonPicker } from "./SeasonPicker";
import { TvFieldError } from "./tvPresentation";

/** Where a new list-synced library collection is made: the collection creator, on its Synced step. */
export const NEW_SYNCED_COLLECTION_HREF = "/admin/collections/new?type=synced";

/** How many collections and how many shows the search lists. */
const LISTED = 6;

/** The search finds a show by most of a word, not by its first letters. */
const WHOLE_WORD = 4;

/** The read of the library collections a channel can play from. */
export interface SourceCollectionsRead {
  data: readonly LibraryCollection[] | undefined;
  isLoading: boolean;
  isError: boolean;
  refetch: () => unknown;
}

const seriesTitleKey = (id: string) => ["admin", "tv", "seriesTitle", id] as const;

/** A show or collection that was picked, with a show's seasons and a way out. */
function PickedRow({
  icon: Icon,
  name,
  note,
  onRemove,
  children,
}: {
  icon: typeof Tv;
  name: string;
  note: string;
  onRemove: () => void;
  children?: React.ReactNode;
}) {
  const t = useT();
  return (
    <li className="flex min-h-12 flex-wrap items-center gap-x-3 gap-y-1 py-1.5 ps-3.5 pe-2">
      <Icon className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />
      <span className="min-w-0 flex-1">
        <span className="block truncate text-sm font-medium">
          <bdi>{name}</bdi>
        </span>
        <span className="text-muted-foreground block truncate text-xs">{note}</span>
      </span>
      {/* On a phone the seasons go under the name, which needs the line. */}
      {children ? (
        <span className="flex min-w-0 max-sm:order-last max-sm:basis-full max-sm:ps-7">
          {children}
        </span>
      ) : null}
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        aria-label={t("web.admin.tv.builder.sources.remove", { name })}
        onClick={onRemove}
      >
        <X className="size-4" aria-hidden="true" />
      </Button>
    </li>
  );
}

/**
 * The shows and library collections a channel plays, picked with one search
 * and listed together. With none, the filters below choose from every title.
 */
export function ChannelSourcesField({
  draft,
  onChange,
  collections: read,
  listsFirst = false,
  refusals = {},
  inputId,
}: {
  draft: RuleDraft;
  onChange: (next: RuleDraft) => void;
  collections: SourceCollectionsRead;
  /** List the collections synced from a list first: the "from a list" start. */
  listsFirst?: boolean;
  /** The server's refusals of the last save, and the page's own, keyed by the member they name. */
  refusals?: Record<string, string>;
  /** The search's id, for whoever moves focus to it. */
  inputId: string;
}) {
  const t = useT();
  const listId = useId();
  const refusalId = useId();
  // The "from a list" start opens on the lists there are.
  const [open, setOpen] = useState(listsFirst);
  const [search, setSearch] = useState("");
  const typed = search.trim();
  const query = useDebounce(typed, 250);
  // Titles of shows picked in this session; a stored id is read once.
  const [titles, setTitles] = useState<Record<string, string>>({});
  const stored = useQueries({
    queries: draft.seriesIds.map((id) => ({
      queryKey: seriesTitleKey(id),
      queryFn: async () => (await v2("GET /api/v2/catalog/items/{id}", { path: { id } })).title,
      enabled: titles[id] === undefined,
      staleTime: 5 * 60_000,
      retry: false,
    })),
  });
  const showsFull = draft.seriesIds.length >= TV_RULE_LIMITS.series;
  const collectionsFull = draft.collectionIds.length >= TV_RULE_LIMITS.collections;
  const results = useQuery({
    queryKey: ["admin", "tv", "seriesSearch", query],
    queryFn: async ({ signal }) =>
      (
        await v2("POST /api/v2/catalog/query", {
          body: { source: "query", type: "series", q: query, limit: 8, skip_total: true },
          signal,
        })
      ).items,
    enabled: query.length > 0 && !showsFull,
    staleTime: 60_000,
  });
  const all = read.data ?? [];
  const byId = new Map(all.map((collection) => [collection.id, collection]));
  const matching = all
    .filter(
      (collection) =>
        !draft.collectionIds.includes(collection.id) &&
        (typed === "" || collection.title.toLocaleLowerCase().includes(typed.toLocaleLowerCase())),
    )
    .sort((a, b) => {
      const later = (collection: LibraryCollection) =>
        (usableAsSource(collection) ? 0 : 2) +
        (listsFirst && !isListBackedCollectionType(collection.collection_type) ? 1 : 0);
      return later(a) - later(b);
    });
  const shows = typed ? (results.data ?? []).slice(0, LISTED) : [];
  const searching = typed !== "" && !showsFull && (query !== typed || results.isLoading);
  const refusal =
    refusals["sources.library_collection_ids"] ??
    refusals["sources.series_ids"] ??
    refusals["sources.match"] ??
    refusals.sources;
  function added() {
    setSearch("");
    // The field stays the place to add the next one.
    document.getElementById(inputId)?.focus();
  }
  const row =
    "hover:bg-accent focus-visible:bg-accent focus-visible:ring-ring/50 flex min-h-11 w-full items-center gap-3 px-3.5 py-2 text-start text-sm outline-none focus-visible:ring-[3px] focus-visible:ring-inset disabled:pointer-events-none disabled:opacity-60";

  return (
    <div className="grid min-w-0 grid-cols-[minmax(0,1fr)] gap-3">
      <div
        className="relative space-y-1.5"
        onBlur={(event) => {
          if (!event.currentTarget.contains(event.relatedTarget)) setOpen(false);
        }}
        onKeyDown={(event) => {
          if (event.key === "ArrowDown" && !open) setOpen(true);
          if (event.key !== "Escape" || !open) return;
          event.stopPropagation();
          setOpen(false);
        }}
      >
        <Label htmlFor={inputId} className="leading-snug">
          {t("web.admin.tv.builder.sources.add")}
        </Label>
        <Input
          id={inputId}
          type="search"
          autoComplete="off"
          value={search}
          placeholder={t("web.admin.tv.builder.sources.addPlaceholder")}
          aria-controls={open ? listId : undefined}
          aria-invalid={refusal ? true : undefined}
          aria-describedby={refusal ? refusalId : undefined}
          className="max-w-xl"
          onClick={() => setOpen(true)}
          onChange={(event) => {
            setSearch(event.target.value);
            setOpen(true);
          }}
        />
        <TvFieldError id={refusalId}>{refusal}</TvFieldError>
        {open ? (
          <div
            id={listId}
            className="border-border divide-border bg-popover absolute inset-x-0 top-full z-10 mt-1.5 max-h-80 max-w-xl divide-y overflow-y-auto rounded-xl border shadow-xl"
          >
            {shows.map((item) => (
              <button
                key={item.content_id}
                type="button"
                disabled={draft.seriesIds.includes(item.content_id)}
                className={row}
                onClick={() => {
                  setTitles((known) => ({ ...known, [item.content_id]: item.title }));
                  onChange({ ...draft, seriesIds: [...draft.seriesIds, item.content_id] });
                  added();
                }}
              >
                {draft.seriesIds.includes(item.content_id) ? (
                  <Check className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />
                ) : (
                  <Plus className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />
                )}
                <span className="min-w-0 flex-1 truncate">
                  <bdi>{item.title}</bdi>
                </span>
                <span className="text-muted-foreground shrink-0 text-xs">
                  {[
                    draft.seriesIds.includes(item.content_id)
                      ? t("web.admin.tv.builder.sources.added")
                      : t("web.admin.tv.builder.sources.show"),
                    ...(item.year ? [codeNumber(item.year)] : []),
                  ].join(SEPARATOR)}
                </span>
              </button>
            ))}
            {matching.slice(0, LISTED).map((collection) => {
              const usable = usableAsSource(collection);
              return (
                <button
                  key={collection.id}
                  type="button"
                  disabled={!usable || collectionsFull}
                  className={row}
                  onClick={() => {
                    onChange({
                      ...draft,
                      collectionIds: [...draft.collectionIds, collection.id],
                    });
                    added();
                  }}
                >
                  <Plus className="text-muted-foreground size-4 shrink-0" aria-hidden="true" />
                  <span className="min-w-0 flex-1 truncate">
                    <bdi>{collection.title}</bdi>
                  </span>
                  <span className="text-muted-foreground max-w-1/2 shrink-0 text-end text-xs">
                    {usable
                      ? collectionTypeLabel(collection)
                      : t("web.admin.tv.builder.sources.unusable")}
                  </span>
                </button>
              );
            })}
            <div className="text-muted-foreground flex flex-wrap items-center justify-between gap-x-4 gap-y-1 px-3.5 py-2.5 text-xs">
              <span role="status">
                {showsFull
                  ? t("web.admin.tv.builder.sources.seriesFull", {
                      limit: numberText(TV_RULE_LIMITS.series),
                    })
                  : searching || read.isLoading
                    ? t("common.loading")
                    : results.isError
                      ? t("web.admin.tv.rule.series.searchFailed")
                      : typed.length < WHOLE_WORD && shows.length + matching.length === 0
                        ? t("web.admin.tv.builder.sources.typeToFind")
                        : shows.length + matching.length === 0
                          ? t("web.admin.tv.builder.sources.noneFound")
                          : ""}
              </span>
              <a
                href={NEW_SYNCED_COLLECTION_HREF}
                target="_blank"
                rel="noreferrer"
                className={cn(
                  "text-foreground inline-flex items-center gap-1 underline underline-offset-2",
                  TOUCH_HIT_AREA,
                )}
              >
                {t("web.admin.tv.builder.sources.newSynced")}
                <ExternalLink className="size-3" aria-hidden="true" />
                <span className="sr-only">{t("web.admin.tv.builder.opensNewTab")}</span>
              </a>
            </div>
          </div>
        ) : null}
      </div>
      {read.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          {t("web.admin.tv.collections.loadFailed")}
          <Button type="button" variant="outline" size="sm" onClick={() => void read.refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      ) : null}
      <ChannelSourcePicks
        draft={draft}
        onChange={onChange}
        seriesTitle={(id, index) =>
          titles[id] ?? stored[index]?.data ?? t("web.admin.tv.rule.series.unknown", { id })
        }
        collectionOf={(id) => {
          const collection = byId.get(id);
          return {
            name: collection?.title ?? t("web.admin.tv.rule.collection.unknown", { id }),
            note:
              collection && !usableAsSource(collection)
                ? t("web.admin.tv.builder.sources.unusable")
                : collection
                  ? collectionTypeLabel(collection)
                  : t("web.admin.tv.rule.collection.label"),
          };
        }}
      />
    </div>
  );
}

export function ChannelSourcePicks({
  draft,
  onChange,
  seriesTitle,
  collectionOf,
  seasons,
}: {
  draft: RuleDraft;
  onChange: (next: RuleDraft) => void;
  seriesTitle: (id: string, index: number) => string;
  collectionOf: (id: string) => { name: string; note: string };
  seasons?: React.ComponentProps<typeof SeasonPicker>["lookup"];
}) {
  const t = useT();
  const refusalId = useId();
  // No title is in two shows: "all of these" says something only of a collection.
  // Shows alone that are still set to it play nothing, so it stays to be changed.
  const several =
    (draft.collectionIds.length > 0 || draft.sourcesMatch === "all") &&
    draft.collectionIds.length + draft.seriesIds.length > 1;

  return (
    <>
      {draft.seriesIds.length + draft.collectionIds.length > 0 ? (
        <ul
          aria-label={t("web.admin.tv.builder.sources.picked")}
          className="border-border divide-border max-w-xl divide-y rounded-xl border"
        >
          {draft.seriesIds.map((id, index) => {
            const name = seriesTitle(id, index);
            return (
              <PickedRow
                key={id}
                icon={Tv}
                name={name}
                note={t("web.admin.tv.builder.sources.show")}
                onRemove={() => {
                  const { [id]: _gone, ...seasons } = draft.seasons;
                  onChange({
                    ...draft,
                    seriesIds: draft.seriesIds.filter((other) => other !== id),
                    seasons,
                  });
                }}
              >
                {/* Kept, and not shown, while the channel plays movies alone. */}
                {draft.filter.media_scope === "movie" ? null : (
                  <SeasonPicker
                    seriesId={id}
                    lookup={seasons}
                    name={name}
                    value={draft.seasons[id] ?? []}
                    onChange={(seasons) =>
                      onChange({ ...draft, seasons: { ...draft.seasons, [id]: seasons } })
                    }
                  />
                )}
              </PickedRow>
            );
          })}
          {draft.collectionIds.map((id) => {
            const collection = collectionOf(id);
            return (
              <PickedRow
                key={id}
                icon={Layers}
                name={collection.name}
                note={collection.note}
                onRemove={() =>
                  onChange({
                    ...draft,
                    collectionIds: draft.collectionIds.filter((other) => other !== id),
                  })
                }
              />
            );
          })}
        </ul>
      ) : null}
      {several ? (
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <span id={`${refusalId}-match`}>{t("web.admin.tv.builder.sources.matchLabel")}</span>
          <Select
            value={draft.sourcesMatch}
            onValueChange={(next) =>
              onChange({ ...draft, sourcesMatch: next === "all" ? "all" : "any" })
            }
          >
            <SelectTrigger aria-labelledby={`${refusalId}-match`} className="h-9 w-auto gap-1.5">
              <SelectValue />
            </SelectTrigger>
            <SelectContent className={TOUCH_TARGETS}>
              <SelectItem value="any">{t("web.admin.tv.builder.sources.matchAny")}</SelectItem>
              <SelectItem value="all">{t("web.admin.tv.builder.sources.matchAll")}</SelectItem>
            </SelectContent>
          </Select>
        </div>
      ) : null}
    </>
  );
}
