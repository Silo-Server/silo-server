import {
  Children,
  isValidElement,
  memo,
  startTransition,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
} from "react";
import type { CSSProperties, ReactNode } from "react";
import type { EmblaCarouselType } from "embla-carousel";
import { Link } from "react-router";
import { ChevronLeft, ChevronRight } from "lucide-react";
import { Skeleton } from "@/components/ui/skeleton";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useCarouselEmbla } from "@/hooks/useCarouselEmbla";
import { useT } from "@/i18n";
import { useUICustomization } from "@/hooks/useUICustomization";
import { carouselIntrinsicHeight } from "@/lib/uiCustomization";
import {
  CAROUSEL_WINDOW_BUFFER_SLIDES,
  CAROUSEL_WINDOW_IDLE_BATCH,
  scheduleCarouselIdleTask,
} from "@/lib/carouselWindow";
import { readingArrowKey } from "@/lib/direction";

/**
 * Mounts only the first `initialCount` slides in the first commit. The rest
 * render as empty slides sized by `placeholderClassName`, so Embla's snaps
 * and scroll width match the full row. Desktop fills the row in idle batches.
 * On mobile the mounted cards follow the viewport, except during keyboard
 * navigation, when every card in the focused row must be reachable.
 */
export interface MediaCarouselWindowing {
  initialCount: number;
  /** Width classes matching each slide's own outer width: one for all, or one for each. */
  placeholderClassName: string | readonly string[];
}

interface CarouselSlide {
  key: string;
  node: ReactNode;
}

interface MediaCarouselTrackProps {
  loading?: boolean;
  children: ReactNode;
  skeletonCount?: number;
  skeletonAspect?: string;
  /**
   * The slide to show, such as the item the page is about. The carousel jumps
   * to it again whenever it changes, as when the page moves to another item.
   */
  startSlide?: number;
  /**
   * When true (default) the carousel applies its own page-edge horizontal
   * padding, so it sits correctly on full-bleed pages (Home, Library). Set to
   * false when embedding inside an already-padded container (e.g. a
   * `page-shell` page) so the header and cards align to the parent's content
   * box instead of picking up a second layer of padding.
   */
  edgePadding?: boolean;
  /**
   * Compact rows for dense hosts such as pickers and dialogs: a small
   * uppercase eyebrow title, tighter header spacing, and no page-level gap.
   */
  compact?: boolean;
  windowing?: MediaCarouselWindowing;
  /**
   * Called when the last slide comes within one viewport width of view, for a
   * row that loads more of itself; it may fire again as the row scrolls.
   */
  onNearEnd?: () => void;
}

interface MediaCarouselProps extends MediaCarouselTrackProps {
  title: string;
  titleHref?: string;
  onViewAll?: () => void;
  /** Renders "Explore all" as a link to this page. Takes precedence over onViewAll. */
  viewAllHref?: string;
  /**
   * Optional actions rendered after the title (e.g. pin button). They follow
   * the title's last word, or start the next line when they don't fit there.
   */
  headerActions?: ReactNode;
  /**
   * The CSS height the row will have. Browsers lay a row out at this height
   * until they first render it, so a wrong one moves the rows below.
   */
  intrinsicHeight?: string;
}

/**
 * Collects slides without cloning them (Children.toArray clones every
 * element), so an unchanged child keeps its element identity and React skips
 * it when only the carousel's own state changes. Keys come from the children
 * themselves so a slide keeps its DOM when items are inserted or reordered.
 */
function collectSlides(children: ReactNode): CarouselSlide[] {
  const slides: CarouselSlide[] = [];
  const seen = new Set<string>();
  Children.forEach(children, (child, index) => {
    if (child === null || child === undefined || typeof child === "boolean") return;
    const baseKey = isValidElement(child) && child.key !== null ? `k:${child.key}` : `i:${index}`;
    const key = seen.has(baseKey) ? `${baseKey}:${index}` : baseKey;
    seen.add(key);
    slides.push({ key, node: child });
  });
  return slides;
}

// Embla caches the visible indices until its observer reports a change.
// After a resize the new snap is known before the observer's first delivery.
function useVisibleSlides(api: EmblaCarouselType | undefined) {
  const subscribe = useCallback(
    (notify: () => void) => {
      api?.on("slidesInView", notify).on("reInit", notify);
      return () => {
        api?.off("slidesInView", notify).off("reInit", notify);
      };
    },
    [api],
  );
  return useSyncExternalStore(
    subscribe,
    () => {
      if (!api) return undefined;
      const visible = api.slidesInView();
      if (visible.length) return visible;
      return api.internalEngine().slideRegistry[api.selectedScrollSnap()];
    },
    () => undefined,
  );
}

const CarouselSlideList = memo(function CarouselSlideList({
  emblaApi,
  slides,
  className,
  windowInitialCount,
  windowPlaceholderClassName,
  onNearEnd,
}: {
  emblaApi: EmblaCarouselType | undefined;
  slides: CarouselSlide[];
  className: string;
  windowInitialCount?: number;
  windowPlaceholderClassName?: string | readonly string[];
  onNearEnd?: () => void;
}) {
  const windowed = windowInitialCount !== undefined && windowPlaceholderClassName !== undefined;
  const [mountedCount, setMountedCount] = useState(() =>
    windowed ? windowInitialCount : Number.POSITIVE_INFINITY,
  );
  const listRef = useRef<HTMLUListElement>(null);
  const total = slides.length;
  const mobile = useMediaQuery("(width < 64rem), (pointer: coarse)");
  const [keyboardFocus, setKeyboardFocus] = useState(false);
  const filling = windowed && !mobile && mountedCount < total;
  const visible = useVisibleSlides(windowed && (mobile || filling) ? emblaApi : undefined);

  useEffect(() => {
    if (!filling) return;
    return scheduleCarouselIdleTask(() => {
      startTransition(() => setMountedCount((count) => count + CAROUSEL_WINDOW_IDLE_BATCH));
    });
  }, [filling, mountedCount]);

  useEffect(() => {
    const viewport = listRef.current?.parentElement;
    if (!windowed || !viewport) return;

    // Touching a card can focus it too. Only expand the row for keyboard
    // navigation and release the extra cards as soon as focus leaves.
    const onFocus = (event: FocusEvent) => {
      if (event.target instanceof Element && event.target.matches(":focus-visible")) {
        setKeyboardFocus(true);
      }
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Tab") setKeyboardFocus(true);
    };
    const onBlur = (event: FocusEvent) => {
      if (!(event.relatedTarget instanceof Node && viewport.contains(event.relatedTarget))) {
        setKeyboardFocus(false);
      }
    };
    viewport.addEventListener("focusin", onFocus);
    viewport.addEventListener("keydown", onKeyDown);
    viewport.addEventListener("focusout", onBlur);
    return () => {
      viewport.removeEventListener("focusin", onFocus);
      viewport.removeEventListener("keydown", onKeyDown);
      viewport.removeEventListener("focusout", onBlur);
    };
  }, [windowed]);

  useEffect(() => {
    const list = listRef.current;
    const viewport = list?.parentElement;
    const last = list?.lastElementChild;
    if (!onNearEnd || !viewport || !last || typeof IntersectionObserver === "undefined") return;
    const observer = new IntersectionObserver(
      (entries) => {
        if (entries.some((entry) => entry.isIntersecting)) onNearEnd();
      },
      // A whole row ahead: the rest of the row is a network read.
      { root: viewport, rootMargin: "0px 100%" },
    );
    observer.observe(last);
    return () => observer.disconnect();
    // slides, not only total: a row reread at the same size (a cancelled
    // completion) re-arms the observer, which reports again if still near.
  }, [onNearEnd, slides]);

  // Keep one viewport ready on either side for a swipe or arrow press.
  // A refreshed, shorter list can arrive before Embla measures its new slides.
  let start = 0;
  let limit = total;
  if (windowed && !keyboardFocus) {
    limit = mobile ? windowInitialCount : mountedCount;
    if (visible?.length && Math.min(...visible) < total) {
      const buffer = Math.max(visible.length, CAROUSEL_WINDOW_BUFFER_SLIDES);
      if (mobile) start = Math.max(0, Math.min(...visible) - buffer);
      limit = Math.max(limit, Math.max(...visible) + 1 + buffer);
    }
  }

  return (
    <ul ref={listRef} role="list" className={className}>
      {slides.map((slide, index) =>
        index >= start && index < limit ? (
          <li key={slide.key} className="embla__slide shrink-0">
            {slide.node}
          </li>
        ) : (
          <li key={slide.key} className="embla__slide shrink-0" aria-hidden="true">
            <div
              className={
                typeof windowPlaceholderClassName === "string"
                  ? windowPlaceholderClassName
                  : windowPlaceholderClassName?.[index]
              }
            />
          </li>
        ),
      )}
    </ul>
  );
});

export default function MediaCarousel({
  title,
  titleHref,
  onViewAll,
  viewAllHref,
  headerActions,
  edgePadding = true,
  compact = false,
  intrinsicHeight,
  ...track
}: MediaCarouselProps) {
  const t = useT();
  // "Explore all" keeps its one-line width beside a wrapping heading, up to half
  // the header. A longer label (a long translation at a large Text Size) wraps
  // there instead of crushing the heading, but never below its longest word.
  const viewAllClass =
    "text-muted-foreground hover:text-primary max-w-1/2 min-w-min shrink-0 text-[0.75rem] font-semibold tracking-[0.16em] uppercase transition-all active:scale-[0.98]";
  const { cardPresentation } = useUICustomization();
  // Page-edge padding is opt-out so the carousel can also be embedded in an
  // already-padded container without double-padding the header and cards.
  const headerPadX = edgePadding ? " px-4 sm:px-6 lg:px-10 xl:px-12" : "";
  const titleSize = compact ? "text-[0.6875rem]" : "text-xl";
  // With actions, the heading stacks above them so the pin's enlarged tap area
  // can't take taps on heading text when the pin starts the next line. A word
  // too long for the column breaks rather than running under "Explore all".
  const titleClass = `inline font-semibold wrap-anywhere ${headerActions ? "relative z-10 me-2" : ""} ${
    compact ? "text-muted-foreground tracking-[0.18em] uppercase" : "text-foreground tracking-tight"
  }`;
  const hasExploreAll = Boolean(viewAllHref || onViewAll);
  const headerGap = compact ? "mb-2" : "mb-5";
  return (
    // `.media-carousel`'s content-visibility clips paint and hit testing at
    // the section's edge, and the header sits on its top edge. The padding,
    // cancelled by the negative margin, keeps the top of header focus rings
    // and hit areas inside the clip.
    <section
      className="section-row media-carousel group/carousel relative isolate -mt-2 pt-2"
      style={
        {
          "--carousel-intrinsic-h":
            intrinsicHeight ?? carouselIntrinsicHeight(cardPresentation.poster_size),
        } as CSSProperties
      }
    >
      <div
        className={`carousel-header ${headerGap} flex flex-wrap items-end justify-end gap-x-4 gap-y-2${headerPadX}`}
      >
        {/* Inline flow puts the actions right after the heading's last word, or
            at the start of the next line when they don't fit; in a flex row, a
            wrapped heading keeps its full width and leaves them at the far edge.
            The heading inherits the size here, so min-h-lh is one heading line.
            The column fills the row but never gets narrower than an action, so
            "Explore all" moves to its own line before it would crowd the pin. */}
        <div className={`min-w-10 grow basis-0 ${titleSize}`}>
          {titleHref ? (
            <Link
              to={titleHref}
              // Stopping on the title would put a stop between every two rows.
              // With "Explore all" beside it, a remote reaches the page there.
              data-nav-skip={viewAllHref === titleHref ? "" : undefined}
              data-nav-row-end={viewAllHref === titleHref ? undefined : ""}
              className="group/title"
            >
              {/* The heading and "View" set their own colors, so without "View"
                  an underline is the only hover cue. */}
              <h2
                className={
                  hasExploreAll
                    ? `${titleClass} decoration-1 underline-offset-3 group-hover/title:underline`
                    : titleClass
                }
              >
                {title}
                {/* "Explore all" already names the destination. */}
                {hasExploreAll ? null : (
                  <span className="text-muted-foreground group-hover/title:text-primary ms-2 text-sm transition-colors">
                    {t("web.catalog.carousel.view")}
                  </span>
                )}
              </h2>
            </Link>
          ) : (
            <h2 className={titleClass}>{title}</h2>
          )}
          {headerActions ? (
            <span className="inline-flex min-h-lh items-center gap-2 align-top empty:hidden">
              {headerActions}
            </span>
          ) : null}
        </div>
        {viewAllHref ? (
          <Link
            to={viewAllHref}
            aria-label={t("web.catalog.carousel.exploreAllLabel", { title })}
            data-nav-row-end
            className={viewAllClass}
          >
            {t("web.catalog.carousel.exploreAll")}
          </Link>
        ) : onViewAll ? (
          <button onClick={onViewAll} data-nav-row-end className={viewAllClass}>
            {t("web.catalog.carousel.exploreAll")}
          </button>
        ) : null}
      </div>

      <MediaCarouselTrack {...track} edgePadding={edgePadding} compact={compact} />
    </section>
  );
}

/** The shared draggable row for carousels with different headers. */
export function MediaCarouselTrack({
  loading = false,
  children,
  skeletonCount = 7,
  skeletonAspect = "aspect-[2/3]",
  startSlide,
  windowing,
  onNearEnd,
  edgePadding = true,
  compact = false,
}: MediaCarouselTrackProps) {
  const t = useT();
  const { emblaApi, emblaRef, canScrollPrev, canScrollNext, scrollPrev, scrollNext } =
    useCarouselEmbla();
  useEffect(() => {
    if (!emblaApi || startSlide === undefined) return;
    // Slides scroll in groups, so jump to the snap whose group holds the slide.
    const snap = emblaApi
      .internalEngine()
      .slideRegistry.findIndex((slides) => slides.includes(startSlide));
    if (snap >= 0) emblaApi.scrollTo(snap, true);
  }, [emblaApi, startSlide]);
  const viewportPadX = edgePadding ? " row-edge-fade pe-4 sm:pe-6 lg:pe-10 xl:pe-12" : "";
  const containerPadX = edgePadding ? " ps-4 sm:ps-6 lg:ps-10 xl:ps-12" : "";
  const slideGap = compact ? "gap-3" : "gap-4 lg:gap-5";
  const listClassName = `embla__container flex cursor-grab list-none ${slideGap}${containerPadX}`;
  // Memoized on the children so the carousel's own state (the scroll arrows
  // flipping after Embla initializes) does not re-render every slide.
  const slides = useMemo(
    () =>
      loading
        ? Array.from({ length: skeletonCount }, (_, i) => ({
            key: `skeleton:${i}`,
            node: (
              <div className="w-[130px] sm:w-[150px] lg:w-[178px]">
                <Skeleton className={`w-full ${skeletonAspect} rounded-lg`} />
                <Skeleton className="mt-2 h-4 w-3/4 rounded" />
                <Skeleton className="mt-1 h-3 w-1/2 rounded" />
              </div>
            ),
          }))
        : collectSlides(children),
    [children, loading, skeletonAspect, skeletonCount],
  );

  return (
    <div className="relative">
      {/* Start edge gradient */}
      {canScrollPrev && (
        <div className="from-background/80 pointer-events-none absolute start-0 top-0 bottom-0 z-[5] w-10 bg-gradient-to-r to-transparent rtl:bg-gradient-to-l" />
      )}

      {/* Previous arrow */}
      {canScrollPrev && (
        <button
          type="button"
          onClick={scrollPrev}
          className="from-background/80 absolute start-0 top-0 bottom-0 z-10 flex h-11 w-11 items-center justify-center self-center bg-gradient-to-r to-transparent opacity-0 transition-opacity duration-(--duration-fast) group-hover/carousel:opacity-100 focus-visible:opacity-100 rtl:bg-gradient-to-l"
          aria-label={t("web.catalog.carousel.scrollLeft")}
        >
          <ChevronLeft className="text-foreground h-6 w-6" />
        </button>
      )}

      <div
        ref={emblaRef}
        className={`embla__viewport -mt-1 overflow-hidden pt-1${viewportPadX}`}
        tabIndex={0}
        aria-label={t("web.catalog.carousel.label")}
        data-nav-group
        onKeyDown={(e) => {
          // Only the row itself pages; with a card focused, the arrows move
          // between cards (see spatialNavigation) and Embla follows focus.
          // The arrow the row pages with is claimed, so focus stays put.
          if (e.target !== e.currentTarget) return;
          const key = readingArrowKey(e);
          if (key === "ArrowLeft") {
            e.preventDefault();
            scrollPrev();
          } else if (key === "ArrowRight") {
            e.preventDefault();
            scrollNext();
          }
        }}
      >
        <CarouselSlideList
          emblaApi={emblaApi}
          slides={slides}
          className={listClassName}
          windowInitialCount={windowing?.initialCount}
          windowPlaceholderClassName={windowing?.placeholderClassName}
          onNearEnd={onNearEnd}
        />
      </div>

      {/* Next arrow */}
      {canScrollNext && (
        <button
          type="button"
          onClick={scrollNext}
          className="from-background/80 absolute end-0 top-0 bottom-0 z-10 flex h-11 w-11 items-center justify-center self-center bg-gradient-to-l to-transparent opacity-0 transition-opacity duration-(--duration-fast) group-hover/carousel:opacity-100 focus-visible:opacity-100 rtl:bg-gradient-to-r"
          aria-label={t("web.catalog.carousel.scrollRight")}
        >
          <ChevronRight className="text-foreground h-6 w-6" />
        </button>
      )}
    </div>
  );
}
