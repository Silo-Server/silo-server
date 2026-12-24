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
  when another work has the new ID. A corrected ID in a file moves it, and so
  does an Identify made after `anchored_at`.
- When the ID a work moves to belongs to another work, the two merge. The newest
  rating of a profile wins, and the work that stays keeps its own locked fields.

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

So the grouping depends on the editions, the decisions and the works' catalog
IDs, never on the order in which editions are processed or on an earlier
automatic link. Every edition of the set gives the same answer, one pass settles
it, and a changed or removed ID moves an automatic link at the next call.
`TestDecideSettles` checks this on random libraries. Two bounds are the
exception: past 2,000 books with one title or series position, or 500 files in a
folder, an edition may not find all the others.

When no edition names a work's catalog ID any more, the work's editions count as
naming it still. Otherwise a refresh that answers with another ID could empty the
work into another one.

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
Scans and library deletes call it. A full scan also calls `LinkMissing`, which
links editions whose link failed, because later scans skip them as unchanged.

Cleanup that removes items without files must leave works alone. So must a list
that shows works hide their editions, with `catalog.LinkedEditionExclusionWhere`.

Merging two editions carries the book's favorites and ratings along
(`catalog.MoveBookLinksTx`). Merging two books as items is refused, since the next
scan would sort their editions out again.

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

Every other writer goes the other way: from an edition or a membership to its
work, in a trigger or in an item merge, and locks several works by content ID. To
rule out a deadlock with them, `EnsureWork` waits at most 250 ms for any lock. That
is well before PostgreSQL looks for deadlocks (1 second), so it is always
`EnsureWork` that gives way and starts over, never a delete or a merge. Code that
changes a link or deletes a work must lock the work first.

## Upgrading a library

`EnsureWork` is idempotent and needs only the edition's ID.
`EditionsWithoutWork` lists the unlinked editions in ID order and in batches, so a
job can walk them and resume anywhere. Until an edition is linked, lists
keep showing it, so each book appears once throughout.
