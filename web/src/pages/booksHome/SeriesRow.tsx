import { Check } from "lucide-react";
import { Fragment, type ReactNode } from "react";

import ViewTransitionLink from "@/components/ViewTransitionLink";
import type { BookItem, BooksHomeSeries } from "@/hooks/queries/booksHome";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { buildItemHref } from "@/lib/mediaNavigation";
import { cn } from "@/lib/utils";
import BookCover from "./BookCover";

type Book = BooksHomeSeries["books"][number];

interface SeriesRowProps {
  series: BooksHomeSeries;
  libraryId: number;
  /**
   * What the book to go on with is: "now" for the one in progress, "next" for one that waits,
   * "first" for a series not begun.
   */
  state: "now" | "next" | "first";
  /** "small" inside the panel of the current book. */
  size?: "small" | "large";
}

/** Every number between two books that the library lacks, for the places between their covers. */
function missingBetween(series: BooksHomeSeries, from: number, to: number) {
  return series.missing_positions.filter((position) => position > from && position < to);
}

/**
 * A series as the profile stands in it: its finished books as a small stack, then the book to go
 * on with, larger, then those after it. A number that no book has keeps an empty place.
 */
export default function SeriesRow({ series, libraryId, state, size = "large" }: SeriesRowProps) {
  const t = useT();
  const isNext = (book: Book) => book.item.content_id === series.next_content_id;
  const next = series.books.find(isNext);
  if (!next) return null;
  // A book finished out of turn is in the stack too, not among those that follow.
  const finished = series.books.filter((book) => book.finished && !isNext(book));
  const ahead = series.books.filter((book) => !book.finished || isNext(book));
  const small = size === "small";
  const cover = small ? "[--cover:5.75rem]" : "[--cover:7rem] sm:[--cover:7.5rem]";
  const nextCover = small ? cover : "[--cover:8.75rem] sm:[--cover:9.5rem]";

  let line: ReactNode = null;
  if (state === "now") {
    const missing = series.missing_positions.length;
    if (missing > 0) line = t("web.books.home.missingCount", { count: missing });
  } else {
    line = joinList(series.authors);
  }

  return (
    <div className="grid grid-cols-[minmax(0,1fr)] items-center gap-3 md:grid-cols-[11.5rem_minmax(0,1fr)] md:gap-6">
      <div className="min-w-0">
        <h3 className="text-base leading-snug font-bold text-balance">{series.name}</h3>
        {line ? <p className="text-muted-foreground mt-0.5 text-sm">{line}</p> : null}
        {state === "first" ? (
          <p className="text-muted-foreground text-sm">
            {t("web.books.home.bookCount", { count: series.book_count })}
          </p>
        ) : null}
        {state === "next" ? (
          <p className="mt-2 text-sm font-semibold">
            {t("web.books.home.nextTitle", { title: next.item.title })}
          </p>
        ) : null}
      </div>
      <ul
        className={cn(
          "-m-1 flex items-end gap-3 overflow-x-auto p-1 [scrollbar-width:none]",
          ahead.length > 1 &&
            "[mask-image:linear-gradient(to_right,black_94%,transparent)] rtl:[mask-image:linear-gradient(to_left,black_94%,transparent)]",
        )}
      >
        {finished.length > 0 ? (
          <li className="me-2 shrink-0">
            <FinishedStack
              books={finished.map((book) => book.item)}
              count={series.finished_count}
              cover={cover}
            />
          </li>
        ) : null}
        {ahead.map((book, index) => {
          const before = index === 0 ? undefined : ahead[index - 1];
          const goesOn = index === 0;
          const label =
            goesOn && state !== "first"
              ? t(state === "now" ? "web.books.home.now" : "web.books.home.next")
              : numberText(book.position);
          return (
            <Fragment key={book.item.content_id}>
              {before
                ? missingBetween(series, before.position, book.position).map((position) => (
                    <li key={position} className="shrink-0">
                      <span
                        role="img"
                        aria-label={t("web.books.home.missingBook", {
                          number: numberText(position),
                        })}
                        title={t("web.books.home.missingBook", { number: numberText(position) })}
                        className={cn(
                          "border-foreground/25 block h-(--cover) w-7 rounded-md border-[1.5px] border-dashed",
                          cover,
                        )}
                      />
                      <CoverLabel>{numberText(position)}</CoverLabel>
                    </li>
                  ))
                : null}
              <li className="shrink-0">
                <ViewTransitionLink
                  to={buildItemHref({ contentId: book.item.content_id, libraryId })}
                  itemType={book.item.type}
                  className="group block rounded-md"
                  title={book.item.title}
                >
                  <BookCover
                    item={book.item}
                    alt={book.item.title}
                    className={cn(
                      "transition-transform duration-(--duration-fast) group-hover:-translate-y-0.5",
                      goesOn
                        ? cn(
                            nextCover,
                            "ring-foreground ring-offset-background ring-2 ring-offset-2",
                          )
                        : cover,
                    )}
                  />
                  <CoverLabel strong={goesOn}>{label}</CoverLabel>
                </ViewTransitionLink>
              </li>
            </Fragment>
          );
        })}
      </ul>
    </div>
  );
}

function CoverLabel({ children, strong }: { children: ReactNode; strong?: boolean }) {
  return (
    <span
      className={cn(
        "mt-2 block text-center text-xs leading-4 tabular-nums",
        strong ? "text-foreground font-bold" : "text-muted-foreground",
      )}
    >
      {children}
    </span>
  );
}

/** The last finished books behind each other, with how many the profile finished in all. */
function FinishedStack({
  books,
  count,
  cover,
}: {
  books: BookItem[];
  count: number;
  cover: string;
}) {
  const t = useT();
  return (
    <div role="img" aria-label={t("web.books.home.finishedCount", { count })}>
      <div className={cn("relative flex", cover)}>
        {books.map((book, index) => (
          <BookCover
            key={book.content_id}
            item={book}
            className={cn(
              "brightness-[0.6]",
              index > 0 && "-ms-[calc(var(--cover)*0.5)] shadow-[-4px_0_10px_rgb(0_0_0/0.45)]",
            )}
          />
        ))}
        <span className="absolute end-1.5 top-1.5 flex h-6 items-center gap-0.5 rounded-full bg-emerald-300 ps-1.5 pe-2 text-xs font-extrabold text-emerald-950 tabular-nums">
          <Check className="size-3.5" strokeWidth={3.2} />
          {numberText(count)}
        </span>
      </div>
      <CoverLabel>{t("web.books.home.finished")}</CoverLabel>
    </div>
  );
}
