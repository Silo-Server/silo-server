// The arranger's season, Specials and episode rows, and its virtualized episode list.
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { useVirtualizer } from "@tanstack/react-virtual";
import { CSS } from "@dnd-kit/utilities";
import { FileVideo, GripVertical, Pencil, Scissors, Sparkles, Trash2 } from "lucide-react";
import { Input } from "@/components/ui/input";
import { type CustomSeasonEpisode } from "@/hooks/queries/episodeOrder";
import { useFinePointer } from "@/hooks/useFinePointer";
import { useMotionSafeSortable } from "@/hooks/useSortableList";
import { useT } from "@/i18n";
import { episodeName, formatEpisodeCode } from "@/lib/episodeCardLabels";
import { seasonDisplayName } from "@/lib/seasonLabels";
import { cn } from "@/lib/utils";

import { SPECIALS, type ArrangedSeason } from "@/lib/arrangeSeasons";

/**
 * A poster or still that leaves its frame empty when it fails to load, as
 * PosterTile does, instead of the browser's broken-image icon.
 */
export function ArtworkImg({
  src,
  className,
  lazy = true,
}: {
  src: string | undefined;
  className?: string;
  lazy?: boolean;
}) {
  const [failedUrl, setFailedUrl] = useState<string | null>(null);
  if (!src || src === failedUrl) return null;
  return (
    <img
      src={src}
      alt=""
      loading={lazy ? "lazy" : undefined}
      decoding="async"
      onError={() => setFailedUrl(src)}
      className={className}
    />
  );
}

/**
 * Row actions show on hover with a fine pointer. On touch, where nothing
 * hovers, they stay in view as buttons of at least 44 px at the row's end.
 */
const hoverRevealClass = "opacity-0 transition-opacity group-hover:opacity-100";
const touchActionClass =
  "text-muted-foreground hover:text-foreground grid size-11 shrink-0 place-items-center rounded-lg";

/**
 * The episodes of one season, of which only the rows in view are mounted: a
 * long season (One Piece, Bleach on TMDB) would otherwise render hundreds of
 * sortable rows on every pointer move of a drag.
 */
export function VirtualEpisodeList({
  keys,
  scrollElement,
  renderRow,
}: {
  keys: string[];
  scrollElement: () => HTMLElement | null;
  renderRow: (key: string, index: number) => ReactNode;
}) {
  const listRef = useRef<HTMLUListElement>(null);
  const [offset, setOffset] = useState(0);
  // The scroll element can still be detached when the list mounts (the
  // arranger remounts in its dialog on a start over), so it is looked up
  // again a frame later; finding it renders the list, and the virtualizer
  // reads the scroll element on every render.
  const [scroller, setScroller] = useState<HTMLElement | null>(null);
  useLayoutEffect(() => {
    const found = scrollElement();
    if (found) {
      setScroller(found);
      return;
    }
    const frame = requestAnimationFrame(() => setScroller(scrollElement()));
    return () => cancelAnimationFrame(frame);
  }, [scrollElement]);
  // The list starts below the season details, inside the scroll element.
  useLayoutEffect(() => {
    const list = listRef.current;
    if (!list || !scroller) return;
    // Read live: a resize can move scrolling between the pane and the body.
    const measure = () => {
      const current = scrollElement() ?? scroller;
      setOffset(
        list.getBoundingClientRect().top - current.getBoundingClientRect().top + current.scrollTop,
      );
    };
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(scroller);
    if (list.parentElement) observer.observe(list.parentElement);
    return () => observer.disconnect();
  }, [scroller, scrollElement]);
  const virtualizer = useVirtualizer({
    count: keys.length,
    getScrollElement: scrollElement,
    estimateSize: () => 60,
    overscan: 8,
    scrollMargin: offset,
    getItemKey: (index) => keys[index] ?? index,
  });
  return (
    <ul
      ref={listRef}
      className="surface-panel relative overflow-hidden rounded-2xl"
      style={{ height: virtualizer.getTotalSize() }}
    >
      {virtualizer.getVirtualItems().map((item) => (
        <li
          key={item.key}
          data-index={item.index}
          ref={virtualizer.measureElement}
          className="absolute inset-x-0 top-0"
          style={{ transform: `translateY(${item.start - offset}px)` }}
        >
          {renderRow(keys[item.index] ?? "", item.index)}
        </li>
      ))}
    </ul>
  );
}

export function SeasonRow({
  season,
  name,
  providerTitle,
  posterUrl,
  active,
  editing,
  dropTarget,
  canDelete,
  onSelect,
  onRename,
  onEdit,
  onDelete,
}: {
  season: ArrangedSeason;
  name: string;
  providerTitle?: string;
  posterUrl?: string;
  active: boolean;
  editing: boolean;
  dropTarget: boolean;
  canDelete: boolean;
  onSelect: () => void;
  onRename: (title: string) => void;
  onEdit: (on: boolean) => void;
  onDelete: () => void;
}) {
  const t = useT();
  const fine = useFinePointer(true);
  const { attributes, listeners, setNodeRef, transform, transition, isDragging, isOver } =
    useMotionSafeSortable({
      id: `season:${season.id}`,
    });
  // Escape leaves the name field as it was when editing began; Escape and
  // Enter both hand focus back to the Rename button.
  const renameButton = useRef<HTMLButtonElement>(null);
  const cancelRename = useRef(false);
  const refocusRename = useRef(false);
  useEffect(() => {
    if (editing || !refocusRename.current) return;
    refocusRename.current = false;
    renameButton.current?.focus();
  }, [editing]);
  const actionClass = fine ? "text-muted-foreground hover:text-foreground p-1.5" : touchActionClass;
  return (
    <li
      ref={setNodeRef}
      style={{ transform: CSS.Transform.toString(transform), transition }}
      className={cn(
        "group flex items-center gap-1.5 rounded-lg border border-transparent px-1.5 py-1.5 transition-colors",
        active ? "bg-primary/10 border-primary/30" : "hover:bg-accent/50",
        dropTarget && "border-border border-dashed",
        dropTarget && isOver && "border-primary bg-primary/15",
        isDragging && "opacity-60",
      )}
    >
      <button
        type="button"
        className="text-muted-foreground/60 hover:text-foreground cursor-grab touch-none p-1"
        aria-label={t("web.item.arrangeSeasons.drag", { name })}
        {...attributes}
        {...listeners}
      >
        <GripVertical className="size-4" aria-hidden="true" />
      </button>
      {editing ? (
        <Input
          autoFocus
          defaultValue={season.title}
          placeholder={providerTitle || name}
          className="h-8 flex-1 text-sm"
          // Escape leaves the field here; the dialog must not close on it.
          data-escape-local
          onBlur={(e) => {
            if (!cancelRename.current) onRename(e.target.value.trim());
            cancelRename.current = false;
            onEdit(false);
          }}
          onKeyDown={(e) => {
            if (e.key !== "Enter" && e.key !== "Escape") return;
            cancelRename.current = e.key === "Escape";
            refocusRename.current = true;
            e.currentTarget.blur();
          }}
        />
      ) : (
        <button
          type="button"
          onClick={onSelect}
          className="flex min-w-0 flex-1 items-center gap-2.5 text-start"
        >
          <span className="bg-surface border-border/60 h-12 w-8 shrink-0 overflow-hidden rounded-md border">
            <ArtworkImg src={posterUrl} className="h-full w-full object-cover" />
          </span>
          <span className="min-w-0 flex-1">
            <span className="block text-sm leading-snug font-medium text-pretty">{name}</span>
            <span className="text-muted-foreground block text-xs">
              {t("web.item.arrangeSeasons.episodeCount", { count: season.episodeKeys.length })}
            </span>
          </span>
        </button>
      )}
      {!editing && (
        <div className={cn("flex", fine && ["focus-within:opacity-100", hoverRevealClass])}>
          <button
            ref={renameButton}
            type="button"
            onClick={() => onEdit(true)}
            className={actionClass}
            aria-label={t("web.item.arrangeSeasons.rename")}
          >
            <Pencil className="size-3.5" aria-hidden="true" />
          </button>
          {canDelete && (
            <button
              type="button"
              onClick={onDelete}
              className={cn(actionClass, "hover:text-red-400")}
              aria-label={t("web.item.arrangeSeasons.delete")}
            >
              <Trash2 className="size-3.5" aria-hidden="true" />
            </button>
          )}
        </div>
      )}
    </li>
  );
}

export function SpecialsRow({
  count,
  active,
  dropTarget,
  onSelect,
}: {
  count: number;
  active: boolean;
  dropTarget: boolean;
  onSelect: () => void;
}) {
  const t = useT();
  const { setNodeRef, isOver } = useMotionSafeSortable({
    id: `season:${SPECIALS}`,
    disabled: { draggable: true },
  });
  return (
    <button
      ref={setNodeRef}
      type="button"
      onClick={onSelect}
      className={cn(
        "flex w-full items-center gap-2 rounded-lg border border-transparent px-3 py-2 text-start",
        active ? "bg-primary/10 border-primary/30" : "hover:bg-accent/50",
        dropTarget && "border-border border-dashed",
        dropTarget && isOver && "border-primary bg-primary/15",
      )}
    >
      <div className="min-w-0 flex-1">
        <div className="text-sm font-medium">{seasonDisplayName(0)}</div>
        <div className="text-muted-foreground text-xs">
          {t("web.item.arrangeSeasons.specialsMeta", { count })}
        </div>
      </div>
    </button>
  );
}

export function EpisodeRow({
  episode,
  provider,
  season,
  number,
  selected,
  onToggle,
  onSplit,
}: {
  episode: CustomSeasonEpisode;
  provider: string;
  /** The season the episode is in, as arranged: 0 for Specials. */
  season: number;
  number: number;
  selected: boolean;
  onToggle: (shift: boolean) => void;
  onSplit?: () => void;
}) {
  const t = useT();
  const title = episodeName(t, episode.provider_episode, episode.title);
  const fine = useFinePointer(true);
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } =
    useMotionSafeSortable({
      id: `ep:${episode.key}`,
    });
  return (
    <div
      ref={setNodeRef}
      style={{ transform: CSS.Transform.toString(transform), transition }}
      className={cn(
        "group border-border/40 relative flex items-center gap-3 border-b px-3 py-2",
        selected && "bg-primary/8",
        isDragging && "opacity-0",
      )}
    >
      <input
        type="checkbox"
        checked={selected}
        onChange={() => undefined}
        onClick={(ev) => onToggle(ev.shiftKey)}
        className="size-4 shrink-0"
        style={{ accentColor: "var(--primary)" }}
        aria-label={t("web.item.arrangeSeasons.select", { title })}
      />
      <button
        type="button"
        className="text-muted-foreground/50 hover:text-foreground cursor-grab touch-none"
        aria-label={t("web.item.arrangeSeasons.drag", { name: title })}
        {...attributes}
        {...listeners}
      >
        <GripVertical className="size-4" aria-hidden="true" />
      </button>
      <EpisodeSummary episode={episode} provider={provider} season={season} number={number} />
      {onSplit && !fine && (
        <button
          type="button"
          onClick={onSplit}
          className={touchActionClass}
          aria-label={t("web.item.arrangeSeasons.splitTitle")}
        >
          <Scissors className="size-4" aria-hidden="true" />
        </button>
      )}
      {onSplit && fine && (
        <button
          type="button"
          onClick={onSplit}
          className={cn(
            "bg-surface border-border text-muted-foreground hover:text-foreground absolute end-3 top-1/2 flex -translate-y-1/2 items-center gap-1 rounded-md border px-2 py-1 text-xs shadow-sm focus-visible:opacity-100",
            hoverRevealClass,
          )}
          title={t("web.item.arrangeSeasons.splitTitle")}
        >
          <Scissors className="size-3.5" aria-hidden="true" />
          {t("web.item.arrangeSeasons.splitHere")}
        </button>
      )}
    </div>
  );
}

/**
 * An episode's number, still, title and code, with its file. The code is the
 * one the layout gives it; where the provider numbers it otherwise, its code
 * there follows (S01E13 from TVDB S02E01).
 */
export function EpisodeSummary({
  episode,
  provider,
  season,
  number,
}: {
  episode: CustomSeasonEpisode;
  provider: string;
  /** The season the layout puts the episode in. */
  season: number;
  /** The episode's number in that season. */
  number: number;
}) {
  const t = useT();
  const code = formatEpisodeCode(season, number);
  const providerCode = formatEpisodeCode(episode.provider_season, episode.provider_episode);
  const year = episode.air_date?.slice(0, 4);
  return (
    <>
      <span className="text-muted-foreground w-8 shrink-0 text-center text-sm font-semibold tabular-nums">
        {number}
      </span>
      <span className="bg-muted/50 hidden h-11 w-[78px] shrink-0 overflow-hidden rounded-md sm:block">
        <ArtworkImg src={episode.still_url} className="h-full w-full object-cover" />
      </span>
      <div className="min-w-0 flex-1">
        <div className="flex min-w-0 items-center gap-2">
          <span className="truncate text-sm font-medium">
            {episodeName(t, episode.provider_episode, episode.title)}
          </span>
          {episode.placed_automatically && (
            <span className="bg-primary/15 text-primary flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 text-[0.625rem] font-medium">
              <Sparkles className="size-3" aria-hidden="true" />
              {t("web.item.arrangeSeasons.placedAutomatically")}
            </span>
          )}
        </div>
        <div className="text-muted-foreground flex min-w-0 items-center gap-1.5 text-xs">
          {code === providerCode ? (
            <span className="shrink-0 font-mono">{[provider, code].join(" ")}</span>
          ) : (
            <>
              <span className="text-foreground shrink-0 font-mono">{code}</span>
              <span className="truncate">
                {t("web.item.arrangeSeasons.fromCode", {
                  provider,
                  episode: providerCode,
                  mono: (chunks) => <span className="font-mono">{chunks}</span>,
                })}
              </span>
            </>
          )}
          {year && <span className="shrink-0">{year}</span>}
        </div>
        {episode.file ? (
          <div
            className="text-muted-foreground flex min-w-0 items-center gap-1 font-mono text-[0.6875rem]"
            title={episode.file}
          >
            <FileVideo className="size-3 shrink-0" aria-hidden="true" />
            <span className="truncate">{episode.file}</span>
          </div>
        ) : (
          <div className="text-muted-foreground text-xs italic">
            {t("web.item.arrangeSeasons.noFile")}
          </div>
        )}
      </div>
    </>
  );
}
