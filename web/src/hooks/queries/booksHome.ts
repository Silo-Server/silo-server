import { useQuery } from "@tanstack/react-query";

import type { SectionItem } from "@/api/types";
import { v2 } from "@/api/v2/request";
import { catalogItemFromV2 } from "@/api/v2/catalog";
import type { components } from "@/api/v2/schema";
import { artworkQuery } from "@/lib/artworkWidths";
import { sectionKeys } from "./keys";

type BooksHomeV2 = components["schemas"]["BooksHome"];
type SeriesV2 = components["schemas"]["BooksHomeSeries"];

/** A book's card with the names under its title. */
export type BookItem = SectionItem & { authors?: string[] };

export interface BooksHomeSeries extends Omit<SeriesV2, "books"> {
  books: { position: number; finished: boolean; item: BookItem }[];
}

export interface BooksHome {
  inProgress: BookItem[];
  currentSeries?: BooksHomeSeries;
  nextInSeries: BooksHomeSeries[];
  newSeries: BooksHomeSeries[];
  suggested?: { reason: "watchlist" | "recently_added"; item: BookItem };
  watchlist: BookItem[];
  finished: { year: number; count: number; items: BookItem[] };
}

const itemOf = (item: BooksHomeV2["watchlist"][number]): BookItem => ({
  ...catalogItemFromV2(item),
  authors: item.authors,
});

const seriesOf = (series: SeriesV2): BooksHomeSeries => ({
  ...series,
  books: series.books.map((book) => ({ ...book, item: itemOf(book.item) })),
});

function booksHomeFromV2(home: BooksHomeV2): BooksHome {
  return {
    inProgress: home.in_progress.map(itemOf),
    currentSeries: home.current_series && seriesOf(home.current_series),
    nextInSeries: home.next_in_series.map(seriesOf),
    newSeries: home.new_series.map(seriesOf),
    suggested: home.suggested && {
      reason: home.suggested.reason,
      item: itemOf(home.suggested.item),
    },
    watchlist: home.watchlist.map(itemOf),
    finished: { ...home.finished, items: home.finished.items.map(itemOf) },
  };
}

/** What a profile reads and listens to in a books library, and what comes next. */
export function useBooksHome(libraryId: number, enabled: boolean) {
  return useQuery({
    queryKey: sectionKeys.booksHome(libraryId),
    queryFn: ({ signal }) =>
      v2("GET /api/v2/library/{id}/books-home", {
        path: { id: String(libraryId) },
        query: {
          ...artworkQuery("bookRow"),
          tz: Intl.DateTimeFormat().resolvedOptions().timeZone,
        },
        signal,
      }).then(booksHomeFromV2),
    enabled: enabled && libraryId > 0,
    staleTime: 60_000,
  });
}
