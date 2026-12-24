import type { ReactNode } from "react";
import { ChevronLeft, ChevronRight } from "lucide-react";
import { useCarouselEmbla } from "@/hooks/useCarouselEmbla";
import { useT } from "@/i18n";

/**
 * The drag-scrollable season row with hover arrows. Children are the season
 * slides, each an `<li className="embla__slide shrink-0">`.
 */
export function SeasonRail({ count, children }: { count: number; children: ReactNode }) {
  const t = useT();
  const { emblaRef, canScrollPrev, canScrollNext, scrollPrev, scrollNext } = useCarouselEmbla();

  return (
    <section className="group/carousel">
      <div className="mb-5 flex items-end justify-between gap-4">
        <h2 className="text-xl font-semibold">{t("web.detail.seasons.heading")}</h2>
        <span className="text-muted-foreground text-sm">
          {t("web.detail.seasons.totalCount", { count: count })}
        </span>
      </div>

      <div className="relative">
        {canScrollPrev && (
          <button
            type="button"
            onClick={scrollPrev}
            className="from-background/90 absolute start-0 top-0 bottom-0 z-10 flex h-11 w-11 items-center justify-center self-center bg-gradient-to-r to-transparent opacity-0 transition-opacity duration-200 group-hover/carousel:opacity-100 focus-visible:opacity-100 rtl:bg-gradient-to-l"
            aria-label={t("web.detail.carousel.scrollLeft")}
          >
            <ChevronLeft className="text-foreground h-6 w-6" />
          </button>
        )}

        <div
          ref={emblaRef}
          data-nav-group
          className="embla__viewport -mt-1 overflow-hidden pt-1 pb-5"
        >
          <ul role="list" className="embla__container flex cursor-grab list-none gap-4">
            {children}
          </ul>
        </div>

        {canScrollNext && (
          <button
            type="button"
            onClick={scrollNext}
            className="from-background/90 absolute end-0 top-0 bottom-0 z-10 flex h-11 w-11 items-center justify-center self-center bg-gradient-to-l to-transparent opacity-0 transition-opacity duration-200 group-hover/carousel:opacity-100 focus-visible:opacity-100 rtl:bg-gradient-to-r"
            aria-label={t("web.detail.carousel.scrollRight")}
          >
            <ChevronRight className="text-foreground h-6 w-6" />
          </button>
        )}
      </div>
    </section>
  );
}
