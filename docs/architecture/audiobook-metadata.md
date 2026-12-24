# Audiobook metadata ownership

Two writers fill an audiobook's `media_items` row. The scanner
(`internal/scanner/audiobook_scan.go`) reads the book's info files, tags and
folder names on every scan that sees a change. The enricher (`internal/audiobooks/enrichment.go`) writes
a metadata provider's record once, when it matches the book. Each field has
one owner, so a rescan never leaves a book describing two sources.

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
| Overview, language | tags fill an empty field | provider; tags fill an empty field |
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
[info files](#info-files), then its tags, then its path, as
[Reading the folders](#reading-the-folders) describes. The table describes the
first read of a book, where a value from an info file also replaces the stored
overview, language, genres, studios and release date.

After that, the files change a field only when what they say about it changed
(`filesChange`), so a field an admin edited without locking it survives an info
file that is written again with the same content. `book_info_files.applied` keeps
what the files said at the last read, each value from the most trusted source that
gave one. For the title, sort title, overview, language, genres, studios, dates,
series and credits of an unmatched ebook or audiobook:

- the files say what they said then: the field stays, whatever it holds;
- they say something else: the field takes it;
- they no longer say anything: the field is emptied if it still holds what they said.

On a matched audiobook this decides the title and the series, which a match does not
own. A default sort title follows the title; any other stays. A `reset` starts again
from a first read.

The scanner stores the files' ASIN as an `asin` row in `media_item_provider_ids`.
On an unmatched book a corrected ASIN replaces the one the files gave before, in the
folder name as well, and an
ASIN another audiobook holds leaves this book without one rather than with the
superseded one. An ASIN the files never gave stays. On a matched book the files only
fill a missing ASIN.

The ISBN each book path gives is kept in `book_info_files.isbn` (ISBN-13). An
audiobook's goes no further: it is often the print edition's, so it is no match,
steers none and contradicts none. An unmatched ebook's `isbn` row in
`media_item_provider_ids` is set from its present files, the one read last when they
differ, and goes when none gives it any more. On a matched ebook the files only fill a
missing one.

When a folder is renamed or moved, the scanner first looks for the item in the same
library whose files are these files (`findMovedAudiobook`): as many as its last read
wrote, with the same sizes and modification times, and none still at its old path.
One such item is the book, whatever its credits, year or work ids say, since people
rename a folder to correct those. A copy whose original is still there is a book of
its own. `idx_media_files_book_size` serves the lookup. An ebook file is recognized in
the same way.

When no item or several qualify, as after the files were edited too, the scanner
looks for the same recording under another path. It reuses an item only when the
item's credits contain every tagged credit, the item's indexed files are gone from
disk, and its files named no other work. The year
it compares is the tag year stored on the files (`media_files.base_year`), not
`media_items.year`, which a match owns.
Files indexed before `base_year` existed hold 0 until their folder is
rewritten; for those the check falls back to `media_items.year`.
This second check depends on the stored author and narrator matching
the tags, so a matched book whose provider spells them differently gets a new
item when its folder is renamed and its files changed as well.

The sweep does not run again on a matched book. A book whose fields were
mixed before this rule existed stays that way until an admin runs an item's
Refresh Metadata in `reset` mode or Match Item.

## Info files

This section applies to ebooks as well. The reader is
`internal/scanner/book_info.go`; `book_info_files.go` decides which files apply
to a book. In order of trust:

1. `<book name>.opf`: the OPF file named after the book's file or, for an
   audiobook in a folder, after its only audio file or the folder.
2. `metadata.json`, as Audiobookshelf writes it.
3. `metadata.opf`, as Calibre writes it.

Each field comes from the first file that gives it, so an empty value never hides
one from a file below it or from the tags. The JSON is above the folder's OPF
because Audiobookshelf ranks them so: a folder with both was usually edited there.

`metadata.json` and `metadata.opf` describe a folder, so they count only when
the folder holds one book. For ebooks, files that share a name
(`Title.epub`, `Title.mobi`) are one book, and any other ebook in the folder
makes both files count for none. An audiobook folder is one book; its disc
folders are not searched. A loose audiobook in a library root reads only the OPF
named after it.

- **OPF** (OPF 2 and 3, with any namespace prefix or none): title, authors
  (creators with the role `aut` or none), narrators (role `nrt`, or a Calibre
  `#narrators` column), description, publisher, date, language, subjects, the
  first series with its position, ISBN, ASIN and work ids. Calibre writes an
  identifier as `opf:scheme="OPENLIBRARY"` in OPF 2 and as `openlibrary:OL45804W`
  in OPF 3.
- **JSON**, flat or nested under `metadata`: `title`, `authors`, `narrators`,
  `series` (the first, as `Name #1.5`), `genres`, `publishedYear`,
  `publishedDate`, `publisher`, `description`, `isbn`, `asin`, `language`.
  `subtitle`, `tags`, `chapters`, `explicit` and `abridged` are not read.

Text may be UTF-8, UTF-16, or for OPF any encoding the file declares; anything
else is read as Windows-1252. A file that is not valid, is over 8 MiB, or is a
symlink is logged with its path and gives nothing new: what it last said stands until
it is usable or gone, because another program may be halfway through writing it. Ignore
files hide info files as they hide media.

A value counts as missing, so the next source supplies the field, when it is:

- Calibre's placeholder: the author or title "Unknown" (in any of the interface
  languages listed in `calibreUnknown`) or the date `0101-01-01`. An author like that
  inside an ebook counts as missing too. A title does not, so a book really called
  "Unknown" keeps its name;
- a language `internal/lang` does not know. Known ones, tags inside the book included,
  are stored as their two-letter code: `eng`, `English` and `en-US` are all `en`;
- something PostgreSQL cannot store: a year 0, or a title, name or other indexed
  text over 2,000 bytes. A group key made from many long names is hashed.

A file that exists but cannot be read keeps what it last said, since that is no
sign that its values are gone, and holds back neither the other files nor edits to
them. Each later scan only tries to open it. An ebook indexed before
`book_info_files` existed has no record of what its files said; while one of them
cannot be read, the ebook stays as it is. An audiobook's info files were not read
before, so a changed audiobook is read without the file. A new ebook whose own OPF file
cannot be read is an item of its own: what is embedded in it may name another book than
that file does. It stays one when the file reads again.

### Noticing a change

`book_info_files` holds the last read of each book that was applied to its item: what
each info file said, what all the book's files said together, the work id tags, and a
fingerprint of the info files and the tags (name, size and modification time of the
files). The walk records the info files in each folder it
lists, and the skip check reads the fingerprint in a query it runs anyway, so a rescan
costs one `lstat` per info file and nothing for a book without any. Any difference
means the book is read again as a whole, and [each field is compared](#who-owns-which-field)
with what the last read gave it.

A read of an audiobook also stores what its tags said. When only an info file
changed, the book is written from that and its stored file rows, without probing the
audio. An audiobook indexed before this table existed has no stored tags, so its
first info file change probes it once. An EPUB from before then whose package document
names a work is not read for it until the file or one of its info files changes:
reading every ebook again would cost too much on network storage.

### Publishing a read

Everything a read found is written in one transaction: the item, its credits and
series, its IDs, the file rows, and last the `book_info_files` row with the
fingerprint. A write that fails leaves nothing behind, so the next scan does all of
it again. `lockBookInfoTx` makes reads of one path, on any server, publish one after
another. Each looks up the item under that lock, so two servers that import one new
file make one item, and compares with what the last one stored.
When an older read publishes last, its fingerprint does not match the disk and the
next scan corrects it. Artwork and work linking follow after the commit.

The transaction takes its locks in one order: an audiobook's root lock, the path
lock, the file rows of the item and of the paths by id (`lockBookFilesTx`), the item.
An admin's edit or merge takes file rows and then items too, so the two wait for each
other instead of deadlocking. A scan that waited for the merge of its book reads the
book once more and writes to the item it was merged into.

### Which files are one ebook

Formats of one ebook share an item when they share a group key
(`ebookContentGroupKey`). The key is made only from what is about the file alone:
what is embedded in it, the OPF file named after it, and its path. A folder's
`metadata.json` or `metadata.opf` never enters it, because the file it was about may
stop being alone there, and its item must not draw the next file that arrives. A
scan of one new file beside one other book reads that book again first. Files that
name different works are never one ebook.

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
- ISBN: the first of `isbn`, `isbn13` and `isbn10`, with or without a separator,
  that holds a valid one.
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
name as the narrator. They are removed even when their value is not a work id.
An ebook takes them from its file name, then from its folder when that holds no
other book.

Audiobookshelf's default precedence, highest first, is `metadata.json`, OPF,
its text and NFO files, audio tags, folder names. Silo's is the same without the
text and NFO files, except that an OPF named after the book comes first.
Audiobookshelf reads any OPF in the folder; Silo reads the two names above.

A title from the path goes through the same cleanup as a title from a file
name (dots and underscores read as spaces, `audiobook` and `unabridged`
suffixes dropped), which Audiobookshelf does not do. Audiobookshelf's optional
subtitle split (" - Subtitle") is off by default there and Silo stores no
subtitle, so the subtitle stays in the title.

Folder-derived credits, year, series and ASIN are written like tagged ones and
follow the ownership table: on a matched book they fill only an empty field or
a missing credit kind. Rename detection by credits compares them like tagged ones.

## Reading the tags again

A scan skips a book whose files and [info files](#noticing-a-change) match
their stored size and modification time (`audiobookFolderShouldSkip`), so a change to how tags are read reaches
an unchanged book only when someone asks for it. A metadata refresh marks its
scan so the scanner reads books again as if their files had changed:
`scanner.WithAudiobookTagReread` names one book, and the scan skips every
other unchanged book it reaches, such as loose books beside it at the library
root; `scanner.WithAudiobookLibraryTagReread` covers every book the scan
reaches. Scheduled and library scans, real-time monitoring, and autoscan
never set either mark.

The book keeps its item: the scan finds it by the root path of its stored
files, so the content ID, file rows, series row, progress, and favorites
stay, and the ownership rules above and admin field locks decide which
fields the tags write. A field whose files say what they said at the last read
stays, so an edit made without a lock survives this too; only a `reset` writes every
value again. Ebook scans ignore the mark.

## Admin Refresh Metadata

An admin refresh never sends an audiobook to the general metadata service
(`metadata.MetadataService`): its matching and its item rebinding know none
of the rules here, so it could retitle a book, replace tagged credits, match
another edition, match an untagged book by title alone, or fold a book into
another library's item. Provider work on an audiobook goes through the
enricher (`internal/audiobooks/enrichment_refresh.go`).

- Library Refresh Metadata in `full` mode (`library_refresh`, and the manual
  Refresh All Library Metadata task, which runs it for each library) on an
  audiobook library runs one library scan under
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
  supplied, the field locks, and the enrichment state. Work ids the files name
  stay. It does so inside the
  scanner transaction that writes the book's re-read tags
  (`scanner.WithAudiobookTagRereadReset`), after the files were read, so a
  scan that fails or is canceled leaves the book as it was. A cleared cached
  poster is queued for collection by `media_items_artwork_revision_gc_update`
  in that transaction. `Refresh` then matches the book again. The job fails
  when the scan did not read the book (`scanner.AudiobookTagRereadDone`),
  since a scan of a path shared with other books succeeds when only one of
  them failed; the cache invalidation still runs.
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
source's claims for keys the target lacks.

### Work ids from files

A book's own files can name its work: an identifier in an info file, else one in
an EPUB's package document, else a tag in the file or folder name. An
OpenLibrary edition key (`OL...M`) is not a work id. Calibre's Hardcover plugin
writes the slug under `hardcover` and the id under `hardcover-id`; only a number
that is not also the slug counts.

Such a claim has `source` and `evidence` `file` (`bookid.SourceFile`), and it
outranks a provider's. `ApplyWorkClaimsTx` never replaces or deletes it, and
ignores an answer whose source is `file`. A reset, an Identify and the clearing of
provisional IDs keep it: the files still make the claim, and the next read would
put it back. The way to change it is to change the file. In a merge the source's
files move to the target, so their claims replace a provider's there.

An item can have several files, such as an EPUB and a MOBI.
`book_info_files.work_ids` keeps what each names, and
`catalog.SyncFileWorkClaimsTx` sets the item's claims to what its present files
name, the last one read winning. A file without an id therefore does not remove
another's. A claim goes at the next read of a file that no longer names it, or
when the scan marks the file missing, which is how a tag taken out of a renamed
folder goes. A full scan also removes the claims of its books that no file backs, as
after another library that held a shared book was deleted. A provider's claim that the file's replaced comes back with the next
metadata answer.

Because work keys never reach a plugin, an admin can no longer search for or
look up a book by a Hardcover id.

Literary work linking scores a shared work id at 0.90 (link source
`external_id`), below a shared edition id and a shared series, and above an
author conflict. The evidence is shown in the candidate, not scored.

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
