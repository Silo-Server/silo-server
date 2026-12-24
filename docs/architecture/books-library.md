# Books libraries

A books library (`media_folders.type = 'books'`) holds audiobooks, ebooks, or
both in the same folders. `media_folders.book_formats` says which: `audiobook`,
`ebook`, or both, the default. The type replaced `audiobooks` and `ebooks`;
the migration converted every spelling of those, and each library kept its one
format. Read the formats through `MediaFolder.HasAudiobooks` and `HasEbooks`,
never from the type alone. Manga and podcasts keep their own types.

Older servers accepted any text as a type, so a library could already be called
`books` and hold videos. The migration renames one that holds a file or an item
to `books-video`, which has no meaning and is scanned for videos as before. An
empty one becomes a books library.

An older export, restore set, or database backup still names the old types.
`librarykind.Imported` converts them on import, and a restored database runs the
migration again. The API refuses them by name.

## Scanning

Each format has its own pipeline: `audiobook_scan.go` and `ebook_scan.go`.
`internal/scanner/books_scan.go` runs the ones the library's formats call for.
A changed file goes to the pipeline of its extension, and a file of a format
the library does not hold is not a scan target. A changed info file (any
`.opf`, or `metadata.json`) scans its folder for every enabled format. When an
audiobook and an ebook share a folder, its `metadata.opf` and `metadata.json`
describe both.

With both formats, one scan works like this:

1. The audiobook walk reads the folders and keeps the listings. The ebook walk
   reuses them, so each folder is listed once. The kept listings are bounded;
   past the limit the ebook walk reads the rest from storage.
2. Both formats use the inventory time taken before the audiobook walk, so
   cleanup leaves alone a file that was added while the walks ran.
3. Both walks finish before either pipeline cleans up. Whether a root is empty,
   and whether an administrator confirmed an emptied one, is decided once from
   the files of both formats. A format that lost its last book is therefore
   cleaned up normally while the other format's books are there, and an
   unreachable or empty root still protects both.
4. Each pipeline marks files missing, and removes memberships, items and trash,
   for its own format only (`BookCleanupScope.Format`).
5. The scan reports one result and one progress count. When one format fails,
   the other still runs. The scan then fails, and what it changed is announced
   (`PartialBookScanError`).

A library's formats or type can change while a scan runs. Before a pipeline
writes or removes a book, it asks `catalog.LockShownFormatTx`, which locks the
library row and says whether it is still a books library that shows the format.
If not, the scan drops that book and succeeds. An event for a deleted file asks
this before it looks at the library root, so a hidden file is no reason to report
an empty one. When audiobooks were switched on during a scan that did not look at
them, the scan leaves out every PDF that is new to the library. The scan that the
switch queued decides whether it is an ebook.

Lookups of an item by its folder match only the format being scanned, because
an ebook and an audiobook can share a folder.

## PDFs beside audiobooks

Many audiobooks ship a booklet or a map as a PDF. In a library that holds
audiobooks, a PDF belongs to the audiobook, and is not an ebook, when it is:

- in an audiobook's folder: one that holds audio, or whose disc subfolders do;
- in a disc folder or an extras folder (`Bonus`, `Extras`) of such a folder;
- loose in a library root beside an audio file of the same name.

Only audio the scan accepts counts. Audio that a `.siloignore` file or an
ignore rule leaves out makes no folder an audiobook's.

When the scan cannot read all of the audio in such a place, a PDF that is not
cataloged yet stays undecided. Nothing is stored, nothing counts as failed, and
the first scan that can read the audio decides.

A PDF in any other place is an ebook. That includes one a level above the
audiobook, in an author's or a series' folder. EPUB, MOBI, AZW, AZW3 and FB2
files are always editions, wherever they are.

A PDF that is already cataloged stays an ebook, so adding audio beside it, or
switching audiobooks on, never takes away a book someone is reading. A library
that holds only ebooks imports every PDF.

An ebook can also move beside an audiobook. The walk only marks the PDFs in an
audiobook's place, and says which of them have the size and modification time of
a cataloged ebook (`markCompanionPDFs`). The ebook scan settles those like
[any moved ebook](audiobook-metadata.md#which-item-a-book-is), but never by what
the PDF says about itself. A moved one keeps its catalog row, and with it the
reading progress. The scan stores nothing for the others and does not count them
as failed. In cleanup they are files on disk like any other. They are no second
book of their folder either, so the ebook beside them keeps what the folder's
`metadata.opf` or `metadata.json` says. An ebook that was moved there counts as
one from the next scan on.

One case waits for the next full scan. When the last audio file of a folder is
deleted and only that path is scanned, the PDF left behind is not imported,
because nothing in that scan reads the folder's other files.

## Switching a format off

Switching a format off hides its books and stops scanning for them. It changes
no file, item or progress row. Every catalog list requires a library
membership, so `ApplyBookFormatsTx` moves the memberships of those books from
`media_item_libraries` to `book_format_hidden_items`, with their added dates.
Switching the format on moves them back and queues a scan; unchanged files are
not read again.

- **Reads by ID** open an item in no library for a viewer without library
  limits. `notHiddenByBookFormatSQL` closes that for hidden editions, and for a
  book whose editions are all hidden. `ApplyItemAccess` includes it.
- **Files.** A book can have files in several libraries. A file is visible only
  if its own library shows the format of the item it belongs to.
  `FileHiddenByFormatSQL` is that rule. Files loaded by `FileRepository` carry
  the result in `MediaFile.HiddenByFormat`, which `FileAllowedByAccess` checks,
  and `MediaFileAccessSQL` applies the rule in queries. A new read that offers
  or serves a file must go through one of the two.
- **Precomputed views** keep a hidden library's audiobook groups until their
  next refresh, so they are not read for a library that hides audiobooks.
- **Writers.** A trigger on `media_item_libraries` diverts a membership whose
  format is off, so a scan that was already running cannot show the book.
- **Ownership.** A library that hides a book still holds it. Deleting a
  library, and checking who may edit an item, read
  `catalog.LibraryMembershipsWithHidden`.
- **Exports** carry hidden memberships with their added dates. The import
  inserts them as memberships, and the trigger hides them again.
- **Provider chains** of a hidden format are kept, and left out of the library's
  provider list unless the read names the format.

A book that another library also shows stays visible there.

## Changing the type

A library changes to or from `books` only while it holds no files and no items,
because the book and video scanners do not clean up after each other.
`LockFolderForUpdateTx` checks that after it locks the library row, for an edit
and for a catalog import that overwrites the library. A library that becomes a
books library without naming formats holds both.

## Combining two libraries

`internal/librarycombine` moves the source library into the target and deletes the
source. It works for two libraries of type `books`, whatever formats they hold.
[libraries-api.md](../libraries-api.md#combining-two-books-libraries) has the API.

**Every reference has a rule.** `references.go` lists each column that can hold a
library ID, with what happens to it. A test compares the list with the schema, so
a new table with a library ID fails it until someone decides. Stored definitions,
menus and other JSON are mapped in `definitions.go`.

**The rules:**

- The stricter reading of access wins. A list with one of the two libraries loses
  it, and becomes empty, not unlimited. A list with both keeps the target.
- The combined library shows the formats that either library shows. A hidden book
  that this shows is counted in the preview. A format that both hide stays hidden.
- The target's settings, rows and choices win over the source's.
- A book in both libraries keeps the earlier added date.

**The order** matters, because the job can stop anywhere and both libraries stay in
use:

1. `Begin` applies the stricter reading, in the transaction that creates the job. It
   locks the access tables and both libraries, makes the plan again, and refuses when
   its revision is not the one the administrator agreed to. The revision covers whose
   access changes, which hidden books appear, and which rows and collections change. A
   detail that leaves a consequence the same, such as another poster of the source,
   needs no new preview.
2. The job waits a minute before the first book moves. A server can still act on
   access that it read before the start: in a request that is under way, or on a
   socket, which reads it again every 30 seconds at most. A job that stops while it
   waits starts the minute again.
3. The target gets the formats, the metadata providers of a new format, and the
   record of which books were announced.
4. Books move in batches of up to 100 editions and 300 files. One transaction moves
   an edition's files, memberships, root claims and info file record, so every
   edition is in exactly one library. A book with editions in both libraries is in
   both until then, and lists show it once.
5. Files without a book, and what scans remember, move.
6. One transaction does the rest. It locks the access tables, the tables of rows and
   collections, and those of what people chose, and waits for whoever has written to
   them. Then it applies the access rule once more, moves the choices, rows,
   collections and folders, and deletes the source. It starts over when something was
   added to the source. A save that comes later finds the library gone, as after a
   deletion.

Every step works on what is still in the source, so a run needs no other record of its
progress. `library_combines` holds the plan, which step 3 needs, and `moving_since`,
which says that the wait is over.

**The database guards both libraries** while `library_combines` has their row without
`finished_at`, so no code path can forget to:

- Triggers on `users`, `access_groups`, `invitations` and
  `user_profile_allowed_libraries` take both libraries out of a list that names exactly
  one. Everyone therefore has both or neither from the start of the job to its end. The
  rows of a profile are judged when their transaction commits.
- Triggers on `media_folders`, `media_folder_paths` and `library_provider_chains` refuse
  changes with the code `SL409`, which `catalog.IsLibraryCombining` recognizes and the
  API answers with `409`. The job names its row in `silo.combining` and is let through.
  What scans note about a library and its place in the order may change. New providers
  may be added to a chain, because every start of the server does that. `SetChain`
  therefore looks for a combine itself, once it has the lock on the library.

A later migration that changes one of the guarded columns must expect a combine that was
interrupted.

**What waits.** `catalog.CombiningSQL` is true for both libraries for as long. The scan
queue does not claim their scans, a direct scan does not start, and refreshes are
refused. Waiting scans of the source move to the target. The job holds the refresh lock
of both libraries, which also keeps a second server from running the same combine.

**Not with the SQLite user store.** What profiles may see and what they chose is in a
file for each account there, so it cannot change in one transaction with the rest.
Combining refuses, as backups do.

**Folders move last.** Until then a moved book's file is outside the folders of its
library. `LibraryRootsForContent` therefore adds the source's folders for a target
that is being combined. Two readers do without until the job is done: an issue
report names no library folder for such a file, and Audiobookshelf clients get the
item without its folder.

**The next scan reads nothing.** Files keep their row, size and time, and the info
file records and root claims move with them, so every file counts as unchanged. A
missing file keeps the time it was lost and the added date it holds.

**Nothing is announced.** `item_availability` says which books a library has
announced. Moved books get a row in the target, and the target takes over that the
source had announced a format before. Caches and clients are told once, at the end.

## Compatibility APIs

Audiobookshelf clients see the books libraries that hold audiobooks. The files
of an audiobook include the other files in its folder. An ebook there that is
cataloged as its own item is left out for a viewer who may not see that item. A
companion PDF belongs to the audiobook and stays. Jellyfin clients see no books
library and no book.
