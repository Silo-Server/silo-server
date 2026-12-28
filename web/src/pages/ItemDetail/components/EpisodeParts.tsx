import { useState, type KeyboardEvent } from "react";
import type { EpisodeListItem, SpannedEpisode } from "@/api/types";
import { codeNumber, useT } from "@/i18n";
import { readingArrowKey } from "@/lib/direction";
import { episodeName } from "@/lib/episodeCardLabels";
import { cn } from "@/lib/utils";
import DetailOverview from "./DetailOverview";
import { hasMachineTranslation } from "./machineTranslation";

/**
 * The description of a multi-episode video whose episodes are described
 * differently: a tab per episode above one description, so the page keeps its
 * height however many episodes the video holds. Wide screens name the episode
 * in its tab; narrow ones show the code alone and the title above the text.
 */
export default function EpisodeParts({
  episode,
  initialPartId,
  hideOverviews,
  detailHidden = hideOverviews,
  onRevealOverview,
  clamp,
  detailOverview,
  translating,
  onTranslate,
  machineTranslated,
}: {
  episode: EpisodeListItem;
  initialPartId?: string;
  /** Spoiler protection for the episodes' descriptions. */
  hideOverviews: boolean;
  /**
   * Spoiler protection for the linked episode, which can show the series
   * description (it reveals nothing about the episode) when that episode
   * has none of its own.
   */
  detailHidden?: boolean;
  onRevealOverview?: () => void;
  clamp?: boolean;
  /**
   * The description the page resolved for the linked episode: its on-view
   * translation, or the series description when the episode has none.
   */
  detailOverview?: string;
  /** The linked episode's translation state, as the plain description shows it. */
  translating?: boolean;
  onTranslate?: () => void;
  machineTranslated?: boolean;
}) {
  const t = useT();
  const parts: SpannedEpisode[] = [episode, ...(episode.spanned_episodes ?? [])];
  const detailId = initialPartId ?? episode.content_id;
  const [selectedId, setSelectedId] = useState(detailId);
  const selected = parts.find((part) => part.content_id === selectedId) ?? episode;
  const isDetail = selected.content_id === detailId;
  const overview = isDetail ? (detailOverview ?? selected.overview) : selected.overview;
  const titleOf = (part: (typeof parts)[number]) => episodeName(t, part.episode_number, part.title);
  const spokenTitleOf = (part: (typeof parts)[number]) => {
    const title = titleOf(part);
    return episode.season_number === 0
      ? t("web.detail.episodes.spokenSpecialTitled", { episode: part.episode_number, title })
      : t("web.detail.episodes.spokenTitled", {
          season: episode.season_number,
          episode: part.episode_number,
          title,
        });
  };
  const panelId = `episode-part-${selected.content_id}`;
  const tabId = (part: (typeof parts)[number]) => `episode-part-tab-${part.content_id}`;

  // Arrow keys move between tabs and Home and End jump to the ends; Tab
  // leaves the row from the selected tab.
  function handleKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
    const index = parts.indexOf(selected);
    const key = readingArrowKey(event);
    let next: number | null = null;
    if (key === "ArrowLeft") next = (index - 1 + parts.length) % parts.length;
    else if (key === "ArrowRight") next = (index + 1) % parts.length;
    else if (event.key === "Home") next = 0;
    else if (event.key === "End") next = parts.length - 1;
    const part = next === null ? undefined : parts[next];
    if (!part) return;
    event.preventDefault();
    setSelectedId(part.content_id);
    document.getElementById(tabId(part))?.focus();
  }

  return (
    <div className="mt-3 mb-1 max-w-2xl">
      <div
        role="tablist"
        aria-label={t("web.detail.episodes.partsHeading")}
        className="mb-3 flex gap-2 overflow-x-auto"
        onKeyDown={handleKeyDown}
      >
        {parts.map((part) => {
          const active = part.content_id === selected.content_id;
          return (
            <button
              key={part.content_id}
              id={tabId(part)}
              type="button"
              role="tab"
              tabIndex={active ? 0 : -1}
              aria-selected={active}
              aria-controls={panelId}
              aria-label={spokenTitleOf(part)}
              onClick={() => setSelectedId(part.content_id)}
              className={cn(
                "max-w-64 shrink-0 truncate rounded-full border px-3 py-1 text-xs font-semibold transition-colors",
                active
                  ? "bg-foreground text-background border-transparent"
                  : "border-border text-muted-foreground hover:text-foreground",
              )}
            >
              {t("web.detail.episodes.partCode", { episode: codeNumber(part.episode_number, 2) })}
              <span className="hidden sm:inline">
                <span className="mx-1">{t("web.detail.separator.dot")}</span>
                {titleOf(part)}
              </span>
            </button>
          );
        })}
      </div>
      <div id={panelId} role="tabpanel" tabIndex={0} aria-labelledby={tabId(selected)}>
        <p dir="auto" className="bidi-text text-foreground mb-1 text-sm font-semibold sm:hidden">
          {titleOf(selected)}
        </p>
        {overview ? (
          <DetailOverview
            key={selected.content_id}
            overview={overview}
            clamp={clamp}
            hidden={isDetail ? detailHidden : hideOverviews}
            onReveal={onRevealOverview}
            translating={isDetail && translating}
            onTranslate={isDetail ? onTranslate : undefined}
            machineTranslated={
              isDetail
                ? machineTranslated
                : hasMachineTranslation(selected.machine_translated_fields)
            }
          />
        ) : null}
      </div>
    </div>
  );
}
