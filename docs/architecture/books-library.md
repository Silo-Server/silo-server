# Books libraries

A books library (`media_folders.type = 'books'`) holds audiobooks, ebooks, or
both in the same folders. `media_folders.book_formats` says which: `audiobook`,
`ebook`, or both, the default. The type replaced `audiobooks` and `ebooks`;
the migration converted every spelling of those, and each library kept its one
format. Read the formats through `MediaFolder.HasAudiobooks` and `HasEbooks`,
never from the type alone. Manga and podcasts keep their own types.

An older export, restore set, or database backup still names the old types.
`librarykind.Current` converts them on import, and a restored database runs the
migration again. The API refuses them by name.

## Scanning

Each format has its own pipeline: `audiobook_scan.go` and `ebook_scan.go`.
`internal/scanner/books_scan.go` runs the ones the library's formats call for.
A changed file goes to the pipeline of its extension, and a file of a format
the library does not hold is not a scan target. A changed info file (any
`.opf`, or `metadata.json`) scans its folder for every enabled format.

With both formats, one scan works like this:

1. The audiobook walk reads the folders and keeps the listings. The ebook walk
   reuses them, so each folder is listed once. The kept listings are bounded;
   past the limit the ebook walk reads the rest from storage.
2. Both walks finish before either pipeline cleans up. Whether a root is empty,
   and whether an administrator confirmed an emptied one, is decided once from
   the files of both formats. A format that lost its last book is therefore
   cleaned up normally while the other format's books are there, and an
   unreachable or empty root still protects both.
3. Each pipeline marks files missing, and removes memberships, items and trash,
   for its own format only (`BookCleanupScope.OtherFormat`).
4. The scan reports one result and one progress count. When one format fails,
   the other still runs. The scan then fails, and what it changed is announced
   (`PartialBookScanError`).

Lookups of an item by its folder match only the format being scanned, because
an ebook and an audiobook can share a folder.

## PDFs beside audiobooks

Many audiobooks ship a booklet or a map as a PDF. In a library that holds
audiobooks, a PDF belongs to the audiobook, and is not an ebook, when it is:

- in an audiobook's folder: one that holds audio, or whose disc subfolders do;
- in a disc folder or an extras folder (`Bonus`, `Extras`) of such a folder;
- loose in a library root beside an audio file of the same name.

A PDF in any other place is an ebook. That includes one a level above the
audiobook, in an author's or a series' folder. EPUB, MOBI, AZW, AZW3 and FB2
files are always editions, wherever they are.

A PDF that is already cataloged stays an ebook, so adding audio beside it, or
switching audiobooks on, never takes away a book someone is reading. A library
that holds only ebooks imports every PDF.

## Switching a format off

Switching a format off hides its books and stops scanning for them. It changes
no file, item or progress row. Every catalog list requires a library
membership, so `ApplyBookFormatsTx` moves the memberships of those books from
`media_item_libraries` to `book_format_hidden_items`, with their added dates.
Switching the format on moves them back and queues a scan; unchanged files are
not read again.

- **Reads by ID** open an item in no library for a viewer without library
  limits. `notHiddenByBookFormatSQL` closes that for hidden books.
- **Writers.** A trigger on `media_item_libraries` diverts a membership whose
  format is off, so a scan that was already running cannot show the book.
- **Ownership.** A library that hides a book still holds it. Deleting a
  library, and checking who may edit an item, read
  `catalog.LibraryMembershipsWithHidden`.
- **Provider chains** of a hidden format are kept, and left out of the library's
  provider list.

A book that another library also shows stays visible there.

## Changing the type

A library changes to or from `books` only while it holds no files and no items,
because the book and video scanners do not clean up after each other.

## Compatibility APIs

Audiobookshelf clients see the books libraries that hold audiobooks. Jellyfin
clients see no books library and no book.
