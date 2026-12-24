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
| `book_state_moves` | Where the favorites and collection entries of an ID went, in order |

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
   the group. Their state is joined as in [What a person keeps](#what-a-person-keeps),
   and the work that stays keeps its own locked fields. Otherwise the work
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

## What a person keeps

Favorites, the watchlist, ratings, Not Interested and membership of Silo's
collections, a person's and the server's, are stored on the work. Whoever names an
edition reads and writes its book's. Progress, history and dismissed Continue
cards stay on editions. An edition without a work keeps its own state until it is
linked.

Personal collections with `native = false` are Audiobookshelf's collections and
playlists. Their members are always editions.

**Writing.** A trigger on each of these tables replaces an edition's ID with its
work's (`keep_state_on_book`), so an insert needs no code. `lock_book_state`, which
it calls, takes a share lock on the edition or the work. `EnsureWork` locks the
same rows before it moves state. A favorite set during a link is therefore either
moved with the others or sees the link. A removal by ID has the same race: call
`lock_book_state` in a statement of its own first, as `pgstore/book_state.go`
does. Without that, the removal can look for a row on the edition while a link
moves it to the work.

An `INSERT ... ON CONFLICT DO UPDATE` with two editions of one work fails in
PostgreSQL. Such a writer maps and deduplicates its IDs first.

**Following the book.** A link, a rename and a merge move the state in their own
transaction (`internal/catalog/reattribute/book_state.go`). A split moves nothing:
the work keeps it all. When both sides have state:

| State | What stays |
| --- | --- |
| Favorite, Not Interested | One entry, with the earliest date |
| Watchlist | One entry, with the earliest date and the first place in a synced order |
| Rating | The one given last |
| Collection entry | One entry, in the first place, with the earliest date |

A favorite and a Not Interested mark can stand side by side, as on a movie.

**Finished and in progress.** A book is finished when any edition is, and in
progress when any is. Marking it finished marks the edition its play button opens:
the one the profile used last, else the one the book shows, else its first, among
those the viewer may see. Unmarking clears every finished edition the viewer may
see. Finishing an edition takes the book off the watchlist.

### User stores in files

With `userdb.backend=sqlite`, an account's lists are in a file that may be on
another server, and cannot join the transaction. The transaction notes the move in
`book_state_moves` instead. Renames and merges are always noted, because a write
that still names the old ID follows them; links only with this backend.

The file applies the moves it has not seen before any read or write of a list,
and keeps the number of the last one in `book_state_cursor`. Both happen in one
SQLite transaction. After a crash the file is unchanged and the next use tries
again. A second server finds the cursor advanced. A write compares the cursor in
its own transaction and starts over when the file moved on since its ID was
resolved.

Moves are applied in order, so an ID that one book gave up and another took does
not mix the two. A transaction can commit after one with a higher number, so the
file locks the table against writers for a moment and reads a log without gaps.
The log is kept for good: an account may not sign in for a year.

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
`undo.go`) change the books that the admin names, in one transaction under the
locks of `EnsureWork`. They check the admin's rights on every edition of those
books before they write. **They never run the link rules**: those could bring in an
edition from a library that a delegated curator may not edit. The editions go to
`book_link_retries` instead, as due, and the server groups them on its own.

- **Link** marks the edition `manual`, and confirms its match with the edition
  that stands for the book: one linked by hand, else the one it shows. Another
  book that is linked as a whole is merged into this one.
- **Move out** gives the edition a new work and records `ignored` against every
  other edition. The rules alone would leave the work, and people's favorites,
  with the edition that names its catalog ID, which can be the one that leaves.
- **Undo** is for the last change of a book, for an hour (`book_edition_changes`).
  It puts back exactly what the change did, or refuses when an edition is not
  where the change left it. A merged book comes back with its row, its locks and
  the rows of `stateTables`. A row that a person changed or removed since stays as
  they left it. A table of what people say about a book belongs in that list.

## Upgrading a library

The editions from before books existed get theirs from the task Group Book
Editions (`bookworks.Upgrade`, `link_book_editions`). It runs shortly after a
server starts and then hourly, and only when an edition has no work, a failed
link is due, a work waits for a refresh, or an embedding was not copied. It stops
when its server loses the lock.

- **No saved state.** What is left to do is what has no work yet. So it goes on
  where a stopped server left it, runs again after an older backup is restored,
  and needs no reset. An advisory lock keeps it on one server.
- **Every book shows once.** Each edition is one `EnsureWork` call, a short
  transaction. Until it commits, lists show the edition, and after that the work.
- **Quiet.** A work has the earliest dates of its editions and is never announced.
  Caches and clients refresh every five minutes and at the end.
- **Search index.** Linking an edition queues an event for it and its work, so the
  index drops one and lists the other. The server's own sync takes one batch a
  minute, which would leave hundreds of thousands of events for hours. So the task
  keeps one event for each item, works them off after each of its batches, and
  waits for Meilisearch while it does. Search is then one batch behind at most.
- **Embeddings.** The work gets a copy of its source edition's vector when that is
  of the edition's current text and the work says the same. No provider is asked.
- **Links by hand.** A migration turns the manual links of `literary_work_items`
  into confirmed matches. Automatic ones carry nothing over. Nothing reads the
  `literary_works` tables afterwards; a later release drops them.

A manual run goes through the editions that have a work too. That changes nothing
unless `EnsureWork` has learned something since they were linked.
