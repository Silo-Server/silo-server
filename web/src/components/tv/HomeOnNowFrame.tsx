import { useId, type ReactNode } from "react";

import { MediaCarouselTrack } from "@/components/MediaCarousel";
import { Skeleton } from "@/components/ui/skeleton";

const CARD = "flex w-(--on-now-card-width)";
// A card with a title of one line: its picture, and 6.5625rem for the channel,
// the title, the facts and what is next. Read by the empty cards here and by
// OnNowCard, for a card not drawn yet.
const CARD_SIZE =
  "[--on-now-card-width:min(78vw,18.5rem)] [--on-now-card-height:calc(var(--on-now-card-width)*9/16+6.5625rem)]";

/**
 * An On Now row's heading and cards on Home. Until there are cards it draws
 * four empty ones, so the row keeps its place while its code and its channels
 * are on their way; and with no title, while the row itself is.
 */
export function HomeOnNowFrame({
  title,
  seeAll,
  cards,
  children,
}: {
  title?: string;
  seeAll?: ReactNode;
  /** Each card with the id of its channel; undefined while they are on their way. */
  cards?: readonly { id: string; card: ReactNode }[];
  /** Shown under the cards. */
  children?: ReactNode;
}) {
  const headingId = useId();
  return (
    <section
      aria-labelledby={title === undefined ? undefined : headingId}
      className={`${CARD_SIZE} group/carousel space-y-3`}
      data-testid="home-on-now-row"
    >
      <div className="carousel-header flex items-baseline justify-between gap-3 px-4 sm:px-6 lg:px-10 xl:px-12">
        {title === undefined ? (
          <Skeleton className="h-7 w-48" />
        ) : (
          <h2 id={headingId} dir="auto" className="truncate text-xl font-semibold">
            {title}
          </h2>
        )}
        {seeAll}
      </div>
      {cards ? (
        cards.length > 0 && (
          <MediaCarouselTrack>
            {cards.map(({ id, card }) => (
              <div key={id} className={CARD}>
                {card}
              </div>
            ))}
          </MediaCarouselTrack>
        )
      ) : (
        <div
          aria-hidden="true"
          className="flex gap-4 overflow-hidden ps-4 sm:ps-6 lg:gap-5 lg:ps-10 xl:ps-12"
        >
          {Array.from({ length: 4 }, (_, index) => (
            <div key={index} className={`${CARD} h-(--on-now-card-height) shrink-0 flex-col gap-2`}>
              <Skeleton className="aspect-video w-full rounded-xl" />
              <Skeleton className="h-4 w-2/5 rounded" />
              <Skeleton className="h-5 w-4/5 rounded" />
            </div>
          ))}
        </div>
      )}
      {children}
    </section>
  );
}
