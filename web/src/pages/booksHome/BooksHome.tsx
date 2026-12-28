import { useState, type ReactNode } from "react";
import { Link } from "react-router";
import { BookOpen, ChevronRight, Play } from "lucide-react";

import type { BookFormat } from "@/api/types";
import { BookFormatIcons } from "@/components/BookCardLine";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import type { BookItem, BooksHome as Home, BooksHomeSeries } from "@/hooks/queries/booksHome";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { buildItemHref, buildMediaPlayHref, cardPlay } from "@/lib/mediaNavigation";
import { cn } from "@/lib/utils";
import BookCover from "./BookCover";
import CurrentBook, { BookPanel, SecondButton } from "./CurrentBook";
import SeriesRow from "./SeriesRow";

/** How many series show before "Show more". */
const SERIES_SHOWN = 3;

interface BooksHomeProps {
  home: Home;
  libraryId: number;
  /** The heading of the series to go on with: that of the library's own row. */
  seriesTitle: string;
  /** The one format that the page shows, if it shows one. */
  format?: BookFormat;
}

/**
 * The top of a books library's page: the book in progress, the next one of each series, the
 * watchlist, and what the profile finished this year. A profile that has begun nothing gets a
 * book and a few series to start with. Parts with nothing to show are left out.
 */
export default function BooksHome({ home, libraryId, seriesTitle, format }: BooksHomeProps) {
  const t = useT();
  const { suggested, finished } = home;
  // The suggestion is the first of the watchlist, which would show it twice.
  const watchlist = suggested?.reason === "watchlist" ? home.watchlist.slice(1) : home.watchlist;
  return (
    <div className="space-y-11 px-4 pt-4 sm:px-6 lg:px-10 xl:px-12">
      <CurrentBook
        books={home.inProgress}
        series={home.currentSeries}
        libraryId={libraryId}
        format={format}
      />
      {suggested ? (
        <SuggestedBook item={suggested.item} reason={suggested.reason} libraryId={libraryId} />
      ) : null}
      <SeriesRows
        title={seriesTitle}
        format={format}
        series={home.nextInSeries}
        libraryId={libraryId}
        state="next"
      />
      <SeriesRows
        title={t("web.books.home.startSeries")}
        format={format}
        series={home.newSeries}
        libraryId={libraryId}
        state="first"
      />
      {watchlist.length + finished.items.length > 0 ? (
        <div
          className={cn(
            "grid grid-cols-[minmax(0,1fr)] gap-11",
            watchlist.length > 0 &&
              finished.items.length > 0 &&
              "lg:grid-cols-[minmax(0,1fr)_20rem]",
          )}
        >
          <Watchlist items={watchlist} libraryId={libraryId} />
          <FinishedThisYear finished={finished} libraryId={libraryId} />
        </div>
      ) : null}
    </div>
  );
}

function Heading({ title, link }: { title: string; link?: { to: string; label: string } }) {
  return (
    <div className="mb-4 flex items-baseline justify-between gap-4">
      <h2 className="text-xl font-semibold tracking-tight">{title}</h2>
      {link ? (
        <Link
          to={link.to}
          className="text-muted-foreground hover:text-foreground inline-flex shrink-0 items-center gap-1 text-sm font-medium transition-colors"
        >
          {link.label}
          <ChevronRight className="size-4" />
        </Link>
      ) : null}
    </div>
  );
}

function SeriesRows({
  title,
  format,
  series,
  libraryId,
  state,
}: {
  title: string;
  format?: BookFormat;
  series: BooksHomeSeries[];
  libraryId: number;
  state: "next" | "first";
}) {
  const t = useT();
  const [all, setAll] = useState(false);
  if (series.length === 0) return null;
  const shown = all ? series : series.slice(0, SERIES_SHOWN);
  return (
    <section>
      <Heading
        title={title}
        link={{
          to: `/library/${libraryId}?tab=library&type=series${format ? `&format=${format}` : ""}`,
          label: t("web.books.home.allSeries"),
        }}
      />
      <ul className="divide-border/60 border-border/60 divide-y border-t">
        {shown.map((row) => (
          <li key={row.name} className="py-5">
            <SeriesRow series={row} libraryId={libraryId} state={state} />
          </li>
        ))}
      </ul>
      {series.length > shown.length ? (
        <button type="button" onClick={() => setAll(true)} className="pill pill-secondary">
          {t("web.books.home.showMore")}
        </button>
      ) : null}
    </section>
  );
}

function SuggestedBook({
  item,
  reason,
  libraryId,
}: {
  item: BookItem;
  reason: "watchlist" | "recently_added";
  libraryId: number;
}) {
  const t = useT();
  const { data } = useCatalogItemDetail(item.content_id, libraryId);
  const play = cardPlay(item);
  const listens = play?.type === "audiobook";
  let start: ReactNode = null;
  if (play) {
    start = (
      <Link to={buildMediaPlayHref({ ...play, libraryId })} className="pill pill-primary">
        {listens ? <Play className="size-4 fill-current" /> : <BookOpen className="size-4" />}
        {t(listens ? "web.books.home.startListening" : "web.books.home.startReading")}
      </Link>
    );
  }
  return (
    <section>
      <BookPanel
        item={item}
        libraryId={libraryId}
        line={t(
          reason === "watchlist" ? "web.books.home.onWatchlist" : "web.books.home.recentlyAdded",
        )}
      >
        {item.overview ? (
          <p
            dir="auto"
            className="bidi-text text-foreground/80 mt-4 line-clamp-3 max-w-2xl text-sm leading-relaxed"
          >
            {item.overview}
          </p>
        ) : null}
        <div className="mt-5 flex flex-col gap-2.5 sm:flex-row sm:flex-wrap">
          {start}
          <SecondButton
            // The button is for the format that the first one does not open.
            item={{
              ...item,
              type: play && !listens ? "ebook" : "audiobook",
              work_id: item.content_id,
            }}
            book={data?.content_id === item.content_id ? data : undefined}
            libraryId={libraryId}
          />
        </div>
      </BookPanel>
    </section>
  );
}

function Watchlist({ items, libraryId }: { items: BookItem[]; libraryId: number }) {
  const t = useT();
  if (items.length === 0) return null;
  return (
    <section className="min-w-0">
      <Heading
        title={t("web.books.home.watchlist")}
        link={{ to: "/watchlist", label: t("web.books.home.viewAll") }}
      />
      <ul className="-m-1 flex items-start gap-5 overflow-x-auto p-1 [scrollbar-width:none]">
        {items.map((item) => (
          <li key={item.content_id} className="w-min shrink-0">
            <ViewTransitionLink
              to={buildItemHref({ contentId: item.content_id, libraryId })}
              itemType={item.type}
              className="block rounded-md"
            >
              <BookCover item={item} className="[--cover:10rem] sm:[--cover:11rem]" />
              <span className="mt-2.5 line-clamp-2 text-sm leading-snug font-semibold">
                {item.title}
              </span>
              {item.authors?.length ? (
                <span className="text-muted-foreground mt-0.5 line-clamp-1 text-xs">
                  {joinList(item.authors)}
                </span>
              ) : null}
            </ViewTransitionLink>
            {item.book ? (
              <span className="text-muted-foreground mt-1.5 block">
                <BookFormatIcons formats={item.book.formats} />
              </span>
            ) : null}
          </li>
        ))}
      </ul>
    </section>
  );
}

function FinishedThisYear({
  finished,
  libraryId,
}: {
  finished: Home["finished"];
  libraryId: number;
}) {
  const t = useT();
  if (finished.items.length === 0) return null;
  return (
    <section className="min-w-0">
      <Heading
        title={t("web.books.home.finishedInYear", { year: String(finished.year) })}
        link={{ to: "/history", label: t("web.books.home.bookCount", { count: finished.count }) }}
      />
      {/* Two rows of covers; more of them are a click away. */}
      <ul className="flex max-h-[11rem] flex-wrap gap-2 overflow-hidden p-px">
        {finished.items.map((item) => (
          <li key={item.content_id}>
            <ViewTransitionLink
              to={buildItemHref({ contentId: item.content_id, libraryId })}
              itemType={item.type}
              title={item.title}
              className="block rounded-md"
            >
              <BookCover item={item} alt={item.title} className="[--cover:5.25rem]" />
            </ViewTransitionLink>
          </li>
        ))}
      </ul>
    </section>
  );
}
