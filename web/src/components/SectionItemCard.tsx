import { memo, useRef } from "react";
import { LineTitle, TitleLineParts } from "@/components/TitleLine";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import MediaCardArtwork, {
  MEDIA_CARD_CAPTION_CLASS,
  MEDIA_CARD_META_CLASS,
  MEDIA_CARD_TITLE_CLASS,
} from "@/components/MediaCardArtwork";
import MediaItemMenu from "@/components/MediaItemMenu";
import CardOverlays from "@/components/overlays/CardOverlays";
import { overlayDataFromSectionItem, type CardOverlayPrefs } from "@/lib/overlays";
import type { CardQuickActionMode } from "@/lib/cardQuickActions";
import { buildEpisodeCardLabels, episodeName } from "@/lib/episodeCardLabels";
import {
  formatUpcomingDate,
  formatUpcomingSubtitle,
  formatUpcomingTime,
  upcomingBadgeClass,
  upcomingBadgeLabel,
} from "@/lib/upcomingEventPresentation";
import type { SectionItem } from "@/api/types";
import { hasSquareCover } from "@/lib/books";
import { cn } from "@/lib/utils";
import { buildItemHref, cardPlay } from "@/lib/mediaNavigation";
import { BookFormatIcons, BOOK_CARD_META_CLASS, bookCardStatus } from "@/components/BookCardLine";
import CardPlayOverlay from "@/components/CardPlayOverlay";
import { numberText, useAppLanguage, useT, type Translate } from "@/i18n";
import { hasArabicScript } from "@/lib/direction";

/**
 * A "next in series" card's book number. The server sends it as the English
 * badge "Book 3"; the number is read back out and shown in the app language.
 */
function bookBadgeLabel(t: Translate, badges: string[] | undefined): string | undefined {
  const badge = badges?.find((value) => value.startsWith("Book "));
  if (!badge) return undefined;
  const number = /^Book (\d+)$/.exec(badge)?.[1];
  return number ? t("web.detail.books.bookNumber", { number: Number(number) }) : badge;
}

interface SectionItemCardProps {
  item: SectionItem;
  libraryId?: number;
  overlayPrefs?: CardOverlayPrefs | null;
  quickActionMode?: CardQuickActionMode;
  /** On screen in the first row at first paint: load the poster eagerly. */
  priority?: boolean;
}

export default memo(function SectionItemCard({
  item,
  libraryId,
  overlayPrefs = null,
  quickActionMode = "none",
  priority = false,
}: SectionItemCardProps) {
  const t = useT();
  // The upcoming and episode lines come from plain helpers; follow language changes.
  useAppLanguage();
  const itemHref = buildItemHref({ contentId: item.content_id, libraryId });
  const upcomingEvent = item.upcoming_event;
  const bookBadge = bookBadgeLabel(t, item.badges);
  const subtitle = upcomingEvent ? formatUpcomingSubtitle(upcomingEvent, t) : "";
  const airDateLabel = upcomingEvent ? formatUpcomingDate(upcomingEvent.air_date) : "";
  const airTimeLabel = upcomingEvent ? formatUpcomingTime(upcomingEvent.air_time) : null;
  const episodeLabels = !upcomingEvent ? buildEpisodeCardLabels(item) : null;
  const headingHref =
    item.type === "episode" && item.series_id
      ? buildItemHref({ contentId: item.series_id, libraryId })
      : itemHref;
  const headingType = headingHref === itemHref ? item.type : "series";
  const cardRef = useRef<HTMLDivElement>(null);
  const play = cardPlay(item);
  const displayTitle = episodeLabels ? episodeLabels.seriesTitle : item.title;

  return (
    <div ref={cardRef} className="media-card media-card-longpress group/card">
      <div className="group/media relative">
        <ViewTransitionLink
          to={itemHref}
          prefetchOn="intent"
          itemType={item.type}
          aria-label={displayTitle}
          className="block overflow-hidden rounded-xl"
        >
          <MediaCardArtwork
            src={item.poster_url}
            alt={
              item.type === "episode" ? episodeName(t, item.episode_number, item.title) : item.title
            }
            mediaType={item.type}
            thumbhash={item.poster_thumbhash}
            square={hasSquareCover(item)}
            lazy
            priority={priority}
          >
            {item.status === "ambiguous" && (
              // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
              <span className="absolute top-2.5 left-2.5 rounded-full border border-amber-500/25 bg-black/40 px-2 py-0.5 text-[0.625rem] leading-none font-semibold tracking-wide text-amber-200 uppercase backdrop-blur-sm">
                {t("web.home.sectionRow.ambiguous")}
              </span>
            )}
            {item.status === "matched" && (
              <CardOverlays
                data={overlayPrefs ? overlayDataFromSectionItem(item) : null}
                prefs={overlayPrefs}
                userState={!upcomingEvent ? item.user_state : undefined}
              />
            )}
            {upcomingEvent && upcomingEvent.badges.length > 0 && (
              // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
              <div className="absolute top-2.5 left-2.5 flex max-w-[calc(100%-2.5rem)] flex-wrap gap-1">
                {upcomingEvent.badges.map((badge) => (
                  <span
                    key={badge}
                    className={`rounded-full border px-2 py-0.5 text-[0.625rem] leading-none font-semibold tracking-wide uppercase backdrop-blur-sm ${upcomingBadgeClass(
                      badge,
                    )}`}
                  >
                    {upcomingBadgeLabel(badge)}
                  </span>
                ))}
              </div>
            )}
          </MediaCardArtwork>
        </ViewTransitionLink>
        {play ? (
          <CardPlayOverlay
            {...play}
            title={episodeLabels ? episodeLabels.seriesTitle : item.title}
            libraryId={libraryId}
          />
        ) : null}
        <MediaItemMenu
          contentId={item.content_id}
          editionId={item.type === "book" ? item.play_content_id : undefined}
          mediaType={item.type}
          libraryId={libraryId}
          userState={item.user_state}
          variant="poster"
          quickActionMode={quickActionMode}
          longPressRef={cardRef}
          itemTitle={displayTitle}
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
        {upcomingEvent ? (
          <ViewTransitionLink to={itemHref} itemType={item.type} className="block hover:underline">
            {subtitle && (
              <div className="text-muted-foreground mt-1 flex flex-wrap overflow-hidden text-[0.6875rem] font-medium tracking-[0.14em] uppercase">
                <TitleLineParts>{subtitle}</TitleLineParts>
              </div>
            )}
            <div className="mt-1.5 flex min-w-0 items-center gap-1.5 text-[0.6875rem] font-medium">
              <span className="text-foreground shrink-0">{airDateLabel}</span>
              {airTimeLabel && (
                <span className="text-muted-foreground min-w-0 truncate">{airTimeLabel}</span>
              )}
            </div>
          </ViewTransitionLink>
        ) : episodeLabels ? (
          <ViewTransitionLink to={itemHref} itemType={item.type} className="block hover:underline">
            {episodeLabels.episodeTitle ? (
              <div
                dir="auto"
                className="bidi-text text-muted-foreground mt-1 truncate text-[0.75rem] font-medium"
              >
                {episodeLabels.episodeTitle}
              </div>
            ) : null}
            <div className="text-muted-foreground mt-1 text-[0.6875rem] font-medium tracking-[0.14em] uppercase">
              {episodeLabels.episodeCode}
            </div>
          </ViewTransitionLink>
        ) : item.item_source === "next_in_series" && item.series_title ? (
          <ViewTransitionLink
            to={itemHref}
            itemType={item.type}
            className={cn(MEDIA_CARD_META_CLASS, "flex flex-wrap overflow-hidden")}
            data-cursive={hasArabicScript(item.series_title) || undefined}
          >
            <TitleLineParts>
              {[
                bookBadge ? `${bookBadge} · ` : null,
                <LineTitle key="series">{item.series_title}</LineTitle>,
              ]}
            </TitleLineParts>
          </ViewTransitionLink>
        ) : item.book ? (
          <ViewTransitionLink to={itemHref} itemType={item.type} className={BOOK_CARD_META_CLASS}>
            <BookFormatIcons formats={item.book.formats} />
            <span className="truncate">{bookCardStatus(t, item.book)}</span>
          </ViewTransitionLink>
        ) : (
          <ViewTransitionLink to={itemHref} itemType={item.type} className={MEDIA_CARD_META_CLASS}>
            {/* eslint-disable-next-line formatjs/no-literal-string-in-jsx -- a space, not text */}
            {item.year ? numberText(item.year) : null}{" "}
            {item.type === "series" ? t("web.home.sectionRow.seriesType") : null}
          </ViewTransitionLink>
        )}
      </div>
    </div>
  );
});
