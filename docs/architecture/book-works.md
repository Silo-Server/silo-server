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
- A work with a catalog ID keeps it when a refresh answers differently. A
  corrected ID in a file moves it, and so does an Identify made after
  `anchored_at`.
- When the ID a work should take belongs to another work, the two merge.

## Link rules

The first rule that applies wins:

1. An admin's link, or a confirmed match in `literary_work_match_decisions`.
2. A work ID both editions name in the same catalog.
3. An edition ID both hold, other than an ASIN. In practice this is an ISBN that
   an audiobook and an ebook share. `media_item_provider_ids` stores an ID for one
   item of each type, so two recordings with the same print ISBN never both hold
   it, and join by the other rules.
4. The same title folder, when it holds one audiobook and one ebook.
5. The same series, position and first author.
6. The same title and first author.
7. None: the edition gets a work of its own.

An ignored pair never shares a work through a rule, and a manual link is never
moved. Rules 4 to 6 do not join editions that name different works in one
catalog. Rules 5 and 6 do not join editions with different series positions, a
box set with one of its books, or two titles that differ only in a number.

Links are decided again from current data on every call, so a changed or removed
ID can move an automatic link.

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
- A work is deleted with its last edition.

When the source edition is deleted or leaves every library, the trigger clears
`source_edition_id`, and `RefreshPending` gives the work another edition's text.
Scans and library deletes call it.

Cleanup that removes items without files must leave works alone. So must a list
that shows works hide their editions, with `catalog.LinkedEditionExclusionWhere`.

## Concurrency

Each `EnsureWork` call is one transaction. It locks the works involved in ID
order, then their editions in ID order, reads everything again, and starts over
when it finds a book it has not locked. A writer that holds an edition may be
waiting for its work, in a trigger, so `EnsureWork` never waits for a linked
edition: it starts over then too. An edition's data is committed
before its call, so of two servers adding the same book at once, the later one
sees the other's edition and waits for its link.

## Upgrading a library

`EnsureWork` is idempotent and needs only the edition's ID, so a job can walk the
unlinked editions in batches and resume anywhere. Until an edition is linked, lists
keep showing it, so each book appears once throughout.
