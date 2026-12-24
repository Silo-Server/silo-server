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
}: MediaHrefInput) {
  if (type === "movie" || type === "episode") {
    return appendQuery(`/watch/${encodeURIComponent(contentId)}`, { libraryId, restart });
  }
  if (type === "audiobook") {
    return appendQuery(`/item/${encodeURIComponent(contentId)}`, {
      libraryId,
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

/**
 * The movie or episode a card's play button starts. A book names the edition its page would open,
 * which the video player can't play.
 */
export function cardVideoId(item: { type: string; play_content_id?: string }): string | undefined {
  return item.type === "book" ? undefined : item.play_content_id;
}

export function isVideoWatchHref(href: string) {
  return href.startsWith("/watch/");
}
