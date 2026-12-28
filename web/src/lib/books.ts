import type { AudiobookRelatedItem, BookDetail, BookEdition, ItemDetail } from "@/api/types";
import type { AudiobookFile } from "@/lib/audiobooks/types";
import { thumbhashAspectRatio } from "@/lib/thumbhash";

type BookPerson = BookDetail["authors"][number];

function creditedPeople(item: ItemDetail, job: string): BookPerson[] {
  return item.crew.filter((credit) => credit.job.toLowerCase() === job);
}

/** The people of the first list that names anybody. */
function namedPeople(...lists: Array<BookPerson[] | undefined>): BookPerson[] {
  for (const list of lists) {
    const named = (list ?? []).filter((person) => person.name.trim() !== "");
    if (named.length > 0) return named;
  }
  return [];
}

/** An audiobook or ebook that has no book yet, such as a manga chapter, as its own only edition. */
function loneEdition(item: ItemDetail): BookEdition {
  const audio = item.type === "audiobook";
  const progress =
    item.user_data && "position_seconds" in item.user_data ? item.user_data : undefined;
  const position = progress?.position_seconds ?? 0;
  const length = item.audiobook?.total_duration_seconds || progress?.duration_seconds || 0;
  // A finished audiobook has a position only while it is played again.
  const partWay = position > 0 && length > 0 && position < length;
  let begin = 0;
  const chapters: BookEdition["chapters"] = [];
  for (const version of audio ? item.versions : []) {
    for (const chapter of version.chapters ?? []) {
      chapters.push({
        index: chapters.length,
        title: chapter.title,
        start_seconds: begin + chapter.start_seconds,
        end_seconds: begin + chapter.end_seconds,
        file_id: String(version.file_id),
      });
    }
    begin += version.duration ?? 0;
  }
  return {
    content_id: item.content_id,
    format: audio ? "audiobook" : "ebook",
    narrators: namedPeople(item.audiobook?.narrators, creditedPeople(item, "narrator")),
    publisher: (item.audiobook ?? item.ebook)?.publisher || item.studios[0],
    year: item.year || undefined,
    duration_seconds: audio ? length || begin || undefined : undefined,
    // An ebook file's duration is its number of pages.
    page_count: audio ? undefined : item.versions[0]?.duration || undefined,
    files: item.versions.map((version) => ({
      file_id: String(version.file_id),
      file_name: version.file_name,
      file_path: version.file_path,
      container: version.container,
      file_size: version.file_size,
      duration_seconds: audio ? version.duration : undefined,
      library_id: "",
    })),
    chapters,
    played: progress?.played ?? false,
    progress_ratio: partWay ? position / length : undefined,
    position_seconds: audio && partWay ? position : undefined,
  };
}

function relatedBooks(entries: AudiobookRelatedItem[] | undefined) {
  return (entries ?? []).map((entry) => ({ ...entry, played: entry.played ?? false }));
}

/** What the page of a book, or of an audiobook or ebook without one, shows. */
export function bookOf(item: ItemDetail): BookDetail {
  if (item.book) return item.book;
  const edition = loneEdition(item);
  const extension = item.audiobook ?? item.ebook;
  const { format, content_id: id } = edition;
  const entries = relatedBooks(extension?.series?.entries);
  return {
    formats: [format],
    format,
    play_content_ids: { [format]: id },
    authors: namedPeople(extension?.authors, creditedPeople(item, "author")),
    narrators: edition.narrators,
    series: extension?.series?.name
      ? {
          name: extension.series.name,
          index: entries.find((entry) => entry.content_id === id)?.series_index,
          entries,
        }
      : undefined,
    related: {
      also_by_author: relatedBooks(extension?.related.also_by_author),
      similar: relatedBooks(extension?.related.similar),
    },
    editions: [edition],
  };
}

/** An audiobook's files as the player takes them: each with its own chapters, from its own start. */
export function playerFilesOf(edition: BookEdition): AudiobookFile[] {
  let begin = 0;
  return edition.files.map((file) => {
    const start = begin;
    const duration = file.duration_seconds ?? 0;
    begin += duration;
    return {
      id: Number(file.file_id),
      path: file.file_name ?? "",
      duration_seconds: duration,
      chapters: edition.chapters
        .filter((chapter) => chapter.file_id === file.file_id)
        .map((chapter) => ({
          index: chapter.index,
          title: chapter.title ?? "",
          start_seconds: chapter.start_seconds - start,
          end_seconds: chapter.end_seconds - start,
          source: "embedded",
        })),
    };
  });
}

/** A begun book never reads 0% or 100%. */
export function partWayPercent(ratio: number): number {
  return Math.min(99, Math.max(1, Math.round(ratio * 100)));
}

const BOOK_TYPES: ReadonlySet<string> = new Set(["book", "audiobook", "ebook"]);

/** Between an upright cover, about 2 to 3, and a square one. */
const SQUARE_COVER_RATIO = 0.84;

/**
 * Whether a card's cover is square, as audiobooks are sold, rather than upright. The server names
 * no shape, but the cover's thumbhash tells it before the image loads. Without one, only a book
 * that is an audiobook and nothing else is taken to be square. Other titles have upright posters.
 */
export function hasSquareCover(item: {
  type: string;
  work_id?: string;
  poster_thumbhash?: string;
  book?: { formats: string[] };
}): boolean {
  if (!BOOK_TYPES.has(item.type)) return false;
  const ratio = thumbhashAspectRatio(item.poster_thumbhash);
  if (ratio !== null) return ratio >= SQUARE_COVER_RATIO;
  if (item.type === "audiobook") return !item.work_id;
  return item.book?.formats.length === 1 && item.book.formats[0] === "audiobook";
}
