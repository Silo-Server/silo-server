import { ChevronLeft, ChevronRight } from "lucide-react";
import { Direction } from "radix-ui";
import { memo, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import type { TVOnNowItem } from "@/api/v2/tv";
import { Skeleton } from "@/components/ui/skeleton";
import { useTVOnNowBlocks } from "@/hooks/queries/tv";
import { useCarouselEmbla } from "@/hooks/useCarouselEmbla";
import { useIsNearScreen } from "@/hooks/useIsNearScreen";
import { ON_NOW_IDLE_REFRESH_MS, useRefreshAt } from "@/hooks/useRefreshAt";
import { useT } from "@/i18n";
import { readingArrowKey } from "@/lib/direction";
import { formatCount } from "@/lib/numberFormat";
import { nextOnNowChangeMs } from "@/lib/tv/onNow";
import { cn } from "@/lib/utils";
import { GuideError } from "./GuideEmpty";
import { SHELF_SHOWN, SHELF_PLACEHOLDERS } from "./useOnNowShelves";

const SHELF_ITEM = "embla__slide flex w-[min(78vw,18.5rem)] shrink-0";
const ARROW =
  "hover:bg-accent focus-visible:ring-ring inline-flex size-9 items-center justify-center rounded-full outline-none focus-visible:ring-2 disabled:opacity-30";
const FIRST_BLOCK = [0] as const;
const BOTH_BLOCKS = [0, 1] as const;

export function ShelfTitle({ name, count }: { name: string; count: number }) {
  return (
    <h2 className="flex min-w-0 items-baseline gap-2 text-lg font-bold tracking-tight">
      <span dir="auto" className="truncate">
        {name}
      </span>
      <span className="text-muted-foreground text-sm font-medium tabular-nums">
        {formatCount(count)}
      </span>
    </h2>
  );
}

/**
 * A shelf's first cards, read by a request of their own (its collection's, or
 * the favorites', first few) when the shelf comes near the screen: a page of
 * many shelves reads the ones the viewer scrolls to, and none of them reads the
 * lineup. The cards are read again when a program on them ends while the
 * shelf is on screen, or when it comes back after one ended. A read that
 * failed is said, and read again when the viewer says so.
 */
export const ShelfCards = memo(function ShelfCards({
  name,
  onShowAll,
  collectionId,
  favoritesOnly,
  count,
  card,
}: {
  name: string;
  onShowAll: (filter: { collection?: string; favorites?: boolean }) => void;
  collectionId?: string;
  favoritesOnly?: boolean;
  count: number;
  card: (item: TVOnNowItem) => ReactNode;
}) {
  const t = useT();
  const rtl = Direction.useDirection() === "rtl";
  // The slide strip moves past the clipping edge. Observe its stationary viewport.
  const viewport = useRef<HTMLDivElement>(null);
  const near = useIsNearScreen(viewport);
  const filter = useMemo(
    () => (favoritesOnly ? { favoritesOnly: true } : { collectionId }),
    [collectionId, favoritesOnly],
  );
  const { emblaRef, emblaApi, canScrollPrev, canScrollNext, scrollPrev, scrollNext } =
    useCarouselEmbla({ options: { slidesToScroll: 1, dragFree: false, skipSnaps: true } });
  const setViewport = useCallback(
    (node: HTMLDivElement | null) => {
      viewport.current = node;
      emblaRef(node);
    },
    [emblaRef],
  );
  const scrollable = canScrollPrev || canScrollNext;
  // Load at most one more page, even for a very large collection.
  const [extended, setExtended] = useState(false);
  useEffect(() => {
    if (!emblaApi || extended || count <= SHELF_SHOWN) return;
    // Repeated swipes and instant keyboard moves need not settle between cards.
    const extend = () => setExtended(true);
    // A wide viewport can reveal the next page without any scrolling.
    const checkWidth = () => {
      if (emblaApi.slidesInView().includes(SHELF_SHOWN)) extend();
    };
    checkWidth();
    emblaApi.on("select", extend).on("slidesInView", checkWidth);
    return () => {
      emblaApi.off("select", extend).off("slidesInView", checkWidth);
    };
  }, [extended, count, emblaApi]);
  const blocks = extended && count > SHELF_SHOWN ? BOTH_BLOCKS : FIRST_BLOCK;
  const shelf = useTVOnNowBlocks(filter, blocks, { size: SHELF_SHOWN, enabled: near });
  // Keep the first page current while a failed second page waits for Try again.
  const refresh = () => shelf.refreshBlocks(shelf.failedBlock === undefined ? blocks : FIRST_BLOCK);
  useRefreshAt(nextOnNowChangeMs(shelf.items ?? []), refresh, {
    enabled: shelf.items !== undefined && near,
    idleMs: ON_NOW_IDLE_REFRESH_MS,
  });
  const failed = shelf.isError && shelf.items === undefined;
  // Reserve the next slots before the first swipe. Adding slide elements
  // during a swipe makes Embla restart the animation at a different offset.
  const slots = shelf.items
    ? Math.min(shelf.total ?? count, 2 * SHELF_SHOWN)
    : failed
      ? 0
      : Math.min(count, SHELF_PLACEHOLDERS);
  return (
    <>
      <div className="flex min-w-0 flex-wrap items-center justify-between gap-x-3">
        <ShelfTitle name={name} count={count} />
        <div className="ms-auto flex items-center gap-1">
          {count > SHELF_SHOWN && (
            <button
              type="button"
              aria-label={t("web.tv.onNow.seeAllIn", { count, name })}
              onClick={() =>
                onShowAll(favoritesOnly ? { favorites: true } : { collection: collectionId })
              }
              className="text-muted-foreground hover:text-foreground focus-visible:ring-ring rounded-md px-1.5 py-0.5 text-sm font-semibold outline-none focus-visible:ring-2"
            >
              {t("web.tv.onNow.seeAll", { count: formatCount(count) })}
            </button>
          )}
          {scrollable && (
            <>
              <button
                type="button"
                className={ARROW}
                disabled={!canScrollPrev}
                aria-label={
                  rtl
                    ? t("web.common.ui.carousel.scrollRight")
                    : t("web.common.ui.carousel.scrollLeft")
                }
                onClick={scrollPrev}
              >
                <ChevronLeft aria-hidden="true" className="size-5 rtl:rotate-180" />
              </button>
              <button
                type="button"
                className={ARROW}
                disabled={!canScrollNext}
                aria-label={
                  rtl
                    ? t("web.common.ui.carousel.scrollLeft")
                    : t("web.common.ui.carousel.scrollRight")
                }
                onClick={scrollNext}
              >
                <ChevronRight aria-hidden="true" className="size-5 rtl:rotate-180" />
              </button>
            </>
          )}
        </div>
      </div>
      <div
        ref={setViewport}
        role="group"
        aria-label={t("web.common.ui.carousel.label", { title: name })}
        tabIndex={scrollable ? 0 : undefined}
        data-nav-group
        className="embla__viewport focus-visible:ring-ring -mx-1 overflow-hidden rounded-xl outline-none focus-visible:ring-2"
        onKeyDown={(event) => {
          if (
            event.target !== event.currentTarget ||
            event.altKey ||
            event.metaKey ||
            event.ctrlKey
          )
            return;
          const key = readingArrowKey(event);
          if (key === "ArrowLeft") scrollPrev();
          else if (key === "ArrowRight") scrollNext();
          else return;
          event.preventDefault();
        }}
      >
        <ul
          className={cn(
            "embla__container flex touch-pan-y touch-pinch-zoom list-none gap-5 px-1 pt-0.5 pb-1",
            scrollable && "cursor-grab select-none active:cursor-grabbing",
          )}
        >
          {Array.from({ length: slots }, (_, index) => {
            const item = shelf.items?.[index];
            return (
              <li
                key={index}
                aria-hidden={!item || undefined}
                className={cn(SHELF_ITEM, !item && "flex-col gap-2")}
              >
                {item ? (
                  card(item)
                ) : (
                  <>
                    <Skeleton className="aspect-video w-full rounded-xl" />
                    <Skeleton className="h-4 w-2/5 rounded" />
                    <Skeleton className="h-5 w-4/5 rounded" />
                  </>
                )}
              </li>
            );
          })}
        </ul>
      </div>
      {failed || shelf.failedBlock !== undefined ? (
        <GuideError
          error={shelf.error ?? shelf.failedError}
          fallback={t("web.tv.onNow.loadFailed")}
          onRetry={shelf.retryFailed}
        />
      ) : null}
    </>
  );
});
