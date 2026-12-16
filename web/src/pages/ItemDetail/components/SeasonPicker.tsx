import { useLayoutEffect } from "react";
import { ChevronLeft, ChevronRight } from "lucide-react";
import type { Season } from "@/api/types";
import { Button } from "@/components/ui/button";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { usePrefetchCatalogSeason } from "@/hooks/queries/catalogRead";
import { useCarouselEmbla } from "@/hooks/useCarouselEmbla";
import { useT } from "@/i18n";
import { buildItemHref } from "@/lib/mediaNavigation";
import { cn } from "@/lib/utils";
import { getSeasonDisplayTitle } from "../itemDetailLayout";

export default function SeasonPicker({
  seriesId,
  seasons,
  current,
  libraryId,
}: {
  seriesId: string;
  seasons: Season[];
  current: Season;
  libraryId?: number;
}) {
  const t = useT();
  const prefetch = usePrefetchCatalogSeason(seriesId, libraryId);
  const { emblaRef, emblaApi, canScrollPrev, canScrollNext, scrollPrev, scrollNext } =
    useCarouselEmbla();
  const index = seasons.indexOf(current);
  useLayoutEffect(() => {
    if (!emblaApi) return;
    // A resize or a language change can regroup the pills into different pages.
    const revealCurrent = () => {
      const snap = emblaApi
        .internalEngine()
        .slideRegistry.findIndex((group) => group.includes(index));
      if (snap >= 0) emblaApi.scrollTo(snap, true);
    };
    revealCurrent();
    emblaApi.on("reInit", revealCurrent);
    return () => {
      emblaApi.off("reInit", revealCurrent);
    };
  }, [emblaApi, index]);

  if (seasons.length < 2) return null;
  const overflow = canScrollPrev || canScrollNext;
  return (
    <nav
      className="flex min-w-[min(100%,12rem)] flex-1 items-center gap-1 max-md:order-last max-md:basis-full"
      aria-label={t("web.detail.seasons.heading")}
    >
      {overflow && (
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-9 shrink-0 rounded-full"
          disabled={!canScrollPrev}
          onClick={scrollPrev}
          aria-label={t("web.detail.carousel.scrollLeft")}
        >
          <ChevronLeft className="size-4 rtl:rotate-180" aria-hidden="true" />
        </Button>
      )}
      <div ref={emblaRef} className="embla__viewport -mx-1 min-w-0 flex-1 overflow-hidden px-1">
        <div
          className={cn(
            "embla__container flex touch-pan-y gap-1.5 py-1",
            overflow && "cursor-grab active:cursor-grabbing",
          )}
        >
          {seasons.map((season) => {
            const label = getSeasonDisplayTitle(season);
            return (
              <ViewTransitionLink
                key={season.content_id}
                to={buildItemHref({ contentId: season.content_id, libraryId })}
                itemType="season"
                replace
                prefetchOn="intent"
                onPrefetch={() => prefetch(season)}
                aria-current={current === season ? "true" : undefined}
                draggable={false}
                title={label}
                className={cn(
                  "embla__slide inline-flex min-h-9 max-w-full shrink-0 items-center rounded-full px-3 text-sm font-semibold whitespace-nowrap select-none focus-visible:outline-offset-[-2px]",
                  current === season
                    ? "bg-foreground/10 text-foreground ring-foreground/10 ring-1 ring-inset"
                    : "text-muted-foreground hover:bg-secondary hover:text-foreground",
                )}
              >
                <span className="truncate">{label}</span>
              </ViewTransitionLink>
            );
          })}
        </div>
      </div>
      {overflow && (
        <Button
          type="button"
          variant="ghost"
          size="icon"
          className="size-9 shrink-0 rounded-full"
          disabled={!canScrollNext}
          onClick={scrollNext}
          aria-label={t("web.detail.carousel.scrollRight")}
        >
          <ChevronRight className="size-4 rtl:rotate-180" aria-hidden="true" />
        </Button>
      )}
    </nav>
  );
}
