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
book, else `local-<hash>` over the first free of `book:isbn:<isbn13>`,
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
3. An edition ID both hold, other than an ASIN. In practice this is an ISBN that
   an audiobook and an ebook share. `media_item_provider_ids` stores an ID for one
   item of each type, so two recordings with the same print ISBN never both hold
   it, and join by the other rules.
4. The same title folder: an audiobook and an ebook are the only books in it, one
   directly in it and the other there too or one folder down. The author's folder
   does not count.
5. The same series, position and first author.
6. The same title and first author.

An edition that matches none gets a work of its own.

`decide` does not judge one edition against the links it finds. It takes the
whole set of related editions, sorts their matches by rule and then by age, and
joins two groups unless something between them forbids it:

- a pair of editions an admin said are different books;
- an edition linked by hand in each: such a link never moves;
- two works with different IDs in one catalog. No refresh merges those;
- for rules 4 to 6, editions that name different works in one catalog;
- for rules 5 and 6, any two editions with different series positions, a box set
  and one of its books, or two titles that differ only in a number.

So every edition of the set gives the same answer, one pass settles it, and the
order in which editions are processed does not change the groups. A changed or
removed ID moves an automatic link at the next call. Two bounds are the
exception: past 2,000 books with one title or series position, or 500 files in a
folder, an edition may not find all the others.

When no edition names a work's catalog ID any more, the work's editions count as
naming it still. Otherwise a refresh that answers with another ID could empty the
work into another one.

## Which work a group gets

Favorites, ratings and collection entries sit on the work, so a work belongs to
its editions, not to its ID:

1. A work stays with the edition linked to it by hand, also while that edition is
   in no library. Otherwise it stays with an edition that names its catalog ID, and
   if none does, or its ID is local, with any of its editions. Of several, the one
   linked to it first counts. So when a refresh corrects one edition, the book and
   its favorites stay with those that still name the ID.
2. A group that holds several works keeps one: the one with a link by hand, else
   an OpenLibrary one, else a Hardcover one, else the oldest. Of two in one
   catalog, it keeps the one that has no editions in other groups.
3. Another of its works is merged into that one when all of its editions are in
   the group. The newest rating, dismissal and track preference of a profile
   wins, and the work that stays keeps its own locked fields. Otherwise the work
   goes with the editions that are elsewhere.
4. A group without a work gets a new one.

When each group that a work's editions went to has a work already, one that can
be merged whole gives way, else one that has another group to go to. If all of
them are linked by hand, none can. Then the work is merged into the group of its
first edition by rule 1, although its other editions are elsewhere.

### Files that are away

An edition in no library changes nothing between the others and follows its work.
A work whose files are all away can still get a new file (`joinAway`): after the
groups have their works, it goes to the first group that is surely the same book,
because an admin confirmed the match, or an edition there names the work's ID, or
shares another work or edition ID with it. So a file that replaces another one gets
its book with the favorites, also when its ID comes from a match after the scan. The
better of the two works stays, by the rules above. The book stays with the new
edition when the old item is deleted.

- The folder, series and title rules do not count for an edition in no library,
  except that one linked by hand keeps what is in its work.
- A catalog ID that an edition gets while it is away does not count against the ID
  of its work until it returns.
- An edition that an admin said is another book keeps the work away, and so does
  another work of the same catalog.
- A work that still has a file in a library is not reached through one that is away.
  A new edition that matches only that one gets a book of its own until the files
  return.

Two orders of processing give the same groups. They may give different local IDs,
and may leave a different one of two rival works with a catalog ID.
`TestDecideSettles` checks all of this on random libraries.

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

When an edition is deleted, leaves its last library or returns to one, the
trigger clears `source_edition_id`, and `RefreshPending` lets the work choose its
source and narrators again. So a format that is switched off and on again gives
the book from before. Scans, library deletes and format changes call it, and so
must any other code that takes editions out of libraries or brings them back. It
works off every waiting book, in ID order, and leaves one that fails for the next
call.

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

## Changes by hand

`LinkEdition`, `MoveEditionOut`, `ChooseEdition` and `UndoChange` (`manual.go`,
`undo.go`) write what the admin said and then run the link rules in the same
transaction, under the locks of `EnsureWork`.

- **Link** marks the edition `manual`, and confirms its match with the edition
  that stands for the book: one linked by hand, else the one it shows. Another
  book that is linked as a whole is merged into this one first, so the page the
  admin is on stays.
- **Move out** gives the edition a new work before the rules run. They would leave
  the work, and people's favorites, with the edition that names its catalog ID,
  which can be the one that leaves. It records `ignored` against every other
  edition.
- **Undo** reads `book_edition_changes`, which holds the links, decisions and
  choice that the change replaced. For two linked books it also holds the rows of
  `stateTables` on each, and on the one book right after. A row that is still as
  it was then goes back to its book. A table of what people say about a book as
  a whole belongs in that list too.

## Upgrading a library

The editions from before books existed get theirs from the task Group Book
Editions (`bookworks.Upgrade`, `link_book_editions`). It runs shortly after a
server starts and then hourly, and only when an edition has no work, a failed
link is due, or a work waits for a refresh.

- **No saved state.** What is left to do is what has no work yet. So it goes on
  where a stopped server left it, runs again after an older backup is restored,
  and needs no reset. An advisory lock keeps it on one server.
- **Every book shows once.** Each edition is one `EnsureWork` call, a short
  transaction. Until it commits, lists show the edition, and after that the work.
- **Quiet.** A work has the earliest dates of its editions and is never announced.
  Caches and clients refresh at most once a minute.
- **Search index.** Linking an edition queues an event for it and its work, so the
  index drops one and lists the other. The task works the events off batch by
  batch, and waits for Meilisearch as it goes, instead of leaving hundreds of
  thousands of them to a sync that takes one batch a minute.
- **Embeddings.** The work gets a copy of its source edition's vector when that is
  of the edition's current text and the work says the same. No provider is asked.
- **Links by hand.** A migration turns the manual links of `literary_work_items`
  into confirmed matches. Automatic ones carry nothing over. Nothing reads the
  `literary_works` tables afterwards; a later release drops them.

A manual run goes through the editions that have a work too. That changes nothing
unless `EnsureWork` has learned something since they were linked.
