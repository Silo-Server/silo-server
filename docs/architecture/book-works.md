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

`ApplySectionAccessFilter` and `ApplyLibraryAccessFilter` serve queries that have not
moved to `ApplyItemAccess`: the shuffle pool and Audiobookshelf, which show no books. They cannot judge one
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
Rows on Home and library pages do the same (`applyRowItems` in `internal/sections`).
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

### Continue rows

Continue Listening and Continue Reading list editions, because the position belongs
to an edition and that is what opens. Each book still has one card, in the row of the
edition the profile used last (`internal/sections/continue_books.go`):

- Finished editions count as used. A book finished as an ebook leaves Continue
  Listening.
- Only editions the viewer may see count, and on a library page only those in that
  library.
- Dismissing the card dismisses the book: its other editions were used earlier.

The card has the edition's `content_id`, the book's `work_id`, and the book's title and
cover, in the book's translation. When these come from an edition the viewer may not
see, the card has the edition's own.

### Other rows

- Trending, Most Watched and What Others Watched add the plays of all editions up for
  the book. Reading an ebook records no play, so only audiobooks count.
- Next in Your Series shows the first book after the ones the profile finished that it
  has not opened in any edition and may see.
- A curated list saved with an edition's ID, or an ID that a book gave up, shows the
  book.
- Similar titles compare books. Audiobookshelf clients get the audiobooks of the nearest
  books, each recording for itself.
- The people and studios that editorial rows pick from are those of movies and series.
  Books credit no director or actor, and a publisher belongs to an edition.

A new books library gets a Continue row for each format it holds and one row of every
other kind, since a book in both formats would be in both. Rows stored with the scope
`audiobook` or `ebook` stay as they are.

### Cards

A book's card describes the edition that its play button opens (`catalog.PlayEdition`):
the one the profile used last, else the one the viewer is shown the book's text from, else
the first (`internal/api/handlers/book_cards.go`). It names the formats of
the book and that edition's format, length or page count, and progress. Only editions the
viewer may see count, and on a library page only those in that library. A finished book has
no progress. A page of cards reads its editions with one query and their progress with
another.

Rows, recommendations, personal lists and collections pass their finished page through
`BookEditions.shownTo`, which calls `ShowBooksTo`. A new list of cards must do the same.

### Announcements

A new audiobook or ebook is announced for itself, also when it is the second edition of
a known book (`internal/notifications/item_kind.go`). A book is never announced, so
linking, renaming and merging books is no news.

## What a person keeps

Favorites, the watchlist, ratings, Not Interested and membership of Silo's
collections, a person's and the server's, are stored on the work. Whoever names an
edition reads and writes its book's. Progress, history and dismissed Continue
cards stay on editions. An edition without a work keeps its own state until it is
linked.

Personal collections with `native = false` are Audiobookshelf's collections and
playlists. Their members are always editions.

**Writing.** A trigger on each of these tables replaces an edition's ID with its
work's (`keep_state_on_book`), so an insert of one row needs no code. It takes a
share lock on the edition and the work. `EnsureWork` and item merges lock the same
rows before they move state. A favorite set during a link is therefore either moved
with the others or sees the link.

Two kinds of writer call `reattribute.LockBookState` (in SQL `lock_book_states`)
first:

- One that finds its row by ID, such as a removal. Without the lock it can look for
  a row on the edition while a link moves it to the work.
- One that writes several entries: a batch, an import, a replaced or reordered
  collection. It passes all IDs at once, before its first write. Locks taken row by
  row would deadlock with an item merge. The locks are part of the order under
  [Concurrency](#concurrency). The answer also tells which IDs are one book, and
  PostgreSQL refuses two editions of one in an `INSERT ... ON CONFLICT DO UPDATE`.

**Old IDs.** A client can still name an ID that its book gave up.
`book_state_moves` says where each went, and `book_state_item` follows it from move
to move, also when another book has one of the IDs in between by now. An item merge
notes the edition that goes away too.

**Following the book.** A link, a rename and a merge move the state in their own
transaction (`internal/catalog/reattribute/book_state.go`). A split moves nothing:
the work keeps it all. When both sides have state:

| State | What stays |
| --- | --- |
| Favorite, Not Interested | One entry, with the earliest date |
| Watchlist | One entry, with the earliest date and the first place in a synced order |
| Rating | The one given last |
| Collection entry | One entry, in the first place, with the earliest date |

A favorite and a Not Interested mark can stand side by side, as on a movie. A work
without custom badges takes those of the first edition that has some. Movies and
series keep the rules of their own merges.

**Finished and in progress.** A book is finished when any edition is. That is the
person's own history, so an edition counts that they can no longer see, for example
because its format was switched off, and unmarking clears every finished edition.
No answer or event names a hidden one. Everything else comes from editions the
viewer may see: whether the book is in progress, the position, and the edition that
marking it finishes. That is the one its play button opens: the one the profile
used last, else the one the book shows, else its first. Finishing an edition takes
the book it then belongs to off the watchlist.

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
The log is kept for good: an account may not sign in for a year. Restore the
database and these files from the same moment, or a file waits for moves that the
older database does not have.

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

## Admin actions on a book

A book has no file and no match of its own, so actions that need one go to its
editions:

- **Refresh** runs on each edition that has a file, one after another, and counts as one
  job. A failed edition does not stop the others, but the job fails. A complete refresh
  resets each edition. When all of them succeeded, it also drops the book's own locks.
- **Match** is refused. An admin matches the audiobook or the ebook.
- **Edit** works on both. An edit of the book locks the field on the book. An edit of an
  edition's text or credits ends in `EnsureWork` and shows on the book unless the book has
  that field locked.

Each of these on an edition also clears cached copies of its book and tells clients that
the book changed.

A curator needs access to every library that holds an edition of the book, also one that
hides it because its format is switched off (`LockMetadataCurationItems`). When a book is
merged into another one during its reset, the other one keeps its locks.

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
`catalog.MoveBookLinksTx` does it for an item merge. `lock_book_states` takes
share locks on editions and then on works for whoever writes favorites, ratings or
collection entries, and the entries come after those. To rule out a deadlock with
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
