import ViewTransitionLink from "@/components/ViewTransitionLink";
import {
  AIR_DATE_TITLE_SEPARATOR,
  episodeAirDateLabel,
  episodeName,
  episodeOwnTitle,
} from "@/lib/episodeCardLabels";
import { BookOpen, Play } from "lucide-react";
import { Children, memo, useCallback, useRef, type ReactNode } from "react";
import { useLocation } from "react-router";
import type { ItemDetail, SectionItem } from "@/api/types";
import { homeDismissalForCard } from "@/hooks/queries/homeDismissals";
import type { ProgressListEntry } from "@/hooks/queries/progress";
import BookCoverImage from "@/components/BookCoverImage";
import MediaItemMenu from "@/components/MediaItemMenu";
import CardOverlays from "@/components/overlays/CardOverlays";
import { overlayDataFromSectionItem, type CardOverlayPrefs } from "@/lib/overlays";
import { formatListeningTimeLeft } from "@/lib/audiobooks/duration";
import { upcomingBadgeClass, upcomingBadgeLabel } from "@/lib/upcomingEventPresentation";
import { useWatchPlaybackController } from "@/playback/watchPlaybackContext";
import { parseWatchHref } from "@/pages/watchRouteHelpers";
import {
  buildItemHref,
  buildMediaPlayHref,
  cardTarget,
  isVideoWatchHref,
} from "@/lib/mediaNavigation";
import { type EpisodeSpoilerPrefs, useEpisodeSpoilerPrefs } from "@/hooks/useEpisodeSpoilerPrefs";
import { useUICustomization } from "@/hooks/useUICustomization";
import { hasSquareCover } from "@/lib/books";
import {
  carouselCardWidthClasses,
  squareCarouselCardWidthClasses,
  WIDE_CAROUSEL_CARD_WIDTH_CLASSES,
} from "@/lib/uiCustomization";
import CardPlayOverlay from "@/components/CardPlayOverlay";
import type { CardQuickActionMode } from "@/lib/cardQuickActions";
import { isEpisodeStill, isEpisodeUnwatched, SPOILER_IMAGE_CLASS } from "@/lib/episodeSpoilers";
import { cn } from "@/lib/utils";
import { useAppLanguage, useT } from "@/i18n";
import WatchProgressBar from "@/components/WatchProgressBar";

type ContinueWatchingCardProps = (
  | {
      detail: ItemDetail;
      progress: ProgressListEntry;
      sectionItem?: never;
    }
  | {
      sectionItem: SectionItem;
      detail?: never;
      progress?: never;
    }
) & {
  overlayPrefs?: CardOverlayPrefs | null;
  quickActionMode?: CardQuickActionMode;
  libraryId?: number;
  variant?: "wide" | "poster";
  /**
   * The card is in the first row and on screen at first paint: its artwork
   * loads eagerly at high fetch priority.
   */
  priority?: boolean;
};

type ContinueWatchingCardViewProps = ContinueWatchingCardProps & {
  spoilerPrefs: EpisodeSpoilerPrefs;
};

export default function ContinueWatchingCard(props: ContinueWatchingCardProps) {
  const spoilerPrefs = useEpisodeSpoilerPrefs();
  return <ContinueWatchingCardView {...props} spoilerPrefs={spoilerPrefs} />;
}

/**
 * A Continue Watching card whose spoiler preferences come from its row, so a
 * row of cards shares one settings lookup instead of one per card.
 */
export const ContinueWatchingRowCard = memo(function ContinueWatchingRowCard(
  props: ContinueWatchingCardViewProps,
) {
  return <ContinueWatchingCardView {...props} />;
});

function ContinueWatchingCardView({ spoilerPrefs, ...props }: ContinueWatchingCardViewProps) {
  const t = useT();
  // The audiobook time left and the badge come from plain helpers; follow language changes.
  useAppLanguage();
  const location = useLocation();
  const playbackController = useWatchPlaybackController();
  const { cardPresentation } = useUICustomization();
  const cardRef = useRef<HTMLDivElement>(null);
  const card =
    "sectionItem" in props && props.sectionItem
      ? {
          contentId: props.sectionItem.content_id,
          watchHref: buildMediaPlayHref({
            contentId: props.sectionItem.content_id,
            type: props.sectionItem.type,
            libraryId: props.libraryId,
            workId: props.sectionItem.work_id,
          }),
          itemHref: buildItemHref({
            contentId: cardTarget(props.sectionItem).contentId,
            libraryId: props.libraryId,
          }),
          itemType: cardTarget(props.sectionItem).type,
          title: props.sectionItem.title,
          seriesId: props.sectionItem.series_id,
          seriesTitle: props.sectionItem.series_title,
          seasonNumber: props.sectionItem.season_number,
          episodeNumber: props.sectionItem.episode_number,
          airDateLabel: episodeAirDateLabel(
            props.sectionItem.episode_labels,
            props.sectionItem.air_date,
          ),
          backdropIsStill: props.sectionItem.backdrop_is_episode_still,
          posterIsStill: props.sectionItem.poster_is_episode_still,
          backdropUrl: props.sectionItem.backdrop_url,
          posterUrl: props.sectionItem.poster_url,
          positionSeconds: props.sectionItem.position_seconds ?? 0,
          durationSeconds: props.sectionItem.duration_seconds ?? 0,
          type: props.sectionItem.type,
        }
      : {
          contentId: props.detail.content_id,
          watchHref: buildMediaPlayHref({
            contentId: props.detail.content_id,
            type: props.detail.type,
            libraryId: props.libraryId,
          }),
          itemHref: buildItemHref({
            contentId: props.detail.content_id,
            libraryId: props.libraryId,
          }),
          itemType: props.detail.type,
          title: props.detail.title,
          seriesId: props.detail.series_id,
          seriesTitle: props.detail.series_title,
          seasonNumber: props.detail.season_number,
          episodeNumber: props.detail.episode_number,
          airDateLabel: episodeAirDateLabel(props.detail.episode_labels, props.detail.air_date),
          backdropIsStill: props.detail.backdrop_is_episode_still ?? false,
          posterIsStill: props.detail.poster_is_episode_still ?? props.detail.type === "episode",
          backdropUrl: props.detail.backdrop_url,
          posterUrl: props.detail.poster_url,
          positionSeconds: props.progress.position_seconds,
          durationSeconds: props.progress.duration_seconds,
          type: props.detail.type,
        };

  const isNextUp = "sectionItem" in props && props.sectionItem?.item_source === "next_up";
  const dismissAction =
    "sectionItem" in props && props.sectionItem
      ? homeDismissalForCard(props.sectionItem)
      : {
          itemId: props.detail.content_id,
          surface: "continue_watching" as const,
          mediaType: props.detail.type,
          progressUpdatedAt: props.progress.updated_at,
        };
  const progressPercent =
    card.durationSeconds > 0 ? (card.positionSeconds / card.durationSeconds) * 100 : 0;
  const hasPartialProgress = progressPercent > 0 && progressPercent < 100;
  // Drives both the bar itself and the overlay row's clearance above it.
  const showProgressBar = !isNextUp && progressPercent > 0;
  const hasEpisodeMeta = card.seasonNumber != null && card.episodeNumber != null;
  // A manga chapter is an ebook item that carries its owning series; the card
  // presents the series (heading, links) since the chapter's own item detail
  // is an internal page that loops back into the reader.
  const isMangaChapter = card.type === "ebook" && !!card.seriesId && !!card.seriesTitle;
  const headingIsSeries = (hasEpisodeMeta && !!card.seriesTitle) || isMangaChapter;
  const ownTitle = episodeOwnTitle(card.episodeNumber, card.title);
  const heading = headingIsSeries
    ? card.seriesTitle
    : hasEpisodeMeta
      ? episodeName(t, card.episodeNumber, card.title)
      : card.title;
  const playTitle = heading ?? card.title ?? t("web.home.continueWatching.fallbackTitle");
  // The heading shows the series title for episodes, so it should navigate to
  // the series page; everything else heads to the item's own page.
  const headingHref =
    headingIsSeries && card.seriesId
      ? buildItemHref({ contentId: card.seriesId, libraryId: props.libraryId })
      : card.itemHref;
  const seriesType = isMangaChapter ? "manga" : "series";
  const headingType = headingHref === card.itemHref ? card.itemType : seriesType;
  // Detail-page link target for the card's image and meta lines: manga
  // chapters head to the series page like the heading does.
  const detailHref = isMangaChapter ? headingHref : card.itemHref;
  const detailType = isMangaChapter ? seriesType : card.itemType;
  const episodeNumbers = { season: card.seasonNumber, episode: card.episodeNumber };
  // The episode or chapter title is cut in its own box, in its own direction,
  // so an English title after Arabic words keeps its start.
  const episodeTitle = ownTitle ? (
    <span dir="auto" className="bidi-text max-w-max grow basis-[2.5em] truncate">
      {ownTitle}
    </span>
  ) : null;
  // Typed as ReactNode so Children.map below accepts the date-and-title array.
  const episodeMeta: ReactNode = hasEpisodeMeta
    ? card.airDateLabel
      ? // A date-labeled series (sports): the game's date replaces its
        // synthetic season and episode numbers. The parts are an array, not a
        // fragment, because Children.map below doesn't look inside a fragment
        // and the date would lose its own non-shrinking box.
        ownTitle && card.seriesTitle
        ? [`${card.airDateLabel}${AIR_DATE_TITLE_SEPARATOR}`, episodeTitle]
        : card.airDateLabel
      : card.seriesTitle && ownTitle
        ? t("web.home.continueWatching.episodeLabelWithTitle", {
            ...episodeNumbers,
            title: episodeTitle,
          })
        : t("web.home.continueWatching.episodeLabel", episodeNumbers)
    : isMangaChapter
      ? episodeTitle
      : null;
  const premiereBadge =
    "sectionItem" in props && props.sectionItem
      ? props.sectionItem.badges?.find((badge) => badge === "season_premiere")
      : undefined;
  const timeLeftLabel = isNextUp
    ? premiereBadge
      ? null
      : t("web.home.continueWatching.nextEpisode")
    : card.type === "ebook"
      ? t("web.home.continueWatching.percentRead", {
          percent: Math.round(Math.min(Math.max(progressPercent, 0), 100)),
        })
      : card.durationSeconds > 0
        ? card.type === "audiobook"
          ? formatListeningTimeLeft(card.positionSeconds, card.durationSeconds)
          : t("web.home.continueWatching.minutesLeft", {
              minutes: Math.round((card.durationSeconds - card.positionSeconds) / 60),
            })
        : "\u00A0";
  const handleWatchClick = useCallback(
    (event: React.MouseEvent<HTMLAnchorElement>) => {
      if (
        event.defaultPrevented ||
        event.button !== 0 ||
        event.metaKey ||
        event.altKey ||
        event.ctrlKey ||
        event.shiftKey
      ) {
        return;
      }

      if (!isVideoWatchHref(card.watchHref)) {
        return;
      }

      const parsed = parseWatchHref(card.watchHref);
      if (!parsed) {
        return;
      }

      event.preventDefault();
      playbackController.startPlayback(
        {
          contentId: parsed.contentId,
          fileId: parsed.fileId,
          libraryId: parsed.libraryId,
          restart: parsed.restart,
          returnHref: `${location.pathname}${location.search}`,
        },
        "viewer",
      );
    },
    [card.watchHref, location.pathname, location.search, playbackController],
  );

  const variant = props.variant ?? "wide";
  const isPoster = variant === "poster";
  const playableContentId = card.contentId ?? "";
  const isBook = card.type === "audiobook" || (card.type === "ebook" && !isMangaChapter);
  const isSquare =
    isPoster && isBook && "sectionItem" in props && hasSquareCover(props.sectionItem!);
  let containerWidth = WIDE_CAROUSEL_CARD_WIDTH_CLASSES;
  let imageAspect = "aspect-video";
  if (isSquare) {
    containerWidth = squareCarouselCardWidthClasses(cardPresentation.poster_size);
    imageAspect = "aspect-square";
  } else if (isPoster) {
    containerWidth = carouselCardWidthClasses(cardPresentation.poster_size);
    imageAspect = "aspect-[2/3]";
  }
  const isSectionEpisode = "sectionItem" in props && props.sectionItem?.type === "episode";
  // Episode detail uses poster_url for its still; section cards prefer the backdrop.
  const preferPoster = isPoster || (!isSectionEpisode && card.type === "episode");
  const imagePrimary = preferPoster ? card.posterUrl : card.backdropUrl;
  const imageFallback = preferPoster ? card.backdropUrl : card.posterUrl;
  const imageSrc = imagePrimary || imageFallback;
  const selectedPoster = imagePrimary ? preferPoster : !preferPoster;
  const selectedIsStill = selectedPoster ? card.posterIsStill : card.backdropIsStill;
  const hideImage =
    spoilerPrefs.hideImages &&
    card.type === "episode" &&
    isEpisodeStill(selectedIsStill) &&
    isEpisodeUnwatched({
      played: (props.sectionItem ?? props.detail)?.user_state?.played,
      position_seconds: card.positionSeconds,
    });

  const imageProps = {
    src: imageSrc,
    alt: heading,
    className: cn(
      "h-full w-full object-cover transition-transform duration-300",
      hideImage ? SPOILER_IMAGE_CLASS : "group-hover/media:scale-105",
    ),
    loading: props.priority ? "eager" : "lazy",
    fetchPriority: props.priority ? "high" : undefined,
    decoding: "async",
  } as const;

  return (
    <div ref={cardRef} className={`media-card-longpress group/card ${containerWidth}`}>
      <div className="group/media relative">
        <ViewTransitionLink
          to={detailHref}
          prefetchOn="intent"
          itemType={detailType}
          className="block"
        >
          <div className={`media-card-image relative ${imageAspect} overflow-hidden rounded-xl`}>
            {imageSrc ? (
              isPoster && isBook ? (
                <BookCoverImage {...imageProps} square={isSquare} />
              ) : (
                <img {...imageProps} />
              )
            ) : (
              <div className="text-muted-foreground bg-surface flex h-full w-full items-center justify-center text-sm">
                {t("web.home.continueWatching.noImage")}
              </div>
            )}

            <CardOverlays
              data={
                "sectionItem" in props && props.sectionItem && props.overlayPrefs
                  ? overlayDataFromSectionItem(props.sectionItem)
                  : null
              }
              prefs={props.overlayPrefs}
              userState={
                "sectionItem" in props && props.sectionItem
                  ? props.sectionItem.user_state
                  : props.detail.user_state
              }
              variant={variant}
              hasProgressBar={showProgressBar}
            />

            {/* Hover dim behind the play button */}
            <div className="media-card-hover-dim absolute inset-0 bg-black/0 transition-colors duration-150" />

            {showProgressBar && <WatchProgressBar percent={progressPercent} animate />}
          </div>
        </ViewTransitionLink>
        {isPoster && playableContentId && isVideoWatchHref(card.watchHref) ? (
          <CardPlayOverlay
            contentId={playableContentId}
            title={playTitle}
            type={card.type === "movie" ? "movie" : "episode"}
            libraryId={props.libraryId}
          />
        ) : (
          <ViewTransitionLink
            to={card.watchHref}
            onClick={handleWatchClick}
            aria-label={t(
              card.type === "ebook"
                ? "web.home.continueWatching.readTitle"
                : "web.home.continueWatching.playTitle",
              { title: String(heading) },
            )}
            className="media-card-play-trigger bg-primary text-primary-foreground absolute top-1/2 left-1/2 flex h-11 w-11 -translate-x-1/2 -translate-y-1/2 items-center justify-center rounded-full shadow-lg transition-all duration-200 hover:scale-110 hover:shadow-xl hover:brightness-110 active:scale-95"
          >
            {card.type === "ebook" ? (
              <BookOpen className="h-5 w-5" />
            ) : (
              // eslint-disable-next-line silo/no-physical-direction -- centres the play triangle, which doesn't mirror
              <Play className="ml-0.5 h-5 w-5" fill="currentColor" />
            )}
          </ViewTransitionLink>
        )}
        <MediaItemMenu
          contentId={
            "sectionItem" in props && props.sectionItem
              ? props.sectionItem.content_id
              : props.detail.content_id
          }
          workId={"sectionItem" in props ? props.sectionItem?.work_id : undefined}
          mediaType={
            "sectionItem" in props && props.sectionItem ? props.sectionItem.type : props.detail.type
          }
          libraryId={props.libraryId}
          userState={
            "sectionItem" in props && props.sectionItem
              ? props.sectionItem.user_state
              : props.detail.user_state
          }
          variant={variant}
          showWatchedShortcut
          showFavoriteShortcut={false}
          dismissAction={dismissAction}
          hasPartialProgress={hasPartialProgress}
          hasResumePosition={card.positionSeconds > 0}
          quickActionMode={props.quickActionMode ?? "none"}
          longPressRef={cardRef}
          itemTitle={heading}
        />
      </div>

      {/* Info */}
      <div className="px-0.5 pt-2.5">
        <ViewTransitionLink
          to={headingHref}
          itemType={headingType}
          dir="auto"
          className="bidi-text block truncate text-[0.8125rem] font-semibold hover:underline"
        >
          {heading}
        </ViewTransitionLink>
        {episodeMeta && (
          <ViewTransitionLink
            to={isMangaChapter ? card.watchHref : card.itemHref}
            itemType={card.type}
            className="text-muted-foreground flex flex-wrap overflow-hidden text-xs hover:underline"
          >
            {/* The words around the title keep their width and are cut only
                when they alone fill the line. The title takes what's left, up
                to its own width, and moves to a second line when not even its
                first letter and "…" fit. pre keeps the space before it. */}
            {Children.map(episodeMeta, (part) =>
              typeof part === "string" ? (
                <span className="max-w-full shrink-0 overflow-hidden text-ellipsis whitespace-pre">
                  {part}
                </span>
              ) : (
                part
              ),
            )}
          </ViewTransitionLink>
        )}
        {(timeLeftLabel || premiereBadge) && (
          <div className="flex items-center gap-1.5">
            {timeLeftLabel &&
              (timeLeftLabel === "\u00A0" ? (
                <div className="text-muted-foreground text-xs">{timeLeftLabel}</div>
              ) : (
                <ViewTransitionLink
                  to={isMangaChapter ? card.watchHref : card.itemHref}
                  itemType={card.type}
                  className="text-muted-foreground block w-fit truncate text-xs hover:underline"
                >
                  {timeLeftLabel}
                </ViewTransitionLink>
              ))}
            {premiereBadge && (
              <span
                className={`inline-flex shrink-0 rounded-full border px-2 py-0.5 text-[0.625rem] leading-none font-semibold tracking-wide uppercase backdrop-blur-sm ${upcomingBadgeClass(
                  premiereBadge,
                )}`}
              >
                {upcomingBadgeLabel(premiereBadge)}
              </span>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
