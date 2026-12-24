# Books: works and editions

A book is one catalog item, a **work**: a `media_items` row with `type = 'book'`.
The audiobooks and ebooks people have of it are its **editions**, `media_items`
rows of type `audiobook` or `ebook`, linked in `book_editions`. An edition keeps
its own content ID, files, chapters and progress, as an episode does. A work has
no file. User-facing text says "book" and "edition", never "work".

Every audiobook and ebook in a library gets a work, including a book with one
edition. Manga chapters are `ebook` rows too, but belong to a manga series and
never get one. Podcasts are not books.

`bookworks.Service.EnsureWork` (`internal/bookworks`) is the only writer of
works and links. It takes an edition whose data is committed, applies the link
rules, and refreshes the work.

## Tables

| Table | Holds |
| --- | --- |
| `book_editions` | One row per linked edition: its work, how it was linked (`link_source`) and a confidence for display |
| `book_works` | One row per work: the edition an admin chose to describe it (`chosen_edition_id`), the edition it shows now (`source_edition_id`), and when it took its ID (`anchored_at`) |
| `book_series` | The work's series and position. A separate table because the readers of `audiobook_series` and `ebook_series` count editions |
| `book_link_retries` | Editions whose link failed, and when to try again |

## Content IDs

`book-ol-<n>` for OpenLibrary work `OL<n>W`, `book-hc-<n>` for a Hardcover
book, else `local-<hash>` over the first free of `book:isbn:<isbn13>` (see rule 3),
`book:asin:<asin>` and `book:path:<root path>` of the edition that created the
work. The scheme is frozen with `contentid.SchemeVersion`. See
[deterministic-content-id.md](deterministic-content-id.md).

- Work IDs come from `media_item_work_ids`, over all editions of the work. One
  read from a file (`source = 'file'`) beats a provider's. Then OpenLibrary beats
  Hardcover.
- A local work takes its catalog ID once an edition names one. References follow
  through `catalog.RenameContentIDsTx`, the same path a movie takes.
- A work with a catalog ID keeps it when a refresh answers differently, even
  when another work has the new ID. An ID that a file or an Identify gave one of
  its own editions after `anchored_at` moves it. `anchored_at` then advances, so
  each counts once.
- A work only takes an ID that is free. IDs are never swapped, and an edition
  outside the work has no say, whatever ID it names.

## Link rules

Two editions are one book when one of these holds. The first that applies wins:

1. An admin's link, or a confirmed match in `literary_work_match_decisions`.
2. A work ID both name in the same catalog.
3. An edition ID both hold, other than an ASIN. In practice this is an ISBN: the one
   in `media_item_provider_ids`, or else the one the edition's files gave last
   (`book_info_files.isbn`). `media_item_provider_ids` stores an ID for one item of
   each type, and none that an audiobook's files give, because they often carry that
   of the printed book. So two recordings, or an ebook and the one that replaces it,
   find each other by their files.
4. The same title folder: an audiobook and an ebook are the only books in it, one
   directly in it and the other there too or one folder down. The author's folder
   does not count.
5. The same series, position and first author.
6. The same title and first author.

An edition that matches none gets a work of its own.

`decide` does not judge one edition against the links it finds. It takes the
whole set of related editions and sorts their matches by rule. Of one rule, those
between two editions of one book come first, and then the oldest. It joins two
groups unless something between them forbids it:

- a pair of editions an admin said are different books;
- an edition linked by hand in each: such a link never moves;
- two works with different IDs in one catalog. No refresh merges those, nor one
  after the other into a third, as long as its editions name the first one's ID;
- for rules 4 to 6, editions that name different works in one catalog;
- for rules 3, 5 and 6, any two editions with different series positions, a box
  set and one of its books, or two titles that differ only in a number;
- for rule 3, any two editions that name different first authors, or whose titles
  each have a word that the other lacks. Articles and words such as "unabridged"
  do not count.

The last two keep the volumes of a series apart when their files all carry the ISBN
of the box set or of the first book. The titles of one book differ by a subtitle or
by the name of its series, which leaves one title part of the other. A translation
has an ISBN of its own. A volume without a position still joins one whose title
holds its own, as "Coast" does "Coast Harbor".

So every edition of the set gives the same answer. A changed or removed ID moves
an automatic link at the next call. Two bounds are the exception: past 2,000 books
with one title, series position or ISBN, or 500 files in a folder, an edition may
not find all the others.

A newcomer never parts a book that the same rule or a stronger one holds together.
Where the matches contradict each other, the groups therefore depend on which
editions came first. Say A and C share an OpenLibrary ID, B gets it too, but A and
B are different Hardcover books: C stays with the one that it was with. Without
such a contradiction, the order in which files come, change and are processed does
not change the groups. There are two exceptions: a provider drops an ID that it
gave before, or two parts of a book each have an edition linked by hand before
anything ties them.

When no edition names a work's catalog ID any more, the work's editions count as
naming it still. Otherwise a refresh that answers with another ID could empty the
work into another one.

## Which work a group gets

Favorites, ratings and collection entries sit on the work, so a work belongs to
its editions, not to its ID:

1. A work stays with the edition linked to it by hand. Otherwise it prefers one
   that has a file to one whose files are all missing, which may be deleted soon,
   then one that names its catalog ID, then the one linked to it first. So when a
   refresh corrects one edition, the book and its favorites stay with those that
   still name the ID.
2. A group that holds several works keeps one: the one with a link by hand, else
   an OpenLibrary one, else a Hardcover one, else the oldest. Of two in one
   catalog, it keeps the one that has no editions in other groups.
3. Another of its works is merged into that one when all of its editions are in
   the group. The newest rating, dismissal and track preference of a profile
   wins, and the work that stays keeps its own locked fields. Otherwise the work
   goes with the editions that are elsewhere.
4. A group without a work gets a new one.

When each group that a work's editions went to has a work already, another gives
way: one that can be merged whole, but not with one of its own catalog, else one
that has another group to go to, else any that can be merged. If all of them are
linked by hand, none can. Then the work is merged into the group of its
first edition by rule 1, although its other editions are elsewhere.

Which files are there does not decide. An edition in no library has files that
were removed less than the removal grace ago, or that its library hides, and once
it has a work it counts as if they were here. So hiding a format, or a file that
goes, returns or is replaced, changes no book. Two things look at the files: rule 1
above, and the title folder, where a missing file does not count beside a present
book of the same type that has replaced it. Because of rule 1, a book that parts
while files are missing can leave its catalog ID with another edition than it would
with all of them there, and that can decide what a later refresh joins.

Two orders of processing may give different local IDs, and may leave a different
one of two rival works with a catalog ID. `TestDecideSettles` checks all of this on
random libraries, and that order does not matter on those without contradictions.

An edition linked by hand is tied to its work, and to the others linked to that
work by hand. The work's automatic editions stay with it only while a rule holds
between them. So whoever links an edition to a book by hand also confirms the
pair in `literary_work_match_decisions`.

## What a work shows

Text, genres, dates, cover, authors and series come from one edition: the one an
admin chose, else a matched one, else the oldest. Narrators come from every
edition. An edition in no library is used only when all are.

- `media_items.locked_fields` of the work keeps an admin's edit of the book,
  separately from the locks of its editions.
- `created_at` and `first_seen_at` are the earliest of its editions', so a new
  edition does not move the book to the front of Recently Added.
- `content_rating`, `content_rating_age`, `advisory_age` and `advisory_source`
  stay empty. **They say nothing about who may see the book.** Access is judged on
  each edition; a query that tests the work's own columns is wrong. See
  [Who may see a book](#who-may-see-a-book).
- `poster_path` is the source edition's cached path. `poster_source_path` stays
  empty, so no artwork job downloads or repairs the cover a second time.
- `status` is `matched`, which keeps works off the lists of unmatched titles.

A viewer may see the book and not the edition it is described by. Everything that
comes from that edition is then replaced by the next one in the same order that they
may see: title, overview, genres, dates, cover, authors and series. An admin's
edits of the book itself stay. `DetailService.ShowBooksTo` does this for a finished page of
items, in one step for the page, and costs a viewer without limits nothing.
`LocalizeItemModels`, `LocalizeSectionItems` and the reads of detail pages and cards call
it. **Code that turns items into cards, or resolves their covers, without them must call
it itself.** A query that reads only covers uses
`shownPosterSQL`, and `ListBookAuthors` reads the authors of the shown edition.

Lists still filter and sort by the book's own row. So a book can be found by a genre, or
stand at a place in the alphabet, that its page does not explain to that viewer. The names
in the Authors, Narrators and Series tabs, facets and person pages come from the row too.

## The page of a book

The page lists the editions that the viewer may see, each with its own details, files and
progress. A book is finished when one of these editions is.

`catalog.PlayEdition` chooses the edition that the play button opens: the one the
profile used last, else the one the book is described by, else the first. Only
editions with a file the viewer may play count. Every surface with a play button
uses it, so that they all open the same edition.

The rows beside a book hold books: the others of its series and of its authors, and similar
ones, which share the most genres. The page of an edition has the same rows.

## Who may see a book

A viewer sees a book when they may see one of its editions. That one edition must
pass every limit at once: allowed and disabled libraries, content rating, advisory
age and excluded tags. A book with one edition in an allowed library and another
under the rating limit stays hidden unless one of them is both.

`catalog.ApplyItemAccess` is this rule and the rule for every other item. Lists,
facets, counts and reads by ID call it; do not write it again. `ItemRead` tells it
what the query already guarantees:

- `Types`, when the query keeps to item types. Without `book` among them it adds
  nothing for books.
- `InLibrary`, when the query joins a library. The filter must then name that
  library, so a book appears there only for an edition the viewer may see in it.
- `ByKey`, when the query finds its items by ID, person or search term.

A read by key tests each book it finds with a subquery. A read of a library uses an
anti-join on the books that have no visible edition instead: PostgreSQL cannot join
a subquery under `OR`, so it would run it for every row of a count, or build the set
of all visible books for one page.

Either join would double the time to count a movies library that is read without an
item type, as the web app's library page does. Only a books library holds books, so
`ApplyItemAccess` leaves the joins out when none of the read's libraries is one, and
excludes the type. It knows the library types from a snapshot that each node keeps
(`catalog.TrackBooksLibraries`). A snapshot counts for nothing once a library on the
node changed or after a minute, and never for a library it does not hold. If it is
wrong, books are missing for a moment; none is shown that should be hidden.

A viewer without limits needs no edition test in a list, because a work's
libraries are its editions'. A read by ID does, for books whose format is switched
off: see [books-library.md](books-library.md#switching-a-format-off).

`ApplySectionAccessFilter`, `ApplyMaturityLimits` and `ApplyLibraryAccessFilter`
serve queries that have not moved to `ApplyItemAccess`. They cannot judge one
edition by all limits, so they hide more: every book from a viewer with a rating,
age or tag limit or with an edition's type excluded, and a book with any edition in a
disabled library.

A copy of the filter with a field emptied, to check that field elsewhere, breaks the
rule: a book is judged by its editions under all limits together. Empty a field only
where the query returns no books.

A search index cannot apply the rule. It knows the libraries of all of a book's
editions, but not which one passes every limit. So a Meilisearch search asks the
database which hits the viewer may see before it reads anything else off them
(`dropHiddenHits`). Otherwise the total, the next page, or how well the best hit
matches would tell of a hidden title.

## Lists

Every list, count and facet shows a book once, in place of its editions. An edition
that has no book yet shows as itself, so nothing is missing while the upgrade runs.
`ItemRead.OnePerBook` asks `ApplyItemAccess` for this; a query that does not use it
adds `catalog.LinkedEditionExclusionWhere`. Continue rows and Audiobookshelf list
editions, and leave both out. History shows a play of an edition as its book, as it
shows an episode as its series.

A book holds its own people, genres and dates, so facets and counts read them from
its row and count books.

A search returns the book, and finds it by the title of any edition as well as its
own. PostgreSQL searches the titles of the editions that the viewer may see beside the
aliases. The Meilisearch index has a document for the book and none for its editions; it holds
their titles among `title_variants` and the book's own people, who include every
narrator. An edition that gets a book loses its document, and a change of an edition
reindexes its book. As for other items, PostgreSQL search finds people in their own
results only.

The Authors, Narrators and Series tabs count books. A viewer without limits reads them
from the materialized view `audiobook_group_stats`, and everyone else from a live query
that must keep matching it. The view is as old as its last refresh, which follows a scan
within about a minute and any other change within about ten. After an admin switches a
format on or off, the live query answers until then. A book is as long there as its longest
audiobook.

### Scopes, rules and sorts

The media scopes and `type` values `audiobook` and `ebook` mean the books with an
edition in that format, and `book` means either. That edition must be one the viewer
may see: a viewer who sees only the ebook of a book does not find it under
`audiobook`. Smart collections and rows stored before there were books keep working,
and list books.

A book has no files, length or progress of its own. Rules and sorts on these read its
editions:

| Rule or sort | A book |
| --- | --- |
| `resolution`, `hdr`, `dolby_vision`, `bitrate`, `audio_language`, `subtitle_language`, `runtime` | matches when one edition does, and sorts by the highest value of any |
| `watched`, `last_watched`, `date_viewed` | is finished when any edition is, at the latest date of any |
| `in_progress`, `progress` | is in progress when any edition is, and sorts by the one used last |
| `plays` | has the plays of all its editions |
| `author`, `narrator`, `series`, `favorited`, `in_watchlist` | has these itself |

Rules on files and length read the editions that the list shows the book for: under
`audiobook`, its audiobooks. Rules on what a profile did read every edition the viewer
may see, because a book finished as an ebook is finished.

PostgreSQL cannot use a join for "a file of this item, or of one of its editions". So a
definition that needs editions is read in parts (`query_parts.go`): the books, by
rules that look at editions, and everything else, by the query as it was before there
were books. A page merges the first rows of each part, and a count adds them up.

A scope that names books also has to find the audiobooks and ebooks that have no book
yet. That takes a pass over all of them, so each node notes for a minute whether there
are any, and leaves the search out when there are none.

## What keeps works in step

Many writers change editions: scans, relinks, item merges, library deletes.
Triggers in the migration that created the tables follow them:

- A work's library memberships are the union of its editions'.
- A changed cover path on the source edition reaches the work.
- A work is deleted with its last edition. One that keeps others loses the
  deleted edition's libraries, and its text is refreshed.

When the source edition is deleted or leaves every library, the trigger clears
`source_edition_id`, and `RefreshPending` gives the work another edition's text.
Scans and library deletes call it.

`EnsureWork` gives up when other writers hold a book for several seconds, and
later scans skip the edition as unchanged. So it notes the edition in
`book_link_retries`, with a wait that doubles from a minute to a day. A full scan
ends with `LinkMissing`, which tries up to 500 due editions and links up to 500
that have no work. An edition that is still waiting is skipped, so it does not
hold up the others.

Cleanup that removes items without files must leave works alone.

When Match or Identify merges an edition into another item, the book's favorites
and ratings go along (`catalog.MoveBookLinksTx`). An admin cannot merge books,
audiobooks or ebooks as items: two recordings of one book are its editions, each
with its own chapters and bookmarks.

## Concurrency

Each `EnsureWork` call is one transaction, and takes its locks in this order:

1. the works, by content ID;
2. their editions and the related ones, by content ID;
3. the library memberships of both, by content ID and library.

It then reads everything again, and starts over when it finds a book it has not
locked. An edition's data is committed before its call, so of two servers adding
the same book at once, the later one sees the other's edition and waits for its
link. A new membership needs a lock on the edition's row and a removed one on its
own, so a library change either is seen by the second read or waits for the link.

Every other writer goes the other way:

1. the editions, by content ID;
2. their library memberships, by content ID and library;
3. the works, by content ID.

The triggers do this for a statement that changes an edition or a membership, and
`catalog.MoveBookLinksTx` does it for an item merge. To rule out a deadlock with
them, `EnsureWork` waits at most 250 ms for any lock. That is well before
PostgreSQL looks for deadlocks (1 second), so it is always `EnsureWork` that gives
way and starts over, never a delete or a merge. Code that changes a link or
deletes a work must lock the work first.

## Upgrading a library

`EnsureWork` is idempotent and needs only the edition's ID.
`EditionsWithoutWork` lists the unlinked editions in ID order and in batches, so a
job can walk them and resume anywhere. It leaves out those in
`book_link_retries`, which the next full scan links. Until an edition is linked, lists
keep showing it, so each book appears once throughout.
