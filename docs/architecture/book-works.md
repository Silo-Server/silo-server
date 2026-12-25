# Books: works and editions

A book is one catalog item, stored in code as a **work**: a `media_items` row
with `type = 'book'`. Its **editions** are the `audiobook` and `ebook` rows in
`media_items` linked to it through `book_editions`. Each edition keeps its own
content ID, files, chapters, and progress, much like an episode. A work has no
files of its own. User-facing text always says "book" and "edition", never
"work".

Every audiobook and ebook in a library gets a work, even a book with only one
edition. Manga chapters are also `ebook` rows, but they belong to a manga
series and never get a work. Podcasts are not books.

`bookworks.Service.EnsureWork` (`internal/bookworks`) is the only writer of
works and links. It takes an edition whose data is already committed, applies
the link rules, and refreshes the work.

## Tables

| Table | Holds |
| --- | --- |
| `book_editions` | One row per linked edition: its work, how it was linked (`link_source`), and a confidence value for display |
| `book_works` | One row per work: the edition an admin chose to describe it (`chosen_edition_id`), the edition currently describing it (`source_edition_id`), and when it took its ID (`anchored_at`) |
| `book_series` | The work's series and position. Kept separate because readers of `audiobook_series` and `ebook_series` count editions |
| `book_link_retries` | Editions whose link attempt failed, and when to retry |
| `book_state_moves` | Ordered log of where an ID's favorites and collection entries moved |

## Content IDs

A work's catalog ID is `book-ol-<n>` for OpenLibrary work `OL<n>W` or
`book-hc-<n>` for a Hardcover book. Without a catalog ID, the work gets a local
ID: `local-<hash>` over the first free of `book:isbn:<isbn13>` (see rule 3),
`book:asin:<asin>`, and `book:path:<root path>` of the edition that created the
work. The scheme is frozen with `contentid.SchemeVersion`. See
[deterministic-content-id.md](deterministic-content-id.md).

- Work IDs come from `media_item_work_ids` across all editions of the work. An
  ID read from a file (`source = 'file'`) beats a provider's, and OpenLibrary
  beats Hardcover.
- A local work takes a catalog ID as soon as one of its editions names one.
  References follow through `catalog.RenameContentIDsTx`, the same path a movie
  takes.
- A work with a catalog ID keeps it when a refresh answers differently, even
  when another work has the new ID. Only an ID from a file or an Identify
  action on one of the work's own editions, recorded after `anchored_at`, can
  move it; `anchored_at` then advances so each change counts once.
- A work only takes an ID that is free. IDs are never swapped, and an edition
  outside the work has no say, whatever ID it names.

## Link rules

Two editions belong to the same book when any of these rules holds (first match
wins):

1. An admin's manual link, or a confirmed match in
   `literary_work_match_decisions`.
2. A work ID that both editions name in the same catalog.
3. An edition ID that both editions hold, other than an ASIN. In practice this
   is an ISBN from `media_item_provider_ids`, or else the last ISBN read from
   the edition's files (`book_info_files.isbn`). `media_item_provider_ids`
   stores each ID for only one item of each type, and stores none from audiobook
   files because those often carry the printed book's ISBN. Falling back to
   `book_info_files.isbn` lets two recordings, or an ebook and its replacement,
   match by their files.
4. The same title folder: an audiobook and an ebook are the only books in it,
   one directly in that folder and the other either beside it or one subfolder
   down. An author folder does not count.
5. The same series, position, and first author.
6. The same title and first author.

An edition that matches no other gets a work of its own.

`decide` evaluates the full connected set of related editions at once rather
than checking one edition against existing links. It sorts candidate matches by
rule. Within the same rule, matches between two editions already in one book
come first, and then the oldest. It joins two groups unless something between
them forbids it:

- a pair of editions an admin marked as different books;
- an edition linked by hand in each group (manual links never move);
- two works with different IDs in the same catalog. No refresh merges those,
  nor one after the other into a third, as long as its editions name the first
  one's ID;
- for rules 4 to 6, editions that name different works in the same catalog;
- for rules 3, 5, and 6, any two editions with different series positions, a box
  set and one of its books, or two titles that differ only in a number;
- for rule 3, any two editions with different first authors, or whose titles
  each have a word that the other lacks (ignoring articles and words such as
  "unabridged").

The last two checks keep series volumes apart when their files all carry the
ISBN of a box set or of the first book. Editions of one book normally differ
only by a subtitle or series name, leaving one title's words inside the other's;
a translation has an ISBN of its own. A volume without a series position still
joins one whose title contains its words, as "Coast" does "Coast Harbor".

Because `decide` considers the whole set, running it from any edition in the
set yields the same groups. Changing or removing an ID updates automatic links
on the next `EnsureWork` call. Two lookup bounds are the exception: past 2,000
books sharing one title, series position, or ISBN, or past 500 files in a
folder, an edition may not find all of the others.

A newly added edition never splits a book held together by the same rule or a
stronger one. When matches contradict each other, the resulting groups therefore
depend on which editions arrived first. For example, if A and C share an
OpenLibrary ID and B later gets it too, while A and B are different Hardcover
books, C stays with A. Without contradictions, the order in which files arrive,
change, and are processed does not change the groups, with two exceptions: a
provider drops an ID it previously supplied, or two parts of a book each get an
edition linked by hand before any rule connects them.

When no edition still names a work's catalog ID, the work's editions continue
to count as naming it. Otherwise a refresh returning another ID could empty the
work into a different one.

## Which work a group gets

Favorites, ratings, and collection entries sit on the work, so a work follows
its editions rather than its ID:

1. A work stays with any edition linked to it by hand. Otherwise it prefers an
   edition that has a file over one whose files are all missing (which may be
   deleted soon), then one that names its catalog ID, then the edition linked
   to it first. When a refresh corrects one edition, the book and its favorites
   therefore stay with the editions that still name the ID.
2. A group that contains multiple works keeps one: the one with a manual link,
   else an OpenLibrary work, else a Hardcover work, else the oldest. Between
   two works in the same catalog, it keeps the one with no editions in other
   groups.
3. Any other work in the group merges into the surviving work if all of its
   editions are in that group. Their user state is joined as in
   [What a person keeps](#what-a-person-keeps), and the surviving work keeps
   its own locked fields. Otherwise that other work stays with its editions in
   other groups.
4. A group with no work gets a new one.

When every group that a work's editions moved into already has a work, another
work gives way: first one that can be merged whole (but not with one of its own
catalog), else one that has another group to move to, else any work that can be
merged. If all of them have manual links, none can give way, and the work is
merged into the group of its first edition under rule 1 even though its other
editions are elsewhere.

File presence normally does not change grouping. An edition in no library
(because its files were removed within the removal grace period, or because its
library hides its format) still counts as present once it has a work. Hiding a
format, or removing, restoring, or replacing a file, therefore changes no book.
Only two rules inspect file presence: rule 1 above, and the title-folder rule,
where a missing file does not count beside a present book of the same type that
replaced it. Because of rule 1, a book that splits while files are missing can
leave its catalog ID with a different edition than it would with all files
present, which can affect what a later refresh joins.

Different processing orders may still produce different local IDs, or leave a
catalog ID on a different one of two rival works. `TestDecideSettles` checks
these invariants on random libraries, including order independence when there
are no contradictions.

An edition linked by hand is tied to its work and to the other manually linked
editions of that work. Automatic editions stay with the work only while a link
rule still connects them. Whoever links an edition to a book by hand therefore
also confirms the pair in `literary_work_match_decisions`.

## What a work shows

A work's text, genres, dates, cover, authors, and series come from a single
source edition, picked in `catalog.BestEditionOrder` (used by every query that
selects a source edition):

1. the edition chosen by an admin;
2. a matched edition;
3. an edition with a cover;
4. an ebook (because ebook covers are upright like other books, whereas
   audiobook covers are square);
5. the oldest edition.

An edition in no library is used only when every edition of the work is outside
a library. Narrators come from all editions.

An edition can move up in this order at any time, for example after being
matched or gaining a cover. Most code that makes those changes calls
`EnsureWork` afterward, which picks again. For the rest (such as an uploaded
cover), the hourly grouping job checks for books that another edition should
describe and refreshes them.

- `media_items.locked_fields` on the work stores admin edits to the book
  separately from edition locks.
- `created_at` and `first_seen_at` are the earliest of its editions', so adding
  a new edition does not push the book to the front of Recently Added.
- `content_rating`, `content_rating_age`, `advisory_age`, and `advisory_source`
  stay empty. **They say nothing about who may see the book.** Access is judged
  per edition; any query that tests the work's own columns is wrong. See
  [Who may see a book](#who-may-see-a-book).
- `poster_path` copies the source edition's cached path, while
  `poster_source_path` stays empty so artwork jobs do not download or repair
  the cover twice.
- `status` is `matched`, which keeps works out of unmatched-title lists.

If a viewer can see a book but not its source edition, every field taken from
that edition (title, overview, genres, dates, cover, authors, and series) falls
back to the next edition in `BestEditionOrder` that the viewer may see. Admin
edits on the book itself stay. `DetailService.ShowBooksTo` applies this
fallback for a finished page of items in one step, and costs viewers without
access limits nothing. `LocalizeItemModels`, `LocalizeSectionItems`, and the
detail-page and card readers call it. **Code that builds cards or resolves book
covers without those helpers must call `ShowBooksTo` itself.** Queries that
read only covers use `shownPosterSQL`, `ListBookAuthors` reads the shown
edition's authors, and `ListSortNames` reads the author, narrator, or series
displayed beside a card when a list is sorted by that field.

Lists still filter and sort by the work row's own values, and the Authors,
Narrators, and Series tabs, facets, and person pages read from the work row as
well. A restricted viewer can therefore find a book under a genre or sort
position that does not match the fallback edition shown on its page. Because
page cursors can hold these sort values, cursors are encrypted.

## The page of a book

A book's detail page lists every edition the viewer may see, audiobooks first,
each with its own details, files, chapters, and progress. `attachBook` answers
all of this in one request.

A book counts as finished if any edition is finished, even a hidden one, while
in-progress state and progress ratio come only from visible editions; see
[What a person keeps](#what-a-person-keeps).

`catalog.PlayEdition` chooses the edition opened by the play button from the
editions that have a file the viewer may play: the edition the profile used
last, else an audiobook before an ebook. Among multiple editions of the same
format, it prefers the edition describing the book, else the first. A book no
one has opened yet can therefore show an ebook's upright cover and still start
as an audiobook.

One query (`cardEditions`) reads books' editions along with the duration, page
counts, and files the viewer may access, and one selector picks the target
edition (`OpenedEdition`, or `DescribedEdition` for a book with no file). The
detail page, list and row cards, batch card fetch, `user_data` position, and
watched marks on a book all read from this path. Do not select an edition
anywhere else, or a card and its detail page can disagree. When
`AccessFilter.ScopeFilesToLibrary` is enabled, `cardEditions` restricts results
to that library or the list's library.

Related rows on a book's page list books: the rest of its series, more by its
authors, and similar books (which share the most genres). An edition's page
shows the same rows.

## Who may see a book

A viewer sees a book when they may see at least one of its editions. That
single edition must pass every access limit at once: allowed and disabled
libraries, content rating, advisory age, and excluded tags. A book with one
edition in an allowed library and a different edition under the rating limit
stays hidden unless one edition passes both.

`catalog.ApplyItemAccess` enforces this rule along with the access rules for
every other item type. Lists, facets, counts, and reads by ID all call it; do
not duplicate it. `ItemRead` tells it what the query already guarantees:

- `Types`: when the query filters by item types. If `book` is not among them,
  `ApplyItemAccess` adds nothing for books.
- `InLibrary`: when the query joins a library. The filter names that library so
  a book appears there only if the viewer may see an edition in that library.
- `ByKey`: when the query looks up items by ID, person, or search term.

Reads by key test each candidate book with a subquery. Library reads instead
use an anti-join against books that have no visible edition: PostgreSQL cannot
turn a subquery under `OR` into a join, so it would otherwise run it per row in
a count or materialize every visible book for a single page.

Either join would double the time to count a movies library queried without an
item type, as the web app's library page does. Because only a Books library
holds books, `ApplyItemAccess` omits the book joins and excludes `type = 'book'`
when none of the queried libraries is a Books library. Each node tracks library
types in a snapshot (`catalog.TrackBooksLibraries`) that is ignored after one
minute, whenever a library changes on the node, or for any library not in the
snapshot. If a snapshot is briefly stale, books may be missing for a moment,
but a hidden book is never shown.

A viewer without access limits needs no edition check in list queries, because
a work's library memberships are the union of its editions'. Reads by ID still
run the check for books whose format is switched off; see
[books-library.md](books-library.md#switching-a-format-off).

`ApplySectionAccessFilter` and `ApplyLibraryAccessFilter` remain for queries
not yet on `ApplyItemAccess` (the shuffle pool and Audiobookshelf, neither of
which shows books). Because they cannot test all limits against a single
edition, they hide more conservatively: they hide every book from viewers with
a rating, age, tag, or edition-type limit, and hide any book that has an
edition in a disabled library.

Never copy an access filter and clear a field to check that field elsewhere;
that breaks the single-edition rule. Clear a field only in queries that return
no books.

A search index cannot enforce the single-edition rule. Meilisearch knows the
combined libraries, formats, ratings, and advisory ages across a book's
editions, but not whether one edition satisfies all limits together.
Meilisearch searches therefore filter hits through PostgreSQL (`dropHiddenHits`)
before reading totals or details, so total counts, next-page cursors, and match
scores never reveal hidden titles. Filtering on what the index does know still
matters: search returns a bounded hit set, and hidden books could otherwise
fill it.

## Lists

Every list, count, and facet shows a book once in place of its editions. An
edition without a work still appears as itself so nothing disappears while an
upgrade runs. Home and library rows follow the same rule (`applyRowItems` in
`internal/sections`). Set `ItemRead.OnePerBook` when calling `ApplyItemAccess`;
queries that do not use `ApplyItemAccess` add
`catalog.LinkedEditionExclusionWhere`. Continue rows and Audiobookshelf list
editions and omit both. History collapses plays of an edition into its book, as
it collapses episode plays into a series.

A book stores its own people, genres, and dates, so facets and counts read the
work row directly and count books.

Search returns books, and finds each by the text of its editions. What a viewer may
not see must not find a book, or a search would tell them what a hidden edition is
called. `internal/catalog/search_books.go` has the rule for both engines.

- **PostgreSQL** finds a book for a limited viewer by the titles, overviews and aliases
  of the editions they may see, and by a title or overview that an admin wrote on the
  book. The book's own row does not find it, since its text can be that of a hidden
  edition. Without limits, the row finds the book, and so do the titles of its editions;
  aliases of editions are left out there, because the join slowed every search. As with
  other item types, PostgreSQL returns people only in people results.
- **Meilisearch** holds one document per book and none for linked editions. It stores the
  titles and aliases of all editions in `title_variants`, and the book's own people
  (including every narrator). It cannot tell who may see which of them, so
  `dropHiddenHits` confirms each hit of a limited viewer in the query that checks its
  access. A book with a hidden edition stays only when every word of the search is in a
  text the viewer may read, spelled out, begun or a typo away. This depends on visible
  text alone. If a hidden text made a difference, a viewer could learn it word by word.
  For the same reason the server applies what a limited viewer excludes (`-word`) itself.
  A search by meaning stays when the viewer may see the book's source edition.

Linking an edition removes its index document, and updating an edition reindexes its
book.

The Authors, Narrators, and Series tabs count books. Viewers without limits
read them from the materialized view `audiobook_group_stats`; all other viewers
use a live query that must stay in sync with it. For a Books library with both
formats, the view also holds groups for books with an audiobook (for apps that
play nothing else), while ebook-only tabs use the live query. The view lags by
up to about a minute after a scan and up to about ten minutes after other
changes. After an admin toggles a format on or off, reads use the live query
until the view refreshes. Each book's duration in these tabs is the length of
its longest audiobook.

### Scopes, rules and sorts

The media scopes and `type` values `audiobook` and `ebook` match books that
have a visible edition in that format, and `book` matches either. A viewer who
sees only a book's ebook does not find it under `audiobook`. Pre-existing smart
collections and rows continue to work and return books.

Because a book has no files, length, or progress of its own, rules and sorts on
those fields read its editions:

| Rule or sort | A book |
| --- | --- |
| `type` | has a format when one edition has it; two rules are a test each, so a book can match both |
| `resolution`, `hdr`, `dolby_vision`, `bitrate`, `audio_language`, `subtitle_language`, `runtime` | matches when one edition does, and sorts by the highest value of any |
| `watched`, `last_watched`, `date_viewed` | is finished when any edition is, at the latest date of any |
| `in_progress`, `progress` | is in progress when any edition is, and sorts by the one used last |
| `plays` | has the plays of all its editions |
| `author`, `narrator`, `series`, `favorited`, `in_watchlist` | has these itself |

File and duration rules read only the editions matching the list's scope (for
example, audiobooks under `audiobook`) and only files accessible to the viewer
(`filesOfEditionsSQL`, since an edition can have files in multiple libraries).
Finished checks include hidden editions; in-progress checks include only
visible editions.

PostgreSQL cannot efficiently join "a file of this item, or of one of its
editions". Queries that need edition data therefore run in two parts
(`query_parts.go`): one for books (evaluating rules against editions) and one
for all other item types (using the pre-books query). Paged reads merge the
first rows from each part, and counts sum both parts. When edition rules alone
decide which books match, counts read only the editions (`countBooksSQL`).

A scope that includes books must also find audiobooks and ebooks that have no
work yet. Because that scans unlinked editions, each node caches for one minute
whether any exist and skips the scan when none do.

### Continue rows

Continue Listening and Continue Reading list editions, because resume positions
belong to editions and playback opens an edition directly. Each book still gets
at most one card, placed in the row of the edition the profile used most
recently (`internal/sections/continue_books.go`):

- Finished editions count as used: finishing a book as an ebook removes it from
  Continue Listening.
- Only editions the viewer may see count, and on a library page only editions
  in that library.
- Dismissing the card dismisses the book, since its other editions were used
  earlier.

The card carries the edition's `content_id`, the book's `work_id`, and the
book's localized title and cover. If those come from an edition the viewer may
not see, the card falls back to the edition's own title and cover.

### Other rows

- Trending, Most Watched, and What Others Watched sum plays across all editions
  of a book. Reading an ebook records no play, so only audiobooks contribute.
- Next in Your Series shows the first visible book after the ones the profile
  finished that the profile has not opened in any edition. As on cards, a
  finished play counts without progress, and plays removed from history do not
  count.
- Recently Released uses `idx_media_items_book_release_date` when the row's
  types or libraries guarantee it holds only books.
- A curated list saved with an edition's ID, or with an ID a book gave up,
  resolves to the book.
- Similar titles compare books. Audiobookshelf clients receive the audiobooks
  of the nearest books, one entry per recording.
- Editorial rows pick people and studios from movies and series only: books
  credit no director or actor, and publishers belong to editions.

A new Books library gets a Continue row for each enabled format and one row of
every other kind, so a book in both formats is not duplicated. Existing rows
saved with scope `audiobook` or `ebook` stay as configured.

### Cards

A book's card describes the edition chosen by `catalog.PlayEdition`
(`internal/api/handlers/book_cards.go`; see
[The page of a book](#the-page-of-a-book)). Marking the book finished marks
that edition. The card carries the book's formats along with that edition's
format, length or page count, and progress (omitting progress when the book is
finished). Only editions the viewer may see count, and on a library page only
those in that library. Loading a page of cards takes one query for editions and
one for their progress.

Rows, recommendations, personal lists, history, and collections pass each
finished page through `BookEditions.shownTo`, which calls `ShowBooksTo`. Any
new card listing must do the same. For a viewer with access limits, this step
re-reads the text of every book on the page, because a cached row can predate a
change in the book's source edition.

The history page shows each book once, at the newest play of any edition, and
names the book in place of any played edition the viewer may not see. Removing the book
from the history removes the plays of all its editions, hidden ones too: its card stood
for them.

### Announcements

New audiobooks and ebooks are announced individually, even when adding a second
edition of an existing book (`internal/notifications/item_kind.go`). Books are
never announced, so linking, renaming, and merging books trigger no
notifications.

## What a person keeps

Favorites, watchlist entries, ratings, Not Interested marks, and membership in
Silo's personal and server collections sit on the work. Calls naming an edition
read and write its book's state. Progress, history, and dismissed Continue
cards stay on editions, and a write of a position or an annotation on a work is
refused. An unlinked edition keeps its own state until it joins a work. Clients can
set Not Interested on movies and series only.

Personal collections with `native = false` are Audiobookshelf collections and
playlists; their members are always editions.

**Writing.** A trigger on each state table (`keep_state_on_book`) replaces an
edition's ID with its work's ID on insert, taking a share lock on both the
edition and the work. Because `EnsureWork` and item merges lock the same rows
before moving state, a concurrent write is either moved with the rest or sees
the new link.

Two kinds of writers must call `reattribute.LockBookState` (`lock_book_states`
in SQL) first:

- Writers that look up a row by ID (such as removals), so they do not search
  under an edition ID while a link is moving the row to the work.
- Writers that write multiple entries (batches, imports, or replaced/reordered
  collections), passing all IDs at once before the first write. Locking row by
  row would deadlock with an item merge; see [Concurrency](#concurrency). The
  call also reveals which IDs map to the same book, preventing PostgreSQL from
  rejecting duplicate book IDs in `INSERT ... ON CONFLICT DO UPDATE`.

**Old IDs.** When a client sends an ID that a book gave up, `book_state_item`
follows `book_state_moves` step by step to the current ID, even if another book
has since taken an intermediate ID. Item merges record retired edition IDs the
same way.

**Following the book.** Links, renames, and merges move state within their own
transaction (`internal/catalog/reattribute/book_state.go`). Splits move
nothing: the work keeps all state. When both sides hold state:

| State | What stays |
| --- | --- |
| Favorite, Not Interested | One entry, with the earliest date |
| Watchlist | One entry, with the earliest date and the first place in a synced order |
| Rating | The one given last |
| Collection entry | One entry, in the first place, with the earliest date |

A Favorite and a Not Interested mark can coexist, as on a movie. A work without
custom badges takes those of the first edition that has some. Movies and series
keep their own merge rules.

**Finished and in progress.** A book is finished when any of its editions is
finished, including hidden editions (for example, after a format is switched
off), because that reflects the person's own history. Unmarking clears every
finished edition, while responses and events never name a hidden one. Everything
else comes from visible editions: whether the book is in progress, its resume
position, and the edition marked by finishing the book (chosen via
`catalog.PlayEdition`, in the library the book was opened from when versions are kept to
it). A batch of marks writes the ebooks in the same transaction as the rest
(`userstore.AlsoWrite`; with user data in files, just before that commit). Finishing an edition removes its current book from the
watchlist.

### User stores in files

When `userdb.backend=sqlite`, an account's lists live in a SQLite file that may
be on another server and cannot join the PostgreSQL transaction. Instead, the
PostgreSQL transaction logs each move in `book_state_moves`. Renames and merges
are always logged (so writes naming old IDs can follow them); links are logged
only under this backend.

Before any read or write of a list, the SQLite store applies all unseen moves
and advances `book_state_cursor` in a single SQLite transaction. After a crash,
the file stays unchanged and the next access retries; another server sees the
advanced cursor. A write checks the cursor inside its own transaction and starts
over if the file moved on after its ID was resolved.

Moves apply in strict order so reusing an ID on a different book never mixes
their state. Because a transaction can commit after one with a higher sequence
number, readers briefly lock `book_state_moves` against writers to read a
gap-free log. The log is kept permanently because an account may not sign in
for a year. Backups of PostgreSQL and these SQLite files must be restored from
the same moment, or a file will wait for moves that the older database does not
have.

## What keeps works in step

Many writers change editions: scans, relinks, item merges, and library deletes.
Triggers from the migration that created the book tables keep works aligned:

- A work's library memberships are the union of its editions'.
- A changed cover path on the source edition propagates to the work.
- A work is deleted with its last edition. When other editions remain, the work
  loses memberships unique to the deleted edition and its text is refreshed.

When an edition is deleted, leaves its last library, or returns to a library,
the trigger clears `source_edition_id`, and `RefreshPending` lets the work
choose its source edition and narrators again. Switching a format off and back
on therefore restores the book as before. Scans, library deletes, and format
changes call `RefreshPending`, and any other code that removes editions from
libraries or brings them back must call it too. It processes every waiting work
in ID order and leaves any failed work for the next call.

`EnsureWork` gives up if other writers hold a book for several seconds, and
later scans would skip the edition as unchanged. It therefore records the
edition in `book_link_retries` with a wait that doubles from 1 minute to 1 day.
A full scan ends with `LinkMissing`, which retries up to 500 due editions and
links up to 500 editions that have no work, skipping editions whose wait has
not elapsed so they do not hold up the rest.

Cleanup that removes items without files must leave works alone.

When Match or Identify merges an edition into another item, the book's
favorites and ratings follow (`catalog.MoveBookLinksTx`). Admins cannot merge
books, audiobooks, or ebooks as items: two recordings of one book are its
editions, each with its own chapters and bookmarks.

## Admin actions on a book

A book has no file and no provider match of its own, so actions that need one
operate on its editions:

- **Refresh** runs on each edition that has a file, one after another, as a
  single job. A failed edition does not stop the others, but the job fails. A
  complete refresh resets each edition; if all succeed, it also drops the
  book's own locks.
- **Match** is refused. Admins match the audiobook or the ebook directly.
- **Edit** works on both. Editing a book locks that field on the book. Editing
  an edition's text or credits finishes with `EnsureWork` and updates the book
  unless the book has that field locked.

Running any of these on an edition also clears cached copies of its book and
notifies clients that the book changed.

A curator needs access to every library holding an edition of the book,
including libraries that hide it because its format is switched off
(`LockMetadataCurationItems`). Every write to the book re-checks this on the
locked row, since an edition from another library can join the book after the
request was authorized. When a book merges into another during a reset, the
surviving book keeps its own locks.

## Concurrency

Each `EnsureWork` call runs in one transaction and acquires locks in this
order:

1. the works, by content ID;
2. their editions and related editions, by content ID;
3. the library memberships of both, by content ID and library.

It then re-reads everything and starts over if it finds a book it did not lock.
Because an edition's data commits before `EnsureWork` runs, when two servers
add the same book at once, the later one sees the other's edition and waits for
its link. Inserting a membership locks the edition row and removing one locks
the membership row itself, so any library change is either seen on the re-read
or waits for the link.

Every other writer acquires locks in the opposite order:

1. the editions, by content ID;
2. their library memberships, by content ID and library;
3. the works, by content ID.

Triggers use this order for statements that change an edition or membership,
and `catalog.MoveBookLinksTx` uses it for item merges. For writers of
favorites, ratings, or collection entries, `lock_book_states` takes share locks
on editions and then on works before the state entries are written. To prevent
deadlocks against this opposite order, `EnsureWork` waits at most 250 ms for
any lock (well below PostgreSQL's 1-second deadlock check), so `EnsureWork`
always backs off and retries instead of aborting a delete or merge. Any code
that changes a link or deletes a work must lock the work first.

## Changes by hand

`LinkEdition`, `MoveEditionOut`, `ChooseEdition`, and `UndoChange` (`manual.go`,
`undo.go`) modify only the books the admin names, in one transaction under
`EnsureWork`'s locks, checking curation rights on every edition of those books
before writing. **They never run the link rules**, which could pull in an
edition from a library a delegated curator may not edit. Instead, the affected
editions are queued in `book_link_retries` as due, and the server groups them
asynchronously.

- **Link** marks the edition `manual` and confirms its match with the edition
  representing the book (one linked by hand, else the source edition). Linking
  another book as a whole merges it into this one.
- **Move out** gives the edition a new work and records `ignored` against every
  remaining edition. It does not leave splitting to the automatic link rules,
  because those rules would keep the existing work (and users' favorites) with
  whichever edition names its catalog ID, which could be the edition being
  moved out.
- **Undo** reverts the last change on a book for one hour
  (`book_edition_changes`), restoring the exact prior state or refusing if any
  edition is no longer where the change left it. A merged book comes back with
  its row, its locks, and its rows in `stateTables`; any row a person changed
  or removed since stays as they left it. Any new table holding user state on a
  book belongs in `stateTables`.

## Upgrading a library

Pre-existing editions get their works from the **Group Book Editions** task
(`bookworks.Upgrade`, `link_book_editions`). It runs shortly after startup and
then hourly, only when work is pending: an edition with no work, a due retry, a
work waiting for a refresh or a better source edition, or an uncopied
embedding. It stops if the server loses its advisory lock.

- **No saved state.** Remaining work is inferred from what still lacks a work,
  so the task resumes where a stopped server left off, runs again after an
  older backup is restored, and needs no reset. An advisory lock keeps it on
  one server.
- **Every book shows once.** Each edition runs in a short `EnsureWork`
  transaction. Until it commits, lists show the edition; after it commits, they
  show the work.
- **Quiet.** A work takes the earliest dates of its editions and is never
  announced. Caches and clients refresh every five minutes and at the end.
- **Search index.** Linking an edition queues search events for both the
  edition and its work so the index drops the edition and lists the book.
  Regular sync handles one batch per minute, which would leave hundreds of
  thousands of events queued for hours. The task therefore keeps one event per
  item, drains them after each batch, and waits for Meilisearch as it goes,
  keeping search at most one batch behind.
- **Embeddings.** The work copies its source edition's vector when that vector
  matches the edition's current text and the work has the same text, without
  calling a provider.
- **Links by hand.** A migration converts manual links from
  `literary_work_items` into confirmed matches; automatic links carry nothing
  over. Nothing reads the `literary_works` tables afterward, and a later
  release drops them.

A manual run also visits editions that already have a work, changing nothing
unless `EnsureWork` has learned something new since they were linked.
