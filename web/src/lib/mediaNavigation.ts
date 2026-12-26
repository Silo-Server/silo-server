type PlayableMediaType =
  | "movie"
  | "series"
  | "season"
  | "episode"
  | "book"
  | "audiobook"
  | "ebook"
  | "manga"
  | "podcast";

interface MediaHrefInput {
  contentId: string;
  type: PlayableMediaType;
  libraryId?: number;
  restart?: boolean;
  // In-app path to return to after the reader (manga chapters pass their series
  // page to break the chapter→reader→chapter loop). Routed through the query
  // helper so it is always a proper query param, even when libraryId is absent.
  backTo?: string;
  /** The book that an audiobook or ebook is an edition of. */
  workId?: string;
}

function appendQuery(base: string, params: Record<string, string | number | boolean | undefined>) {
  const search = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value == null || value === false) {
      continue;
    }
    search.set(key, value === true ? "1" : String(value));
  }
  const suffix = search.toString();
  return suffix ? `${base}?${suffix}` : base;
}

export function buildItemHref({
  contentId,
  libraryId,
}: Pick<MediaHrefInput, "contentId" | "libraryId">) {
  return appendQuery(`/item/${encodeURIComponent(contentId)}`, { libraryId });
}

/** The page of a movie box set: its TMDB collection in one library. */
export function buildBoxSetHref({ id, libraryId }: { id: string; libraryId: string | number }) {
  return appendQuery(`/box-sets/${encodeURIComponent(id)}`, { library_id: libraryId });
}

export function buildPlaybackHistoryHref({
  contentId,
  type,
}: {
  contentId: string;
  type: PlayableMediaType | undefined;
}) {
  return appendQuery("/admin/history", {
    [type === "series" ? "series_id" : "media_item_id"]: contentId,
  });
}

export function buildMediaPlayHref({
  contentId,
  type,
  libraryId,
  restart,
  backTo,
  workId,
}: MediaHrefInput) {
  if (type === "movie" || type === "episode") {
    return appendQuery(`/watch/${encodeURIComponent(contentId)}`, { libraryId, restart });
  }
  if (type === "audiobook") {
    // The page of its book plays it. Without the book's ID, the page finds the book first.
    return appendQuery(`/item/${encodeURIComponent(workId ?? contentId)}`, {
      libraryId,
      edition: workId && contentId,
      play: true,
      restart,
    });
  }
  if (type === "ebook") {
    return appendQuery(`/reader/ebook/${encodeURIComponent(contentId)}`, { libraryId, backTo });
  }
  // A book is opened, not played: its page offers its editions. Manga series
  // (and series/season) are not directly playable either: you open the detail
  // page and read an individual chapter (itself an ebook item) from there.
  return buildItemHref({ contentId, libraryId });
}

/** What a card opens. An edition's card carries its book's title and cover, and opens the book. */
export function cardTarget<Type extends string>(item: {
  content_id: string;
  work_id?: string;
  type: Type;
}): { contentId: string; type: Type | "book" } {
  return item.work_id
    ? { contentId: item.work_id, type: "book" }
    : { contentId: item.content_id, type: item.type };
}

interface PlayableCard {
  type: string;
  content_id: string;
  play_content_id?: string;
  book?: { format: "audiobook" | "ebook" };
}

/** What a card's play button starts: a movie, an episode, or the edition of a book used last. */
export function cardPlay(
  item: PlayableCard,
):
  | { contentId: string; type: "movie" | "episode" | "audiobook" | "ebook"; workId?: string }
  | undefined {
  const contentId = item.play_content_id;
  if (!contentId) return undefined;
  if (item.type === "book") {
    return item.book && { contentId, type: item.book.format, workId: item.content_id };
  }
  return { contentId, type: item.type === "movie" ? "movie" : "episode" };
}

export function isVideoWatchHref(href: string) {
  return href.startsWith("/watch/");
}
