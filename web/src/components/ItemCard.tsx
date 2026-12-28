import { memo, useRef } from "react";
import { numberText, useAppLanguage, useT, type MessageKey, type Translate } from "@/i18n";
import { Check, Layers } from "lucide-react";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import MediaCardArtwork, {
  MEDIA_CARD_CAPTION_CLASS,
  MEDIA_CARD_META_CLASS,
  MEDIA_CARD_TITLE_CLASS,
} from "@/components/MediaCardArtwork";
import type { BrowseItem } from "@/api/types";
import { useDateTimeFormat } from "@/hooks/useDateTimeFormat";
import { useTimeAgo } from "@/hooks/useTimeAgo";
import MediaItemMenu from "@/components/MediaItemMenu";
import { homeDismissalForCard } from "@/hooks/queries/homeDismissals";
import { BookFormatIcons, BOOK_CARD_META_CLASS, bookCardStatus } from "@/components/BookCardLine";
import CardOverlays from "@/components/overlays/CardOverlays";
import { overlayDataFromBrowseItem, type CardOverlayPrefs } from "@/lib/overlays";
import { buildEpisodeCardLabels, episodeName } from "@/lib/episodeCardLabels";
import { formatDate as formatPreferredDate } from "@/lib/datetime";
import { formatCardRuntime } from "@/lib/cardRuntime";
import { formatBitrate } from "@/lib/mediaFormat";
import { formatOutOfTen, formatPercent } from "@/components/ratings/ratings";
import { buildItemHref, cardPlay } from "@/lib/mediaNavigation";
import { joinList } from "@/lib/appLocale";
import CardPlayOverlay from "@/components/CardPlayOverlay";
import WatchProgressBar from "@/components/WatchProgressBar";
import type { CardQuickActionMode } from "@/lib/cardQuickActions";

function formatDate(value?: string | null) {
  if (!value) {
    return null;
  }
  return formatPreferredDate(value, "medium") || null;
}

// A rating reads the same as on the title page: its source's mark, then the
// score on the source's own scale ("IMDb 8.1", "RT 93%").
function ratingLabel(mark: string, score: string | null) {
  return score != null ? (
    <>
      <span className="not-uppercase">{mark}</span> {score}
    </>
  ) : null;
}

function outOfTen(value?: number | null) {
  return value != null ? formatOutOfTen(value) : null;
}

function percent(value?: number | null) {
  return value != null ? formatPercent(value) : null;
}

function formatProgress(t: Translate, ratio?: number | null) {
  if (ratio == null) {
    return null;
  }
  return t("web.common.format.percent", {
    percent: numberText(Math.round(Math.max(0, Math.min(1, ratio)) * 100)),
  });
}

// mangaCountChipLabel returns the top-right poster chip label for a manga
// browse item, or null when the item is not manga or has no counts. The server
// sends distinct volumes (manga_volume_count) and loose un-volumed chapters
// (manga_chapter_count) separately. Labels are abbreviated ("12 Vol · 3 Ch")
// so the chip fits narrow cards without occluding the cover; the detail page
// carries the spelled-out counts. Strictly manga-gated so no other card type
// renders it.
function mangaCountChipLabel(t: Translate, item: BrowseItem): string | null {
  if (item.type !== "manga") {
    return null;
  }
  const volumes = item.manga_volume_count ?? 0;
  const chapters = item.manga_chapter_count ?? 0;
  const parts: string[] = [];
  if (volumes > 0) {
    parts.push(t("web.item.card.mangaVolumes", { count: volumes }));
  }
  if (chapters > 0) {
    parts.push(t("web.item.card.mangaChapters", { count: chapters }));
  }
  return parts.length > 0 ? parts.join(" · ") : null;
}

const MANGA_STATUS_LABELS: Partial<Record<string, MessageKey>> = {
  Ongoing: "web.item.card.mangaStatus.ongoing",
  Completed: "web.item.card.mangaStatus.completed",
  Hiatus: "web.item.card.mangaStatus.hiatus",
  Cancelled: "web.item.card.mangaStatus.cancelled",
  Upcoming: "web.item.card.mangaStatus.upcoming",
};

// mangaStatusChip returns the top-left publication-status pill for a manga
// browse card (color-coded), or null when the item is not manga or has no
// status. Strictly manga-gated so no other card type renders it.
function mangaStatusChip(t: Translate, item: BrowseItem): { label: string; tone: string } | null {
  if (item.type !== "manga") {
    return null;
  }
  const status = item.show_status?.trim();
  if (!status) {
    return null;
  }
  const tone =
    {
      Ongoing: "text-emerald-200 border-emerald-400/30",
      Completed: "text-sky-200 border-sky-400/30",
      Hiatus: "text-amber-200 border-amber-400/30",
      Cancelled: "text-red-300 border-red-400/30",
      Upcoming: "text-violet-200 border-violet-400/30",
    }[status] ?? "text-foreground border-white/15";
  // The server sends one stable English value per status; an unknown value shows as sent.
  const labelKey = MANGA_STATUS_LABELS[status];
  return { label: labelKey ? t(labelKey) : status, tone };
}

/** An audiobook the profile is partway through: its position and length. */
function audiobookProgress(item: BrowseItem): { position: number; duration: number } | null {
  if (item.type !== "audiobook" || item.user_state?.played) return null;
  const position = item.position_seconds ?? 0;
  const duration = item.duration_seconds ?? 0;
  return position > 0 && duration > 0 ? { position, duration } : null;
}

/**
 * An audiobook card's resting detail line, in the card's short runtime format
 * ("3h 36m") so it fits a narrow card: the time left while the profile is
 * partway through, else the book's length; the year when neither is known.
 */
function audiobookStatusLabel(t: Translate, item: BrowseItem): string | null {
  const progress = audiobookProgress(item);
  if (progress) {
    const leftMinutes = Math.max(1, Math.round((progress.duration - progress.position) / 60));
    const left = formatCardRuntime(t, leftMinutes);
    return left ? t("web.audiobooks.duration.left", { duration: left }) : null;
  }
  return formatCardRuntime(t, item.runtime);
}

/** "Added 3 minutes ago", counting up while the card stays on screen. */
function AddedAgo({ addedAt, fallback }: { addedAt: string; fallback: string | null }) {
  return <>{useTimeAgo(addedAt) ?? fallback}</>;
}

function SortMeta({ item, sortField }: { item: BrowseItem; sortField?: string }) {
  // Dates and bitrates come from plain helpers; follow language and format changes.
  useAppLanguage();
  useDateTimeFormat();
  const t = useT();
  // An untitled episode shows its code in the title line, not here.
  const episodeLabels = buildEpisodeCardLabels(item);
  const defaultLabel = [
    item.year ? numberText(item.year) : "",
    item.type === "series" ? t("web.item.card.series") : "",
  ]
    .filter(Boolean)
    .join(" · ");
  // A book's line never falls back to the year: its editions have years of their own.
  const restingLabel = item.book
    ? bookCardStatus(t, item.book)
    : (item.type === "audiobook" && audiobookStatusLabel(t, item)) || defaultLabel;

  switch (sortField) {
    case "added_at":
    case "recently_added":
      return item.added_at ? (
        <AddedAgo addedAt={item.added_at} fallback={restingLabel} />
      ) : (
        <>{restingLabel}</>
      );
    case "title":
      if (episodeLabels?.episodeTitle) {
        return <>{episodeLabels.episodeCode}</>;
      }
      return <>{restingLabel}</>;
    case "year":
      return <>{item.year ? numberText(item.year) : restingLabel}</>;
    case "content_rating":
      return <>{item.content_rating || restingLabel}</>;
    case "runtime":
      return (
        <>
          {formatCardRuntime(t, item.sort_metrics?.runtime_minutes ?? item.runtime) ?? restingLabel}
        </>
      );
    case "rating_imdb":
      return ratingLabel("IMDb", outOfTen(item.rating_imdb)) ?? <>{restingLabel}</>;
    case "rating_tmdb":
      return ratingLabel("TMDB", outOfTen(item.rating_tmdb)) ?? <>{restingLabel}</>;
    case "rating_rt_critic":
      return ratingLabel("RT", percent(item.rating_rt_critic)) ?? <>{restingLabel}</>;
    case "rating_rt_audience":
      return (
        ratingLabel(t("web.item.card.rtAudience"), percent(item.rating_rt_audience)) ?? (
          <>{restingLabel}</>
        )
      );
    case "release_date":
      return (
        <>{formatDate(item.sort_metrics?.release_date ?? item.release_date) ?? restingLabel}</>
      );
    case "last_air_date":
      return <>{formatDate(item.last_air_date) ?? restingLabel}</>;
    case "resolution":
      return (
        <>{item.sort_metrics?.resolution || item.overlay_summary?.resolution || restingLabel}</>
      );
    case "bitrate":
      return <>{formatBitrate(item.sort_metrics?.bitrate_kbps ?? undefined) || restingLabel}</>;
    case "progress":
      return <>{formatProgress(t, item.sort_metrics?.progress_ratio) ?? restingLabel}</>;
    case "date_viewed":
      return <>{formatDate(item.sort_metrics?.viewed_at) ?? restingLabel}</>;
    case "plays": {
      const plays = item.sort_metrics?.play_count;
      return <>{plays != null ? numberText(plays) : restingLabel}</>;
    }
    case "author":
      return <>{item.sort_metrics?.author || restingLabel}</>;
    case "narrator":
      return <>{item.sort_metrics?.narrator || restingLabel}</>;
    case "series":
      return <>{item.sort_metrics?.series_name || restingLabel}</>;
    default:
      if (episodeLabels?.episodeTitle) {
        return <>{episodeLabels.episodeCode}</>;
      }
      return <>{restingLabel}</>;
  }
}

// Memoized: a grid renders again on every row scrolled past and on every live
// refresh, with a hundred or more cards mounted.
export default memo(function ItemCard({
  item,
  libraryId,
  sortField,
  overlayPrefs,
  quickActionMode = "none",
  narrowPosterActions = false,
  selectionMode = false,
  selected = false,
  onToggleSelect,
}: {
  item: BrowseItem;
  libraryId?: number;
  sortField?: string;
  overlayPrefs?: CardOverlayPrefs | null;
  quickActionMode?: CardQuickActionMode;
  narrowPosterActions?: boolean;
  selectionMode?: boolean;
  selected?: boolean;
  onToggleSelect?: (item: BrowseItem) => void;
}) {
  const t = useT();
  const itemHref = buildItemHref({ contentId: item.content_id, libraryId });
  const episodeLabels = buildEpisodeCardLabels(item);
  const selectTitle = episodeName(t, item.episode_number, item.title);
  const displayTitle = episodeLabels ? episodeLabels.seriesTitle : item.title;
  const headingHref =
    item.type === "episode" && item.series_id
      ? buildItemHref({ contentId: item.series_id, libraryId })
      : itemHref;
  const headingType = headingHref === itemHref ? item.type : "series";
  const mangaCountLabel = mangaCountChipLabel(t, item);
  const listening = audiobookProgress(item);
  const progress =
    item.book?.progress_ratio ?? (listening && listening.position / listening.duration);
  const play = cardPlay(item);
  // A book's card names its author, unless the listing is sorted by author and
  // the detail line already does.
  const authorLine =
    (item.type === "book" || item.type === "audiobook") &&
    sortField !== "author" &&
    item.authors?.length
      ? joinList(item.authors)
      : null;
  const mangaStatus = mangaStatusChip(t, item);
  const cardRef = useRef<HTMLDivElement>(null);

  return (
    <div ref={cardRef} className="media-card media-card-longpress group/card">
      <div className="group/media relative">
        <ViewTransitionLink
          to={itemHref}
          prefetchOn={selectionMode ? "press" : "intent"}
          itemType={item.type}
          aria-label={displayTitle}
          className="block overflow-hidden rounded-xl"
        >
          <MediaCardArtwork
            src={item.poster_url}
            alt={displayTitle}
            mediaType={item.type}
            thumbhash={item.poster_thumbhash}
            scrim="background"
            lazy
          >
            {item.status === "pending" && (
              // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
              <span className="glass-subtle text-foreground absolute top-2.5 left-2.5 rounded-full border border-white/15 px-2.5 py-1 text-[0.625rem] font-semibold tracking-[0.14em] uppercase">
                {t("web.item.card.statusScanning")}
              </span>
            )}
            {item.status === "unmatched" && (
              // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
              <span className="glass-subtle absolute top-2.5 left-2.5 rounded-full border border-red-500/25 px-2.5 py-1 text-[0.625rem] font-semibold tracking-[0.14em] text-red-300 uppercase">
                {t("web.item.card.statusUnmatched")}
              </span>
            )}
            {item.status === "ambiguous" && (
              // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
              <span className="glass-subtle absolute top-2.5 left-2.5 rounded-full border border-amber-500/25 px-2.5 py-1 text-[0.625rem] font-semibold tracking-[0.14em] text-amber-200 uppercase">
                {t("web.item.card.statusAmbiguous")}
              </span>
            )}
            {/* Manga cards carry purpose-built status/count chips in both top
                corners; generic overlays would render underneath them. */}
            {item.status === "matched" && item.type !== "manga" && (
              <CardOverlays
                data={overlayPrefs ? overlayDataFromBrowseItem(item) : null}
                prefs={overlayPrefs}
                userState={item.user_state}
                hasProgressBar={progress != null}
              />
            )}
            {progress != null && <WatchProgressBar percent={progress * 100} />}
            {(mangaStatus || mangaCountLabel) && (
              /* One shared row so the two chips split the card width and
                 truncate instead of overlapping on narrow cards. Left to right
                 in every language, like the rest of the artwork's corners. */
              <div
                dir="ltr"
                className="pointer-events-none absolute inset-x-2.5 top-2.5 flex items-start justify-between gap-1.5"
              >
                {mangaStatus ? (
                  <span
                    className={`glass-chip min-w-0 truncate rounded-full border px-2.5 py-1 text-[0.625rem] font-semibold tracking-[0.14em] uppercase ${mangaStatus.tone}`}
                  >
                    {mangaStatus.label}
                  </span>
                ) : (
                  <span />
                )}
                {mangaCountLabel && (
                  <span className="glass-chip text-foreground inline-flex min-w-0 items-center gap-1 rounded-full border border-white/15 px-2.5 py-1 text-[0.625rem] font-semibold tracking-[0.14em] uppercase">
                    <Layers className="size-3 shrink-0" />
                    <span className="truncate">{mangaCountLabel}</span>
                  </span>
                )}
              </div>
            )}
          </MediaCardArtwork>
        </ViewTransitionLink>
        {!selectionMode && play ? (
          <CardPlayOverlay {...play} title={displayTitle} libraryId={libraryId} />
        ) : null}
        {selectionMode && onToggleSelect && (
          <button
            type="button"
            aria-label={
              selected
                ? t("web.item.card.deselect", { title: selectTitle })
                : t("web.item.card.select", { title: selectTitle })
            }
            aria-pressed={selected}
            onClick={(event) => {
              event.preventDefault();
              event.stopPropagation();
              onToggleSelect(item);
            }}
            onPointerDown={(event) => {
              event.preventDefault();
              event.stopPropagation();
            }}
            // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
            className="absolute top-2.5 left-2.5 z-20 inline-flex size-8 items-center justify-center rounded-full border border-white/20 bg-black/55 text-white shadow-sm backdrop-blur-sm transition-colors hover:bg-black/70"
          >
            <span
              className={`flex size-4 items-center justify-center rounded-full border ${
                selected ? "border-primary bg-primary text-primary-foreground" : "border-white/70"
              }`}
            >
              {selected && <Check className="size-3" />}
            </span>
          </button>
        )}
        <MediaItemMenu
          contentId={item.content_id}
          editionId={item.type === "book" ? item.play_content_id : undefined}
          mediaType={item.type}
          libraryId={libraryId}
          userState={item.user_state}
          variant="poster"
          narrowPosterActions={narrowPosterActions}
          quickActionMode={quickActionMode}
          longPressRef={cardRef}
          itemTitle={displayTitle}
          dismissAction={homeDismissalForCard(item)}
        />
      </div>
      <div className={MEDIA_CARD_CAPTION_CLASS}>
        <ViewTransitionLink
          to={headingHref}
          itemType={headingType}
          dir="auto"
          className={MEDIA_CARD_TITLE_CLASS}
        >
          {displayTitle}
        </ViewTransitionLink>
        {authorLine ? (
          <ViewTransitionLink
            to={itemHref}
            itemType={item.type}
            dir="auto"
            className="bidi-text text-muted-foreground mt-0.5 block truncate text-[0.75rem] hover:underline"
          >
            {authorLine}
          </ViewTransitionLink>
        ) : null}
        {episodeLabels ? (
          <ViewTransitionLink
            to={itemHref}
            itemType={item.type}
            dir="auto"
            className="bidi-text text-muted-foreground mt-1 block truncate text-[0.75rem] font-medium hover:underline"
          >
            {episodeLabels.episodeTitle ?? episodeLabels.episodeCode}
          </ViewTransitionLink>
        ) : null}
        <ViewTransitionLink
          to={itemHref}
          itemType={item.type}
          className={item.book ? BOOK_CARD_META_CLASS : MEDIA_CARD_META_CLASS}
        >
          {item.book ? (
            <>
              <BookFormatIcons formats={item.book.formats} />
              <span className="truncate">
                <SortMeta item={item} sortField={sortField} />
              </span>
            </>
          ) : (
            <SortMeta item={item} sortField={sortField} />
          )}
        </ViewTransitionLink>
      </div>
    </div>
  );
});
