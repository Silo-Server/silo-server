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
  each edition; a query that tests the work's own columns is wrong.
- `poster_path` is the source edition's cached path. `poster_source_path` stays
  empty, so no artwork job downloads or repairs the cover a second time.
- `status` is `matched`, which keeps works off the lists of unmatched titles.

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

Cleanup that removes items without files must leave works alone. So must a list
that shows works hide their editions, with `catalog.LinkedEditionExclusionWhere`.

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
