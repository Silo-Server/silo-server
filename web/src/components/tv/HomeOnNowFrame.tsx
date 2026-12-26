import { useId, type ReactNode } from "react";

import { Skeleton } from "@/components/ui/skeleton";

const CARD = "flex w-(--on-now-card-width) shrink-0 snap-start";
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
      className="space-y-3 px-4 sm:px-6 lg:px-12"
      data-testid="home-on-now-row"
    >
      <div className="flex items-baseline justify-between gap-3">
        {title === undefined ? (
          <Skeleton className="h-7 w-48" />
        ) : (
          <h2 id={headingId} dir="auto" className="truncate text-xl font-semibold">
            {title}
          </h2>
        )}
        {seeAll}
      </div>
      <ul
        className={`${CARD_SIZE} scrollbar-none -mx-1 flex snap-x list-none gap-5 overflow-x-auto px-1 pt-0.5 pb-1`}
      >
        {cards
          ? cards.map(({ id, card }) => (
              <li key={id} className={CARD}>
                {card}
              </li>
            ))
          : Array.from({ length: 4 }, (_, index) => (
              <li
                key={index}
                aria-hidden="true"
                className={`${CARD} h-(--on-now-card-height) flex-col gap-2`}
              >
                <Skeleton className="aspect-video w-full rounded-xl" />
                <Skeleton className="h-4 w-2/5 rounded" />
                <Skeleton className="h-5 w-4/5 rounded" />
              </li>
            ))}
      </ul>
      {children}
    </section>
  );
}
