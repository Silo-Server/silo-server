import { Skeleton } from "@/components/ui/skeleton";
import { useUICustomization } from "@/hooks/useUICustomization";
import { carouselCardWidthClasses } from "@/lib/uiCustomization";

/** Skeleton for a horizontal cast carousel (portrait cards + name/role text) */
export function CastSkeleton({ count = 8 }: { count?: number }) {
  return (
    <div>
      <Skeleton className="mb-5 h-6 w-16" />
      <div className="flex gap-3 overflow-hidden">
        {Array.from({ length: count }, (_, i) => (
          <div key={i} className="w-[110px] shrink-0">
            <Skeleton className="mb-2.5 aspect-[2/3] w-full rounded-lg" />
            <Skeleton className="h-3.5 w-[80%]" />
            <Skeleton className="mt-1 h-3 w-[60%]" />
          </div>
        ))}
      </div>
    </div>
  );
}

/** Skeleton for the crew definition list (glass panel with label/value rows) */
export function CrewSkeleton({ rows = 3 }: { rows?: number }) {
  return (
    <div>
      <Skeleton className="mb-4 h-6 w-16" />
      <div className="glass-subtle grid grid-cols-[auto_1fr] gap-x-6 gap-y-3 rounded-xl px-5 py-4">
        {Array.from({ length: rows }, (_, i) => (
          <div key={i} className="contents">
            <Skeleton className="h-4 w-20" />
            <Skeleton className="h-4 w-48" />
          </div>
        ))}
      </div>
    </div>
  );
}

/** Skeleton for the "More Like This" poster carousel. */
export function RecommendationGridSkeleton({ count = 6 }: { count?: number }) {
  const { cardPresentation } = useUICustomization();
  const posterWidthClasses = carouselCardWidthClasses(cardPresentation.poster_size);
  return (
    <div>
      <Skeleton className="mb-5 h-6 w-36" />
      <div className="flex gap-4 overflow-hidden lg:gap-5">
        {Array.from({ length: count }, (_, i) => (
          <div key={i} className={posterWidthClasses}>
            <Skeleton className="aspect-[2/3] w-full rounded-lg" />
            <Skeleton className="mt-1.5 h-4 w-3/4" />
          </div>
        ))}
      </div>
    </div>
  );
}

/** The episode card caption: title line, date and runtime, three description lines. */
function EpisodeCaptionSkeleton() {
  return (
    <div className="mt-2 min-h-[6.5rem] space-y-1.5">
      <Skeleton className="h-4 w-32" />
      <Skeleton className="h-3 w-24" />
      <Skeleton className="h-3 w-full" />
      <Skeleton className="h-3 w-full" />
      <Skeleton className="h-3 w-2/3" />
    </div>
  );
}

/** Skeleton for a horizontal episode carousel (landscape cards + text) */
export function EpisodeCarouselSkeleton({
  count = 5,
  showHeading = true,
}: {
  count?: number;
  showHeading?: boolean;
}) {
  return (
    <div>
      {showHeading && <Skeleton className="mb-5 h-6 w-36" />}
      <div className="flex gap-4 overflow-hidden py-1">
        {Array.from({ length: count }, (_, i) => (
          <div key={i} className="w-[min(64vw,17rem)] shrink-0 lg:w-[clamp(14rem,20vw,22rem)]">
            <Skeleton className="aspect-video w-full rounded-[1.1rem]" />
            <EpisodeCaptionSkeleton />
          </div>
        ))}
      </div>
    </div>
  );
}
