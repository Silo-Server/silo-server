import { memo, useCallback, useId, useMemo } from "react";
import { CollectionsRow } from "@/components/CollectionsRow";
import { ContinueWatchingRowCard } from "@/components/ContinueWatchingCard";
import MediaCarousel, { type MediaCarouselWindowing } from "@/components/MediaCarousel";
import SectionItemCard from "@/components/SectionItemCard";
import { isProgressSectionType, sectionShowsWholeList } from "@/hooks/queries/homeRowLimit";
import { useToggleSidebarPin } from "@/hooks/queries/sidebarPins";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { buildSectionCatalogHref } from "@/pages/catalogSearchParams";
import type { BookFormat, ResolvedSection } from "@/api/types";
import { Pin, PinOff } from "lucide-react";
import { useUICustomization } from "@/hooks/useUICustomization";
import { useEpisodeSpoilerPrefs } from "@/hooks/useEpisodeSpoilerPrefs";
import { sectionRowHeight, sectionRowShape } from "@/lib/sectionRowShape";
import { useSectionTitle } from "@/lib/sectionTitle";
import { useT, type MessageKey } from "@/i18n";
import { hasSquareCover } from "@/lib/books";
import {
  carouselCardWidthClasses,
  shortcutLabel,
  squareCarouselCardWidthClasses,
  WIDE_CAROUSEL_CARD_WIDTH_CLASSES,
} from "@/lib/uiCustomization";
import { initialCarouselSlideCount, visibleCarouselSlideCount } from "@/lib/carouselWindow";

const FORMAT_NAMES: Record<BookFormat, MessageKey> = {
  audiobook: "web.catalog.mediaType.audiobooks",
  ebook: "web.catalog.mediaType.ebooks",
};

interface SectionRowProps {
  section: ResolvedSection;
  /** Library ID this section belongs to (enables pin-to-sidebar) */
  libraryId?: number;
  /** The one format that the page of a books library shows, which its See All page keeps to. */
  bookFormat?: BookFormat;
  /**
   * The row's stored name from the layout, saved as a pin's label. The fetched
   * title can name this fetch's anchor, genre or subject, which goes stale.
   */
  pinLabel?: string;
  /**
   * The row is on screen at first paint (the first Home row): its visible
   * cards load their artwork eagerly at high fetch priority.
   */
  priority?: boolean;
  /**
   * Called with the section id when the carousel nears its last card, so a
   * row loaded in part can load the rest of itself.
   */
  onNearEnd?: (sectionId: string) => void;
}

function SectionPinButton({
  sectionId,
  label,
  rowTitle,
  libraryId,
}: {
  sectionId: string;
  /** Stored with the pin. */
  label: string;
  /** The row's shown (translated) heading, which describes the button. */
  rowTitle: string;
  libraryId: number;
}) {
  const t = useT();
  const { togglePin, isPinned, canToggle } = useToggleSidebarPin();
  const pinned = isPinned(libraryId, "section", sectionId);
  const labelId = useId();

  if (!canToggle) return null;

  return (
    <>
      <span id={labelId} hidden>
        {rowTitle}
      </span>
      {/* Unpinned, `pointer-reveal` hides the button only under a mouse, so it
          stays visible on touch screens and appears on keyboard focus. The
          carousel isn't a `group/row`, so the group-hover class reveals it
          when the row is hovered. The `after:` inset makes the 28px button a
          44px touch target without changing its look. */}
      <button
        onClick={() => togglePin(libraryId, { type: "section", id: sectionId, label })}
        className={`relative rounded-full p-1.5 transition-colors after:absolute after:-inset-2 ${
          pinned
            ? "text-primary hover:text-primary/80"
            : "text-muted-foreground/70 hover:bg-accent/60 hover:text-muted-foreground pointer-reveal group-hover/carousel:opacity-100"
        }`}
        title={pinned ? t("web.home.sectionRow.unpin") : t("web.home.sectionRow.pin")}
        aria-label={pinned ? t("web.home.sectionRow.unpin") : t("web.home.sectionRow.pin")}
        aria-describedby={labelId}
      >
        {pinned ? <PinOff className="h-4 w-4" /> : <Pin className="h-4 w-4" />}
      </button>
    </>
  );
}

export default memo(function SectionRow({
  section,
  libraryId,
  bookFormat,
  pinLabel,
  priority = false,
  onNearEnd,
}: SectionRowProps) {
  const t = useT();
  const sectionTitle = useSectionTitle();
  // The catalog page heads itself with the link's title, so it gets the shown
  // (translated) title. A pin stores its label, so it gets `pinLabel`.
  const shownTitle = sectionTitle(section);
  const browseHref = useMemo(
    () =>
      libraryId
        ? buildSectionCatalogHref({
            scope: "library",
            libraryId,
            sectionId: section.id,
            title: bookFormat ? `${shownTitle} · ${t(FORMAT_NAMES[bookFormat])}` : shownTitle,
            bookFormat,
          })
        : buildSectionCatalogHref({ scope: "home", sectionId: section.id, title: shownTitle }),
    [bookFormat, libraryId, section.id, shownTitle, t],
  );
  const { prefs: overlayPrefs, quickActionMode } = useOverlayPrefs();
  const { cardPresentation } = useUICustomization();
  const shape = useMemo(
    () => sectionRowShape(section, cardPresentation.poster_size),
    [section, cardPresentation.poster_size],
  );
  const slideSize = shape.cardSize;
  // A square cover takes a wider card, so that it is as tall as the posters beside it.
  const cardWidthClasses = useMemo(
    () =>
      section.items.map((item) => {
        if (slideSize === "wide") return WIDE_CAROUSEL_CARD_WIDTH_CLASSES;
        return hasSquareCover(item)
          ? squareCarouselCardWidthClasses(slideSize)
          : carouselCardWidthClasses(slideSize);
      }),
    [section.items, slideSize],
  );
  const isProgressRow = isProgressSectionType(section.section_type);
  // One spoiler lookup per row rather than one per card.
  const { hideImages, hideOverviews } = useEpisodeSpoilerPrefs({ enabled: isProgressRow });
  const spoilerPrefs = useMemo(() => ({ hideImages, hideOverviews }), [hideImages, hideOverviews]);
  const windowing = useMemo<MediaCarouselWindowing>(
    () => ({
      initialCount: initialCarouselSlideCount(slideSize),
      placeholderClassName: cardWidthClasses,
    }),
    [slideSize, cardWidthClasses],
  );
  const priorityCount = priority ? visibleCarouselSlideCount(slideSize) : 0;
  const sectionId = section.id;
  // A Home row filtered to one library opens its cards there, as a library
  // page does, so a detail page shows only that library's versions when
  // catalog.scope_versions_to_library is on. The pin and See All stay Home's.
  const cardLibraryId = libraryId ?? section.library_id;
  const handleNearEnd = useCallback(() => onNearEnd?.(sectionId), [onNearEnd, sectionId]);

  if (section.collections?.length) return <CollectionsRow section={section} />;
  if (section.items.length === 0) return null;

  const headerActions = libraryId ? (
    <SectionPinButton
      sectionId={section.id}
      label={shortcutLabel(pinLabel ?? section.title)}
      rowTitle={shownTitle}
      libraryId={libraryId}
    />
  ) : undefined;
  // The browse page of a row that shows its whole list holds the same cards.
  const rowHref = sectionShowsWholeList(section) ? undefined : browseHref;

  return (
    <MediaCarousel
      title={shownTitle}
      titleHref={rowHref}
      viewAllHref={rowHref}
      headerActions={headerActions}
      windowing={windowing}
      onNearEnd={onNearEnd ? handleNearEnd : undefined}
      intrinsicHeight={sectionRowHeight(shape)}
    >
      {isProgressRow
        ? section.items.map((item, index) => (
            <ContinueWatchingRowCard
              key={item.content_id}
              sectionItem={item}
              libraryId={cardLibraryId}
              overlayPrefs={overlayPrefs}
              quickActionMode={quickActionMode}
              variant={slideSize === "wide" ? "wide" : "poster"}
              spoilerPrefs={spoilerPrefs}
              priority={index < priorityCount}
            />
          ))
        : section.items.map((item, index) => (
            <div
              key={`${item.content_id}-${index}`}
              className={cardWidthClasses[index]}
              role="listitem"
            >
              <SectionItemCard
                item={item}
                libraryId={cardLibraryId}
                overlayPrefs={overlayPrefs}
                quickActionMode={quickActionMode}
                priority={index < priorityCount}
              />
            </div>
          ))}
    </MediaCarousel>
  );
});
