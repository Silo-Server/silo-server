# Books libraries

A Books library (`media_folders.type = 'books'`) holds audiobooks, ebooks, or
both in the same folders. `media_folders.book_formats` controls which formats
are enabled: `audiobook`, `ebook`, or both (the default). Always read enabled
formats through `MediaFolder.HasAudiobooks` and `HasEbooks`, never from `type`
alone. Manga and podcasts keep their own library types.

The `books` type replaces `audiobooks` and `ebooks`. The migration converted
every legacy spelling of those types, preserving each library's single format.
Older exports, restore sets, and database backups can still name the old types:
`librarykind.Imported` converts them on import, and a restored database runs
the migration again. The API refuses the old type names.

Because older servers accepted any string as a library type, a library could
already be typed `books` while holding videos. If such a library holds any file
or item, the migration renames it to `books-video` (an unrecognized type that
scans as video as before); an empty one becomes a Books library.

## Scanning

Each format has its own scanner pipeline (`audiobook_scan.go` and
`ebook_scan.go`), and `internal/scanner/books_scan.go` runs whichever pipelines
the library's formats enable. A changed file goes to the pipeline for its
extension; files of a disabled format are not scan targets. A changed info file
(any `.opf` file or `metadata.json`) scans its folder for every enabled format.
When an audiobook and an ebook share a folder, its `metadata.opf` and
`metadata.json` describe both.

When both formats are enabled, one scan runs in this order:

1. The audiobook walk reads the folders and caches the directory listings. The
   ebook walk reuses those listings so each folder is listed once. Cached
   listings are bounded; past the limit, the ebook walk reads the rest from
   storage.
2. Both formats share the inventory timestamp taken before the audiobook walk,
   so cleanup ignores files added while the walks ran.
3. Both walks finish before either pipeline runs cleanup. Whether a root is
   empty, and whether an administrator confirmed an emptied root, is decided
   once from the files of both formats. A format that lost its last book is
   therefore cleaned up normally while the other format's books remain, and an
   unreachable or empty root still protects both.
4. Each pipeline marks files missing and removes memberships, items, and trash
   for its own format only (`BookCleanupScope.Format`).
5. The scan reports one combined result and progress count. If one format
   fails, the other still runs; the overall scan fails and announces what did
   change (`PartialBookScanError`).

A library's formats or type can change mid-scan. Before writing or removing a
book, a pipeline calls `catalog.LockShownFormatTx`, which locks the library row
and checks whether it is still a Books library showing that format. If not, the
pipeline does not write or remove that book, and the scan does not fail. The
format change itself hides the book and keeps its file, edition, and progress.
Cleanup of the other format goes on. A deleted-file event runs this check before
inspecting the library root, so a file of a hidden format never triggers an
empty-root report. If audiobooks are enabled during an ebook-only scan, that
scan skips every PDF new to the library and leaves it to the scan queued by the
format change to decide whether the PDF is an ebook.

Folder-based item lookups match only the format currently being scanned,
because an audiobook and an ebook can share a folder.

## PDFs beside audiobooks

Many audiobooks ship a booklet or map as a PDF. In a library that enables
audiobooks, a PDF belongs to the audiobook (and is not cataloged as an ebook)
when it sits:

- in an audiobook's folder (one that holds audio, or whose disc subfolders do);
- in a disc subfolder or an extras subfolder (`Bonus`, `Extras`) of such a
  folder;
- loose in a library root beside an audio file of the same name.

Only audio files the scan accepts count; audio excluded by `.siloignore` or an
ignore rule does not make a folder an audiobook folder.

If the scan cannot read all of the audio in such a location, any uncataloged
PDF there stays undecided: nothing is stored, nothing counts as failed, and the
first scan that can read the audio decides.

A PDF anywhere else is an ebook, including one a level above an audiobook in an
author or series folder. EPUB, MOBI, AZW, AZW3, and FB2 files are always
cataloged as editions, wherever they sit.

A PDF that is already cataloged stays an ebook, so adding audio beside it or
enabling audiobooks never takes away a book someone is reading. A library that
enables only ebooks imports every PDF.

An existing PDF ebook can also be moved beside an audiobook. During the walk,
`markCompanionPDFs` flags PDFs in audiobook locations and notes which ones
match the size and modification time of a cataloged ebook. The ebook scan
resolves those matches like
[any moved ebook](audiobook-metadata.md#which-item-a-book-is), never by what
the PDF says about itself; a moved ebook keeps its catalog row and reading
progress. For the other companion PDFs, the scan stores nothing and counts no
failure. They still count as files on disk when cleanup looks for missing files
and empty roots. Companion PDFs also
do not count as a second ebook in their folder, so an ebook beside them keeps
using the folder's `metadata.opf` or `metadata.json`; a PDF ebook that was
moved there counts as a folder ebook starting on the next scan.

One case waits for the next full scan: if the last audio file in a folder is
deleted and only that path is scanned, any remaining PDF is not imported yet
because nothing in that single-path scan reads the folder's other files.

## Switching a format off

Switching a format off hides its books and stops scanning for them without
changing any file, item, or progress row. Because every catalog listing
requires a library membership, `ApplyBookFormatsTx` moves the memberships of
those books from `media_item_libraries` to `book_format_hidden_items`, keeping
their added dates. Switching the format back on moves them back and queues a
scan; unchanged files are not re-read. A book that another library still shows
stays visible there.

- **Reads by ID.** Normally, a viewer without library limits can open an item
  in no library by ID. `notHiddenByBookFormatSQL` (included in
  `ApplyItemAccess`) blocks this for hidden editions and for books whose
  editions are all hidden.
- **Files.** A book can have files in multiple libraries. Each file is visible
  only if its own library enables the format of the item it belongs to
  (`FileHiddenByFormatSQL`). Files loaded by `FileRepository` carry this in
  `MediaFile.HiddenByFormat` (checked by `FileAllowedByAccess`), and SQL
  queries apply `MediaFileAccessSQL`. Any new read that lists or serves a file
  must use one of the two.
- **Precomputed views.** Materialized views keep a hidden library's audiobook
  groups until their next refresh, so queries skip them for any library that
  hides audiobooks.
- **Writers.** A trigger on `media_item_libraries` diverts memberships for a
  disabled format into `book_format_hidden_items`, so a scan already in flight
  cannot expose a hidden book.
- **Ownership.** A library that hides a book still owns it. Library deletion
  and curation permission checks read `catalog.LibraryMembershipsWithHidden`.
- **Exports.** Exports include hidden memberships with their added dates. On
  import, they are inserted as memberships and diverted back by the trigger.
- **Provider chains.** Hidden formats keep their saved provider chains, which
  are omitted from the library's provider list unless the read names that
  format.

## The home of a books library

A books library's home page is about the reader, not catalogue rows: what the profile is reading or listening to, their place in each series, their watchlist, and what they finished this year. One read (`GET /api/v2/library/{id}/books-home`) serves web, Apple, Android, and TV clients so every client follows the same rules.

Series are matched by name without case, as in the rest of the catalog. Any series with a book in progress is left out of `next_in_series` so an active book is not repeated as the next of its series; the first started book shows its series once as `current_series`. Because total series length is not known, `book_count` counts only visible books in the library, and missing numbers are counted only between known books. Gaps longer than ten consecutive numbers are left out, since such series use another scheme such as years.

Listening and reading places stay separate and are never synced. Each started book appears once in `in_progress` for the format used last, while opening the other format keeps its own place.

Every part applies the viewer's access and format limits, so counts, series books, and gaps reflect only what that viewer may see. Parts follow the library's Continue and Next in Your Series rows. A profile that has begun nothing gets a suggestion (from the watchlist, or else the newest book) and series to start.

A library with both formats can also be viewed in one format at a time, under a single rule: the page shows what it would if the library held only that format. The server enforces this by hiding the other format's editions in `AccessFilter.InBookFormat`, so every row and list follows without code of its own. What the profile did in the other format still counts for its place in a series (after reading book 1 as an ebook, book 2 is next under Audiobooks), while `finished` lists only books finished in the chosen format, and a book the library holds only in the other format is not counted as missing. On the web, a library holding both formats shows an All / Audiobooks / Ebooks switch in the library header (below it on a narrow screen) on Home and Library, not Collections; a single-format library has no switch. The choice covers the Books home, rows and their See All pages, and the Books, Series, Authors, and Narrators lists (Ebooks has no Narrators tab), stays from tab to tab, and is remembered with the rest of the page.

## Changing the type

A library can change to or from `books` only while it holds no files and no
items, because the book and video scanners do not clean up after each other.
`LockFolderForUpdateTx` checks this after locking the library row, for both
library edits and catalog imports that overwrite the library. Changing a
library to `books` without naming formats enables both.

## Compatibility APIs

Audiobookshelf clients see Books libraries that enable audiobooks. An
audiobook's files include the other files in its folder: a companion PDF stays
with the audiobook, whereas an ebook cataloged as its own item is left out for
viewers who may not see that item. Jellyfin clients see no Books library and no
books.
