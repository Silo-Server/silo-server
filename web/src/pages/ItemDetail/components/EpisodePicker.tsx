import { useEffect, useRef, useState } from "react";
import { Check, ChevronDown, Search } from "lucide-react";
import type { EpisodeListItem } from "@/api/types";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useT } from "@/i18n";
import {
  episodeName,
  episodeOwnTitle,
  formatEpisodeLabel,
  labelsEpisodesByAirDate,
} from "@/lib/episodeCardLabels";
import { cn } from "@/lib/utils";
import {
  EPISODES_PER_PAGE,
  findEpisodes,
  rangeLabel,
  type EpisodeSlide,
} from "../seriesNavigation";

interface Props {
  episodes: EpisodeListItem[];
  slides: EpisodeSlide[];
  page: number;
  onSelect: (row: EpisodeListItem, id: string) => void;
  episodeLabels?: string;
  onPage: (page: number) => void;
  onTarget: () => void;
  targetLabel?: string;
}

export default function EpisodePicker({
  episodes,
  slides,
  page,
  onSelect,
  episodeLabels,
  onPage,
  onTarget,
  targetLabel,
}: Props) {
  const t = useT();
  const [mode, setMode] = useState<"ranges" | "search" | null>(null);
  const [term, setTerm] = useState("");
  const [limit, setLimit] = useState(20);
  const trigger = useRef<HTMLButtonElement>(null);
  const searchButton = useRef<HTMLButtonElement>(null);
  const dated = labelsEpisodesByAirDate(episodeLabels);
  useEffect(() => {
    function shortcut(event: KeyboardEvent) {
      if (
        event.defaultPrevented ||
        event.key !== "/" ||
        event.altKey ||
        event.ctrlKey ||
        event.metaKey ||
        event.isComposing ||
        event.repeat ||
        !(event.target instanceof HTMLElement) ||
        event.target.isContentEditable ||
        event.target.closest(
          'input,textarea,select,[role="textbox"],[role="combobox"],[role="menu"]',
        ) ||
        document.querySelector('[aria-modal="true"],[role="dialog"],[role="alertdialog"]')
      )
        return;
      event.preventDefault();
      searchButton.current?.click();
    }
    const section = searchButton.current?.closest("section");
    section?.addEventListener("keydown", shortcut);
    return () => section?.removeEventListener("keydown", shortcut);
  }, []);
  const matches = mode && term.trim() ? findEpisodes(episodes, term, episodeLabels) : null;
  const latest = episodes.at(-1);
  const name = (row: EpisodeListItem) =>
    formatEpisodeLabel({ ...row, episode_labels: episodeLabels });
  function select(row: EpisodeListItem, id: string) {
    setMode(null);
    onSelect(row, id);
  }
  function open(button: HTMLButtonElement, view: "ranges" | "search") {
    setTerm("");
    setLimit(20);
    trigger.current = button;
    setMode(view);
  }
  return (
    <Dialog
      open={!!mode}
      onOpenChange={(open) => {
        if (!open) setMode(null);
      }}
    >
      <Button
        type="button"
        variant="secondary"
        size="sm"
        className="rounded-full"
        aria-haspopup="dialog"
        onClick={(e) => open(e.currentTarget, "ranges")}
      >
        <span className="max-w-[55vw] truncate">{rangeLabel(slides, page, episodeLabels)}</span>
        <ChevronDown aria-hidden="true" />
      </Button>
      <Button
        type="button"
        ref={searchButton}
        aria-keyshortcuts="/"
        variant="outline"
        size="sm"
        className="rounded-full"
        aria-label={t("web.search.label")}
        aria-haspopup="dialog"
        onClick={(e) => open(e.currentTarget, "search")}
      >
        <Search aria-hidden="true" />
        <span className="hidden lg:inline">{t("web.search.label")}</span>
      </Button>
      <DialogContent
        aria-describedby={undefined}
        className="rounded-2xl p-4 sm:p-6"
        onOpenAutoFocus={(event) => {
          if (mode === "ranges" && event.currentTarget instanceof HTMLElement) {
            event.preventDefault();
            event.currentTarget.querySelector<HTMLButtonElement>('[aria-current="true"]')?.focus();
          }
        }}
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          trigger.current?.focus({ preventScroll: true });
        }}
      >
        <DialogHeader>
          <DialogTitle>{t("web.detail.episodes.heading")}</DialogTitle>
        </DialogHeader>
        <Input
          type="search"
          value={term}
          placeholder={t("web.search.placeholder")}
          aria-label={t("web.search.label")}
          onChange={(event) => {
            setTerm(event.currentTarget.value);
            setLimit(20);
          }}
          onKeyDown={(event) => {
            if (event.key === "Enter" && !event.nativeEvent.isComposing && matches?.[0]) {
              event.preventDefault();
              select(matches[0].row, matches[0].content_id);
            }
          }}
        />
        <div className="flex flex-wrap justify-between gap-2 text-sm">
          {targetLabel && (
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                setMode(null);
                onTarget();
              }}
            >
              {t("web.home.rows.kinds.nextUp")} {targetLabel}
            </Button>
          )}
          {latest && (
            <Button
              variant="ghost"
              size="sm"
              className="h-auto max-w-full flex-wrap whitespace-normal"
              onClick={() => select(latest, latest.content_id)}
            >
              {t("web.notifications.series.sortLatestEpisode")} {name(latest)}
            </Button>
          )}
        </div>
        {matches ? (
          <div className="overlay-scroll max-h-80 overflow-y-auto">
            {!matches.length && (
              <p role="status" className="text-muted-foreground py-4 text-center text-sm">
                {t("web.search.noMatches")}
              </p>
            )}
            {matches.slice(0, limit).map((match) => (
              <button
                key={match.content_id}
                type="button"
                className="hover:bg-accent focus-visible:bg-accent flex w-full items-center gap-3 rounded-lg px-3 py-3 text-start text-sm"
                onClick={() => select(match.row, match.content_id)}
              >
                <span className="text-muted-foreground shrink-0">
                  {formatEpisodeLabel({
                    ...match.row,
                    episode_number: match.episode_number,
                    episode_labels: episodeLabels,
                  })}
                </span>
                {/* Episodes can share an air date, so a date alone doesn't name one. */}
                <span dir="auto">
                  {dated
                    ? episodeName(t, match.episode_number, match.title)
                    : episodeOwnTitle(match.episode_number, match.title)}
                </span>
              </button>
            ))}
            {matches.length > limit && (
              <Button variant="ghost" className="w-full" onClick={() => setLimit(limit + 20)}>
                {t("web.common.ui.loadMore.button")}
              </Button>
            )}
          </div>
        ) : (
          <div
            className={cn(
              "grid gap-2",
              dated
                ? "grid-cols-1 sm:grid-cols-2"
                : "grid-cols-2 min-[380px]:grid-cols-3 sm:grid-cols-4",
            )}
          >
            {Array.from({ length: Math.ceil(slides.length / EPISODES_PER_PAGE) }, (_, index) => {
              const start = index * EPISODES_PER_PAGE;
              const seen = slides
                .slice(start, start + EPISODES_PER_PAGE)
                .every((row) => !("node" in row) && row.user_data?.played);
              return (
                <button
                  key={index}
                  type="button"
                  aria-current={index === page ? "true" : undefined}
                  className={cn(
                    "flex min-h-11 items-center justify-center gap-1 rounded-lg px-1 text-sm font-semibold tabular-nums",
                    index === page
                      ? "bg-primary text-primary-foreground"
                      : "bg-secondary hover:bg-surface-hover",
                  )}
                  onClick={() => {
                    setMode(null);
                    onPage(index);
                  }}
                >
                  {rangeLabel(slides, index, episodeLabels)}
                  {seen && <Check aria-hidden="true" className="size-3.5" />}
                </button>
              );
            })}
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}
