# Audiobook metadata ownership

Two writers fill an audiobook's `media_items` row. The scanner
(`internal/scanner/audiobook_scan.go`) reads the book's info files
(`metadata.json` and `.opf`), media tags, and folder names on every scan that
sees a change. The enricher (`internal/audiobooks/enrichment.go`) writes a
metadata provider's record once, when it matches the book. Each field has one
owner, so a rescan never leaves a book describing two sources.

## Matched means a provider identity

A book is provider-matched when any of these holds:

- it has a `media_item_provider_ids` row other than `asin` (the scanner stores
  the ASIN tag as an `asin` row, so that row alone is not a match);
- its last enrichment outcome in `audiobook_enrichment_state` is `success`,
  which covers an automatic match that stored only the ASIN, such as a lookup
  by the tagged ASIN or a match whose provider ID another item already owns;
- its `status` is `matched`, which Match Item writes through the metadata
  pipeline in the same transaction as the match, whatever IDs it carries.

`catalog.AudiobookProviderMatchedWhere` is the one predicate; the scanner and
the admin unmatched list both use it.

## Who owns which field

Admin field locks win over both writers. The series lock (`18`,
`metadata.FieldSeries`) keeps a book's series and its position from the
tags; the other locks are the shared `metadata.MetadataField` ones.

| Field | Unmatched book | Matched book |
| --- | --- | --- |
| Title, original title, series | tags, then the book's path | tags, then the book's path (the enricher never writes them) |
| Year, genres, studios | tags; year follows the tag even when the tag is empty, genres and studios merge | provider; tags fill only an empty field |
| Authors, narrators | every tagged author and narrator (multi-value tags are split) replaces the stored credits when they differ | provider; tagged credits are added only for a kind (author or narrator) the book has no credit for |
| Release date | tags; a date tag that reads as a date or year replaces the stored date, and a missing or unreadable tag keeps it | provider; tags fill only an empty field |
| Overview, language | tags fill an empty field | provider; tags fill only an empty field |
| Cover | the folder image or embedded art | unchanged; a provider poster fills only a missing cover |
| Runtime | the active files | the active files |

A match replaces credits per kind: only the kinds the provider names. A
provider without narrators keeps the narrators from the tags. A record
reached through the book's tagged ASIN is matched even when its narrators
contradict the narrator tag (taggers often write the author there), so its
narrators replace the tagged ones like any other match's. The credits are
written in the same transaction as the rest of the match and its `success`
outcome. When any part of that write fails, the transaction rolls back and the
failure is recorded like a provider failure, so the book stays unmatched and
is retried under the enrichment backoff. When the
enricher writes a poster it also writes that poster's thumbhash, empty for an
uncached remote URL, which image caching fills in later.

Wherever this document says tags, it means what the book's own files say: its
[info files](#info-files), then its media tags, then its path, as
[Reading the folders](#reading-the-folders) describes. The table describes a
book's first read (before `book_info_files` has a record for it). On an
unmatched book, a value from an info file then also replaces the stored
overview, language, genres, studios, and release date.

After that first read, the files change a field only when their value for it
changes (`filesChange`), so an unlocked admin edit survives an info file
rewritten with the same content. `book_info_files.applied` stores what the files
gave at the last read, each field taken from the highest-precedence source that
provided it. For the title, overview, language, genres, studios, dates, series,
and credits of an unmatched ebook or audiobook:

- Same value as the last read: the field stays as it is, whatever it holds.
- Different value: the field takes the new value.
- Value removed: the field is emptied only if it still holds the last read's
  value.

On a matched audiobook, this rule decides the title and series, which a match
does not own. A default sort title follows the title; any other stays. A `reset`
starts again from a first read.

The scanner stores the files' ASIN as an `asin` row in
`media_item_provider_ids`. On an unmatched book, a corrected ASIN (whether from
an info file, media tag, or folder name) replaces the ASIN the files gave
before. If another audiobook already holds the new ASIN, the old one is still
removed, leaving this book without an ASIN rather than keeping the superseded
one. An ASIN the files never gave stays. On a matched book, the files only fill
a missing ASIN.

Each book path's ISBN is kept in `book_info_files.isbn` (ISBN-13). An
audiobook's ISBN goes no further: it is often the print edition's, so it does
not count as a match, steer matching, or contradict a provider match. For an
unmatched ebook, the `isbn` row in `media_item_provider_ids` comes from its
present files (the most recently read file wins when they differ) and is removed
when no file gives an ISBN. On a matched ebook, the files only fill a missing
ISBN.

The sweep does not run again on a matched book. A book whose fields were
mixed before this rule existed stays that way until an admin runs an item's
Refresh Metadata in `reset` mode or Match Item.

### Which item a book is

Before reading a book's files, the scanner determines which item the book
belongs to and loads what its last read said (`internal/scanner/book_home.go`).
It checks these in order and takes the first that applies:

1. The item whose present files are at this path, or whose files went missing
   from this path (for example, after a dropped disk) and match the files here
   now in count, size, and modification time.
2. When a folder is renamed or moved, the item in the same library with the
   exact same files (`findMovedAudiobook`): the same file
   count as its last read wrote, matching sizes and modification times, and none
   of the files still at their old paths. If exactly one item matches, the
   scanner reuses it regardless of its credits, year, or [work ids](#work-ids),
   since people often rename a folder to fix those. A copy whose original is
   still on disk becomes its own book. `idx_media_files_book_size` serves the
   lookup. Moved ebook files are recognized the same way.
3. The item whose files went missing from this path, when the files here now
   differ and this was the last path the item was at. If the item has moved on
   since, this path makes no claim on it: what is here now is another book.
4. For an audiobook, the item with the same recording (described below); for an
   ebook, the item of [another format](#which-files-are-one-ebook).

A file counts as gone from its old path only when its library root is reachable
and not empty (`bookProbes.gone`). If a folder above it is empty, that folder
must have changed since the file was indexed; otherwise it may be a dropped
mount or unplugged disk rather than a move. A file row marked missing proves
nothing on its own, since a scan marks files missing on a dropped mount just as
it does after a move or deletion. If the file's library root was removed from
the library settings, there is no root to check, so the nearest folder above the
file that still exists gets the same empty-folder check.

When an admin merges two audiobooks into one item while both folders stay on
disk, each folder keeps its own last read and is compared only against it. The
scanner reuses and replaces another path's last read only when the book moved
from that path. That move also removes the item's claim on the old path
(`media_item_roots`).

The publishing transaction resolves the item again under its locks. If the
answer changed because another scan or an admin's merge ran in the meantime,
the scanner reprocesses the book from the start with the new answer.

If no item or more than one qualifies in step 2 (for example, when the files were
edited too), the scanner falls back to looking for the same recording under another
path. It reuses an item only when the item's credits contain every tagged
credit, the item's indexed files are gone from disk, and its files do not name a
different work. The year it compares is the tag year stored on the files
(`media_files.base_year`), not `media_items.year`, which a match owns. Files
indexed before `base_year` existed hold 0 until their folder is rewritten; for
those the check falls back to `media_items.year`. This second check depends on
the stored author and narrator matching the tags, so a matched book whose
provider spells them differently gets a new item when its folder is renamed and
its files change as well.

Ebooks in step 2 can have exact duplicate files. When one new file matches
several missing files, the missing file with the same file name wins. When
several new files match one missing file, a copy outside an
[audiobook's place](books-library.md#pdfs-beside-audiobooks) takes priority,
then the unique copy with the old file name; if that leaves no single match, no
file takes the item. Single-file scan events do not search for other copies.

## Info files

This section applies to ebooks as well. `internal/scanner/book_info.go` parses
info files; `book_info_files.go` decides which files apply to a book. In order
of trust:

1. `<book name>.opf`: the OPF file named after the book's file or, for an
   audiobook in a folder, after its single audio file, then the folder.
2. `metadata.json`, as Audiobookshelf writes it.
3. `metadata.opf`, as Calibre writes it.

Each field comes from the first file that provides it, so an empty value never
hides one from a lower-ranked file or from the media tags. `metadata.json`
outranks `metadata.opf` because Audiobookshelf ranks them that way: a folder
with both was usually edited in Audiobookshelf.

`metadata.json` and `metadata.opf` describe a folder, so they apply only when
the folder holds one book. For ebooks, files that share a name (`Title.epub`,
`Title.mobi`) are one book; if any other ebook is in the folder, neither
`metadata.json` nor `metadata.opf` is used. An audiobook folder is one book; its
disc folders are not searched. A loose audiobook in a library root reads only
the OPF named after it.

Supported fields:

- **OPF** (OPF 2 and 3, with or without namespace prefixes): title, authors
  (creators with role `aut` or no role), narrators (role `nrt`, or a Calibre
  `#narrators` column), description, publisher, date, language, subjects, the
  first series with its position, ISBN, ASIN, and work ids. Calibre writes an
  identifier as `opf:scheme="OPENLIBRARY"` in OPF 2 and as
  `openlibrary:OL45804W` in OPF 3.
- **JSON**, flat or nested under `metadata`: `title`, `authors`, `narrators`,
  `series` (the first, as `Name #1.5`), `genres`, `publishedYear`,
  `publishedDate`, `publisher`, `description`, `isbn`, `asin`, `language`.
  `subtitle`, `tags`, `chapters`, `explicit`, and `abridged` are not read.

Text may be UTF-8, UTF-16, or (for OPF) any encoding the file declares; anything
else is read as Windows-1252.

A value counts as missing, so the next source supplies the field, when it is:

- Calibre's placeholder: the author or title "Unknown" (in any of the interface
  languages listed in `calibreUnknown`) or the date `0101-01-01`. Inside an
  ebook's embedded metadata, a placeholder author counts as missing too, but a
  title of "Unknown" is kept so a book actually called "Unknown" keeps its name;
- a language `internal/lang` does not know. Known languages, including those in
  tags inside the book, are stored as their two-letter code: `eng`, `English`,
  and `en-US` all become `en`;
- something PostgreSQL cannot store: a year 0, or a title, name, or other
  indexed text over 2,000 bytes. An ebook group key (`ebookContentGroupKey`)
  made from many long names is hashed.

Ignore files hide info files as they hide media.

An info file that is invalid, a symlink, or over 8 MiB, or that has more than
50,000 elements, attributes, or list entries, is logged with its path and gives
nothing new: what it last said stands until it is usable or gone, because
another program may be halfway through writing it. An info file that exists but
cannot be read also keeps what it last said, since that is no sign its values
are gone, without blocking the book's other files or edits to them; each later
scan only retries opening it while everything else is unchanged.

Three edge cases apply when an info file cannot be used:

- An ebook indexed before `book_info_files` existed has no record of what its
  files said, so its item stays as it is while any of its info files is
  unusable, even if the ebook was moved or returned after going missing.
- Earlier builds did not read info files for audiobooks, so a changed audiobook
  is read without the unusable file.
- An ebook whose own `<book name>.opf` has never been usable at any read
  (unreadable, invalid, too large, or a symlink) becomes an item of its own
  rather than grouping with sibling formats, because its embedded metadata may
  name a different book than the OPF does. Once the OPF has been usable at least
  once, what it said then counts, though an item created separately stays a
  separate item.

### Noticing a change

`book_info_files` holds the last read of each book that was applied to its item:
what each info file said, what all the book's files said together, the work id
tags, and a fingerprint of the info files (name, size, and modification time)
and work id tags. The walk records the info files in each folder it lists, and
the skip check reads the fingerprint in a query it runs anyway, so a rescan
costs one `lstat` per info file and nothing for a book with none. Any difference
means the book is read again as a whole, and
[each field is compared](#who-owns-which-field) with what the last read gave it.

Each audiobook read also stores what its media tags said. When only an info file
changes, the scanner updates the book from the info files, stored media tags,
and stored file rows without probing the audio. An audiobook indexed before
`book_info_files` existed has no stored tags, so its first info file change
probes it once. Likewise, an EPUB indexed before `book_info_files` existed is
not re-read for a work id in its package document until the EPUB or one of its
info files changes: reading every ebook again would cost too much on network
storage.

### Publishing a read

Everything a read finds is written in one transaction: the item, its credits and
series, its IDs, the file rows, and finally the `book_info_files` row with the
fingerprint. A write that fails leaves nothing behind, so the next scan retries
all of it. `lockBookInfoTx` serializes publishes for the same book path across
all servers. Under that lock, each read looks up the item and compares against
what the previous read stored, so two servers importing the same new file create
one item. If an older read publishes last, its fingerprint will not match disk
and the next scan corrects it. Artwork and work linking follow after the commit.

The transaction acquires its locks in one order: the audiobook's root lock, the
path lock (`lockBookInfoTx`), the file rows for the item and the book's paths in
`id` order (`lockBookFilesTx`), and then the item. Admin edits and merges lock
file rows before items too, so the two wait for each other instead of
deadlocking. A scan that waited while its book was merged reprocesses the book
from the start and writes to the item it was merged into.

### Which files are one ebook

Formats of one ebook share an item when they share a group key
(`ebookContentGroupKey`). The key uses only sources specific to that file: its
embedded metadata, the OPF file named after it, and its path. A folder's
`metadata.json` or `metadata.opf` never enters the key, because that file may
stop being alone in the folder, and its item must not pull in the next file that
arrives. For the same reason, a single-file scan of a new file beside one
existing book re-reads that existing book first so the folder's info files stop
applying to it. Files that name different works are never grouped into one
ebook.

A manga chapter reads only an OPF file named after it.

## Reading the tags

`parsedAudiobook.populateFromTags` (`internal/scanner/audiobook.go`) reads a
book's tags from its first part; the rules for tags that Audible export tools
write are in `internal/scanner/audiobook_tags.go`:

- Title: the `title` tag, unless `album` is the cleaner name. `album` wins
  when `title` is `album` behind a series prefix (`Saga Name 2 - Book Title`),
  or when `album` is `title` plus a subtitle (`Book Title: The Long Subtitle`).
  The prefix, followed by `-` or `:`, is the book's series tag with an
  optional position; a book without a series tag accepts any text ending in a
  number. A "subtitle" that names the series or ends in a position is not
  one. Behind a series tag's prefix the tags may agree less exactly. `album`
  also wins when it differs from the rest of `title` only in punctuation,
  when `title` repeats the series or `album` after it
  (`Saga Name 2 - Book Title Saga Name`), or when it adds a subtitle. When
  `album` instead goes on to name the series or a position
  (`Book Title: Saga Name 2`, `Book Title, Part 2`), `title` without its
  prefix wins. A numbered prefix that names the series among other words
  (`The Saga Name 2`) counts when `album` follows it. A prefix carrying the
  series position tag's number, in digits or as a Roman numeral, was composed
  from the two tags, so `title` without it wins whatever `album` says, and
  when there is no `album`. Otherwise `title` stays, because a single file's `album` may name its
  series or a collection. A multi-file book whose part titles name the parts
  uses `album`.
- Authors: the `artist` tag, as in Audiobookshelf. `album_artist` is read when
  `artist` is empty, or when it names some of the people in `artist` and no
  one else (`artist` then also lists the narrator). inAudible writes the
  series to `album_artist`, so it never wins over an `artist` naming someone
  else. `composer` is the last resort.
- Series without a position: a `grouping` tag counts only when it ends in a
  position, because it often holds a category or a work name, or when
  `album_artist` repeats it and no author's name appears in it, as inAudible
  writes a series.
- Narrators: an explicit narrator tag (`narrator`, the MP4 `©nrt` atom, or
  `narratedby`) when present. Otherwise the first of `performer` and
  `composer` that names someone other than the tagged authors: some files put
  the author in `performer` and the narrator in `composer`. When both name
  only authors, the book is read by its author and `performer` is used.
- ISBN: the first of `isbn`, `isbn13`, and `isbn10` (also accepting `-` or `_`
  in the tag name, such as `isbn-13` or `isbn_10`) that holds a valid ISBN.
- Genres: when any `tmp_genreN` tag is present, those tags are the genres, one
  each, with a trailing `;` or `,` dropped. Otherwise `genre` splits on `/` and
  `;` when it holds either, and on `,` when not. The comma split keeps the
  Audible names `Mystery, Thriller & Suspense` and
  `Relationships, Parenting & Personal Development` whole.

These rules decide what the tags say. The table above still decides whether
the tags or a provider's record fills each field.

An unchanged book is skipped on rescan, so a change to these rules reaches a
book only when its files change or a metadata refresh reads its tags again in
place: the library Refresh Metadata in `full` mode, or an item's Refresh
Metadata, as the next section describes.

## Reading the folders

A book's path below its library root fills what its tags leave empty, read as
Audiobookshelf 2.38 reads it (`getBookDataFromDir` in its
`server/utils/scandir.js`). Audiobookshelf's default metadata precedence puts
the folder structure first and the audio tags over it, so a tag wins wherever
both say something; Silo keeps its own tag rules above and fills only the
fields they leave empty. The code is `parseAudiobookPath` and
`applyFilesystemFallbacks` (`internal/scanner/audiobook_folder.go`,
`internal/scanner/audiobook.go`).

- The path is taken below the deepest configured library root that holds the
  book. Its last folder is the title folder; the one above it names the
  authors; with a third, the middle one is the series:
  `Author/Series/Title`. Deeper folders are ignored, so a library laid out
  `Genre/Author/Title` reads the genre as the author and the author as the
  series, as Audiobookshelf does.
- The title folder gives up, in this order: work id tags
  (`{openlibrary-OL45804W}`, `{hardcover-123}`), an ASIN in brackets
  (`[B0015T963C]`), trailing narrators in braces (`{Narrator}`), the series
  position (only below a series folder), and a leading year (`1995 - ` or
  `(1995) - `). What remains is the title.
- A position is the first ` - ` piece that is a number of up to three digits
  with up to two decimals, optionally labeled `Vol`, `Vol.`, `Volume` or
  `Book`: `1 - Title`, `Vol. 3 Title`, `Title - Book 2`, `6. Title`. A number
  followed by words without a label or a dot (`101 Dalmatians`) is a title.
- Author and narrator folders name several people with `&`, ` and `, `;` or
  `,`, and `Last, First` pairs when the first piece is a last name alone.
  Each name is read as Audiobookshelf's `parseFullName` reads it, which drops
  titles (`Sir`, `Dr.`), suffixes (`Jr.`) and nicknames.
- A field the tags fill keeps the tag value. A position fills a tagged series
  only when the folder names the same series. A loose file in a library root
  has no folders: only its title, from its file name, falls back.

The work id tags are Silo's own; Audiobookshelf would read one at the end of the
name as the narrator. They are stripped from the name even when their value is
not a valid work id. An ebook reads work id tags from its file name first, then
from its folder if the folder holds no other book.

Audiobookshelf's default precedence, highest first, is `metadata.json`, any OPF
in the folder, its text and NFO files, audio tags, and folder names. Silo skips
text and NFO files, reads only `<book name>.opf` and `metadata.opf`, and puts
`<book name>.opf` first: `<book name>.opf`, `metadata.json`, `metadata.opf`,
audio tags, folder names.

A title from the path goes through the same cleanup as a title from a file
name (dots and underscores read as spaces, `audiobook` and `unabridged`
suffixes dropped), which Audiobookshelf does not do. Audiobookshelf's optional
subtitle split (" - Subtitle") is off by default there and Silo stores no
subtitle, so the subtitle stays in the title.

Folder-derived credits, year, series and ASIN are written like tagged ones and
follow the ownership table: on a matched book they fill only an empty field or
a missing credit kind. Rename detection by credits compares them like tagged ones.

## Reading the tags again

A scan skips a book whose files and [info files](#noticing-a-change) match their
stored size and modification time (`audiobookFolderShouldSkip`), so a change to
how tags are read reaches an unchanged book only when someone asks for it. A
metadata refresh marks its scan so the scanner reads books again as if their
files had changed: `scanner.WithAudiobookTagReread` names one book, and the
scan skips every other unchanged book it reaches, such as loose books beside it
at the library root; `scanner.WithAudiobookLibraryTagReread` covers every book
the scan reaches. Scheduled and library scans, real-time monitoring, and
autoscan never set either mark.

The book keeps its item: the scan finds it by the root path of its stored
files, so the content ID, file rows, series row, progress, and favorites
stay, and the ownership rules above and admin field locks decide which
fields the tags write. If the files still give the same value for a field as at
the last read, that field stays as it is, so an unlocked edit survives a re-read
too; only a `reset` writes every value again. Ebook scans ignore the mark.

## Admin Refresh Metadata

An admin refresh never sends an audiobook to the general metadata service
(`metadata.MetadataService`): its matching and its item rebinding know none
of the rules here, so it could retitle a book, replace tagged credits, match
another edition, match an untagged book by title alone, or fold a book into
another library's item. Provider work on an audiobook goes through the
enricher (`internal/audiobooks/enrichment_refresh.go`).

- Library Refresh Metadata in `full` mode (`library_refresh`, and the manual
  Refresh All Library Metadata task, which runs it for each library) on a
  library that holds audiobooks runs one library scan under
  `WithAudiobookLibraryTagReread`. The job runs it directly, as one scan run
  with the `admin_library_refresh` trigger, so the scanner's worker pool reads
  every book and the walk, grouping, held folders, and missing-file
  reconciliation are those of any library scan. The job reports the scan's
  own progress, and the scan stops when its scan run is canceled or failed
  elsewhere. When a library scan of the library is already accepted or
  running (`idx_scan_runs_active_scope`), the job fails with
  `ErrLibraryScanInProgress` instead of starting a second scan. After the
  scan, `Enricher.RequeueUnmatchedInLibrary` makes every unmatched book due
  in one statement: its
  `no_match`, `failed`, or `skipped` outcome and retry counts are cleared, so
  the next sweep tries it under these rules. A matched book keeps its match
  and provider-owned fields; a book whose match an admin ignored
  (`match_ignored_at`) stays as it is. The job asks no provider. `quick` mode
  leaves audiobooks out.
- An item's Refresh Metadata first claims the book (`Enricher.ClaimRefresh`)
  and holds the claim until it ends, so the sweep cannot take the book
  between its tag read and its provider step. A delegated curator's refresh
  claims, and writes, only while every library holding the book is in the
  curator's scope (`catalog.GuardMetadataCurationItems`, checked again inside
  each write transaction).
- `quick` mode reads the book's tags again in its scan, then calls
  `Enricher.Refresh`. A matched book fetches the records its stored IDs name,
  without searching, and they pass the same admission checks as a sweep
  match; when no provider returns them the book keeps its match and fields
  and the job fails. An unmatched book is matched as one sweep item would be.
  An ignored book is left alone.
- `reset` mode clears the match (`Enricher.ResetMatchTx`): provider IDs, work
  ids, author and narrator credits, the fields a match owns, artwork a provider
  supplied, the field locks, and the enrichment state. Work ids named by the
  book's files stay. It does so inside the scanner transaction that writes the
  book's re-read tags (`scanner.WithAudiobookTagRereadReset`), after the files
  were read, so a scan that fails or is canceled leaves the book as it was. A
  cleared cached poster is queued for collection by
  `media_items_artwork_revision_gc_update` in that transaction. `Refresh` then
  matches the book again. The job fails when the scan did not read the book
  (`scanner.AudiobookTagRereadDone`), since a scan of a path shared with other
  books succeeds when only one of them failed; the cache invalidation still
  runs.
- `complete` mode runs as `reset` for an audiobook. A complete refresh clears
  its scope's content links before it scans, which would give the book a new
  content ID and orphan its progress and favorites.

None of these changes a book's content ID, files, library membership,
progress, or favorites, or merges it into another item.

## Audiobookshelf admin edits

The Audiobookshelf-compatible listener's genre and narrator routes
(`internal/audiobooks/abs/admin_catalog.go`, `admin_libraries.go`) edit books
as an admin does in Silo: each book is written through the admin metadata
editor, genres with `AdminHandler.UpdateCatalogItemMetadata` and narrators with
`AdminHandler.ReplaceItemCredits`, and the edit adds the field's admin lock,
the genre lock for a genre rename or removal and the crew lock for a narrator
rename or removal. The crew lock also holds the book's authors, so after a
narrator edit neither the tags nor a provider match change the book's credits
until an admin unlocks it or runs Refresh Metadata in `reset` mode. These
routes change audiobooks only, never a movie or series.

## The enrichment sweep

The scheduled `sync_audiobook_metadata` task runs `Enricher.Run`
(`internal/audiobooks/enrichment_sweep.go`). One node sweeps at a time: the
run holds a Postgres advisory lock on a session of its own, and a node that
finds it taken does nothing. A run claims a batch of due books
(`SILO_AUDIOBOOK_ENRICH_BATCH_SIZE`), enriches it, and claims the next one
after a short gap, so a large backlog drains at the rate the provider plugin's
own limiter allows rather than one batch per scheduled run. It stops when:

- the run is canceled (shutdown, or a runtime limit set on the task);
- a batch comes back short or empty, so nothing more was due;
- no book in the batch reached an outcome: all were deferred, as when the
  provider gate has paused the whole chain, or failed;
- the lock's session is gone, since another node may then take the lock.

A batch that still matched books while one provider was paused goes on; the
gate keeps calls away from the paused provider. Books a pause deferred come
due when the pause ends and the next scheduled run takes them.

The gate (`internal/audiobooks/enrichment_gate.go`) pauses a provider that
answers rate limited, for every call. It counts outages separately for the
provider's two routes, search and metadata: three transient failures in a row
on one route pause that route, for 15 minutes at first and twice as long each
time it is still failing. A paused search leaves lookups by a tagged ASIN
running, so those books keep matching while a book that needs the search is
deferred. A paused metadata route stops searches too, since a search result
could not be fetched.

The sweep never claims a book whose match an admin ignored
(`match_ignored_at`).

## Work ids

This section applies to ebooks as well. A work id (`bookid.KeyOpenLibraryWork`,
`bookid.KeyHardcover`) names the book an edition belongs to, so every edition
of one book holds the same value. For audiobook and ebook items these keys
never live in `media_item_provider_ids`, where a value names one item of a
type: the table's `media_item_provider_ids_book_work_ids_check` rejects them,
and `ReplaceByContentIDTx` drops them. They live in `media_item_work_ids`, one
claim per item and key, which many items may share.

`PluginProvider` takes them out of a book's provider IDs at the boundary and
never sends them to a plugin. A `GetMetadata` answer becomes
`MetadataResult.WorkClaims`, with each id's evidence from the plugin's
`work_evidence` and the catalogs its `work_lookup_failed` names; a search
result carries none. `catalog.ApplyWorkClaimsTx` writes them in the
transaction that writes the item's provider IDs, from the audiobook enricher,
the ebook enricher, and the metadata service. An answer replaces the claims of
the capability that gave it: keys it holds are upserted, and its other keys are
deleted unless the catalog behind them could not be asked. An answer that holds
a work id or names a failed catalog also replaces, under the same rule, the
claims with no capability (`source` empty, the rows the migration moved); an
answer that says nothing about works leaves those alone. Claims from other
capabilities stay. An item holds one claim per key, so when two capabilities
answer for the same key, the last answer wins. In the metadata service, an
answer whose edition ids contradict the item's (same key, different value)
names another edition: its claims are dropped, and it neither stores nor
deletes any. A reset, an Identify (the admin naming the book; the answers it
fetches supply the claims again), and the clearing of a provisional item's
provider IDs remove every claim a match supplied; an item merge moves the
source's claims for keys the target lacks, and lets the source's
[file claims](#work-ids-from-files) replace matching provider claims on the
target.

Because work keys never reach a plugin, an admin can no longer search for or
look up a book by a Hardcover id.

A work id links editions into one book and gives the book its content ID; see
[book-works.md](book-works.md). The admin candidate list still scores a shared
work id at 0.90 (link source `external_id`), below a shared edition id and a
shared series, and above an author conflict. The evidence is shown in the
candidate, not scored.

### Work ids from files

A book's own files can name its work, in this order: an identifier in an info
file, an identifier in an EPUB's package document, or a work id tag in the file
or folder name. An OpenLibrary edition key (`OL...M`) is not a work id.
Calibre's Hardcover plugin writes the slug under `hardcover` and the id under
`hardcover-id`; `hardcover-id` wins, and a numeric `hardcover` value counts only
when it is not also given as the slug.

File claims have `source` and `evidence` set to `file` (`bookid.SourceFile`) and
outrank provider claims. `ApplyWorkClaimsTx` never replaces or deletes a `file`
claim and ignores any answer whose source is `file`. Reset, Identify, and
clearing provisional IDs keep file claims, because the files still state them
and the next read would put them back; to change a file claim, change the file.
In a merge, the source's files move to the target, so their claims replace any
provider claims on the target.

An item can have several files, such as an EPUB and a MOBI.
`book_info_files.work_ids` stores the work ids each file names, and
`catalog.SyncFileWorkClaimsTx` sets the item's file claims from its present
files, with the most recently read file winning on conflict. A file with no work
id therefore does not clear another file's claim. A claim is removed when a file
is re-read without that id, or when a scan marks the file missing (for example,
when a work id tag is removed by renaming a folder). A full scan also removes
any file claim on its books that no present file backs, such as after another
library that held a shared book is deleted. A provider claim that a file claim
replaced comes back on the next metadata answer.

## Unmatched audiobooks and `status`

Audiobooks keep `media_items.status` empty. Several consumers read
`'unmatched'` there with meanings that do not fit books: the audiobook skip
check re-probes such a folder on every scan, orphan cleanup deletes
provisional rows, and the movie and series match queues pick them up. The
admin unmatched-items list instead uses `catalog.AudiobookUnmatchedWhere`: a
book that is not matched by the predicate above and whose last enrichment
outcome was `no_match` or `failed` (its providers kept failing until the retry
limit), or which was stamped before `audiobook_enrichment_state` existed and has no
state row. A book in a library with no provider chain (`skipped`) or still
waiting for its first attempt is not listed. Rows from before the state table
recorded no outcome, so a book skipped back then is listed too: it has no
match either, and the enricher no longer revisits it. A match removes a book
from the list.

## Edits through the Audiobookshelf API

The Audiobookshelf-compatible listener's catalog-editing routes
(`internal/audiobooks/abs/catalog_edit.go`) are an admin edit: only the
acting admin holds Audiobookshelf's `update` and `upload` permissions, and
`ABSCatalogEditor` (`internal/audiobooks/abs_catalog_editor.go`) saves each
edit through the catalog's metadata write path with the lock of every field
it changes, in one transaction. A scan or a metadata refresh then keeps the
edit as it keeps any locked field. Nothing is written to the media folders.

| Audiobookshelf field | Silo storage | Lock it takes |
| --- | --- | --- |
| title | title (a default sort title follows it) | name (`0`) |
| subtitle, description | tagline, overview (description sanitized as Audiobookshelf does) | overview (`1`) |
| genres | genres | genres (`2`) |
| publisher | studios, as the one studio | studios (`3`) |
| authors, narrators | author and narrator credits | crew (`5`), which covers both kinds |
| publishedYear, publishedDate | year, release date | release dates (`13`) |
| series and sequence | the book's `audiobook_series` row: the first series only, a sequence that is a number | series (`18`) |
| language | original language | none; a scan only fills an empty language |
| chapters | `audiobook_chapter_overrides` | none needed: no scan writes it |
| cover (upload, URL, or an image in the book's folder) | the poster, cached as artwork | poster (`14`) |

ISBN, ASIN, explicit, abridged and tags have no storage: an edit of them
saves nothing, and the item keeps reporting them as before. An author rename
renames the person on every item that credits them, or, when another
audiobook author has the name, moves the books' author credits to that
person; either way the books take the crew lock, since a rescan would
otherwise credit the tagged name again. A series rename renames the series on
every book in it and gives them the series lock; the series ID, its
lowercased name, changes with it. An author's description and photo are
stored on the person; only people with a provider ID are refreshed from a
provider, which an author named by tags is not.

An admin's chapter list replaces the chapters the files carry wherever a
book's chapters are shown: the Audiobookshelf item and playback session use
it as the book's chapters, and the native item detail and versions lay it
over the parts, each chapter in the part it starts in
(`catalog.SplitAudiobookChapters`). Reset to Provider removes it with the
locks.

Match on an item runs the enricher's admin refresh step (`RefreshItem`), so
the ownership rules above decide what it changes; its provider, title,
author, ISBN, ASIN and override options do not steer it. An item scan queues
a scan of the book's root, which any server's scan workers run, and answers
when its run ends. The routes that delete a book, a cover, a file, an author
or an author's photo answer 403 to everyone, administrators included, as
does the upload of media files; a track reorder or
exclusion, which Silo cannot represent, answers 403 too.
