import type { BookFormat } from "@/api/types";

/** Every format a books library can hold, in the server's order. */
export const BOOK_FORMATS: readonly BookFormat[] = ["audiobook", "ebook"];

/** The library type that holds audiobooks, ebooks or both; its formats say which. */
const BOOKS_TYPE = "books";

/** The members of a library that say what it holds. */
export interface LibraryContents {
  type: string;
  book_formats?: readonly BookFormat[];
}

export function isBooksLibraryType(type: string): boolean {
  return type === BOOKS_TYPE;
}

/** Whether the library is a books library that holds books of this format. */
export function holdsBookFormat(library: LibraryContents, format: BookFormat): boolean {
  return (
    isBooksLibraryType(library.type) && (library.book_formats ?? BOOK_FORMATS).includes(format)
  );
}

/**
 * What a library's own pages list: its type or, for a books library that holds one format, that
 * format ("audiobook" or "ebook"), which has its own tabs, sorts and wording.
 */
export function libraryPageKind(library: LibraryContents): string {
  if (!isBooksLibraryType(library.type)) return library.type;
  const formats = library.book_formats ?? BOOK_FORMATS;
  return formats.length === 1 ? formats[0]! : library.type;
}

/** Whether a libraryPageKind is that of a books library, with one format or both. */
export function isBooksPageKind(kind: string): boolean {
  return isBooksLibraryType(kind) || (BOOK_FORMATS as readonly string[]).includes(kind);
}
