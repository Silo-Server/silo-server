# Meilisearch catalog index

With `catalog.search.provider` set to `meilisearch`, catalog search ranks with a
Meilisearch index that `internal/catalog` builds from PostgreSQL.
`catalog_search_index_state` names the active index, its schema version, and
the fingerprint of the index settings it was last brought to. The sync task
(`sync_catalog_search_index`, at startup and every minute) maintains it under
a Postgres advisory lock, so one node at a time does. Other nodes' search
providers re-read that row and need nothing else.

## Rebuild or settings update

A change reaches an existing index one of two ways:

- **Rebuild.** The indexed document's shape or the embedder changed: a field of
  `catalogSearchDocument` was added, removed, or computed differently
  (`SearchMeilisearchSchemaVersion`), or the embedder name, vector dimensions,
  semantic search, binary quantization, or indexed media types changed (the
  hash in `catalogSearchMeilisearchSchemaVersion`). The sync task builds a new
  index from PostgreSQL and swaps the state row to it. Until then, searches use
  the old index for keyword search when only semantic settings changed, and
  PostgreSQL otherwise; `index.rebuild_required` in the admin search status is
  true.
- **Settings update in place.** Anything else in
  `catalogSearchMeilisearchIndexSettings`: searchable, filterable, and
  displayed attributes, ranking rules, typo tolerance, pagination. It needs no
  schema version bump. When the recorded fingerprint differs from the
  server's, or is NULL, the sync task sends those settings, without
  `embedders`, to the active index, waits for Meilisearch to finish the task,
  and records the fingerprint. A failure leaves the old fingerprint, so the
  next sync retries; pending catalog events still sync meanwhile. The status
  does not report this as `rebuild_required`.

A rebuild records the fingerprint along with the rest of the state, so it
never also needs an in-place update.

## Pending events

Writes to the catalog queue events in `catalog_search_index_events`: an upsert,
a delete, or a rename (new and previous content ID). Each producer writes its
event in the transaction that makes the change, so the event commits with it.

A run of the sync task works through the outbox in rounds. The first round
reads at most `sync_batch_size` ready events. When that read comes back full,
the run starts further rounds that read up to 10 times `sync_batch_size` each,
because much of what Meilisearch spends on a write is paid once per batch. A
further round reads no more than `rebuild_batch_size` or 10,000 events, unless
`sync_batch_size` itself is larger. At the default sizes that is 5,000 events;
with `sync_batch_size` lowered to 50 it is 500. The run ends when:

- a round's read of ready events comes back short;
- a round fails, which fails the run and keeps what the earlier rounds synced;
- 45 seconds have passed, or half the time left when the rounds began if the
  task's trigger sets a maximum runtime. The run checks this between rounds, so
  it interrupts no round, and a run can take longer than that. A maximum
  runtime can still cut off the last round, whose events then stay pending.

What is still pending waits for the next run, a minute after this one ends by
default. The run holds the maintenance lock throughout, and checks that the
lock's session is alive before each further round. Another node's sync skips
its turn meanwhile. A requested rebuild waits up to 2 minutes for the lock and
is skipped if it does not get it, which a slow last round can still cause.

A round reads the outbox this way:

- It reads the oldest ready events, up to its batch size, and other pending
  upsert and delete events of the same titles (the fan-out read), backed-off
  ones included, at most 25 times the batch size of them. A rename merges only
  when it is among the oldest ready events.
- It loads each title the events name, and a rename's previous title, from
  PostgreSQL. It upserts the titles it finds and deletes the rest. The action
  of an event does not decide which; PostgreSQL does. It sends only what the
  index does not already hold (see "Document fingerprints" below).
- For a book, or an audiobook or ebook that belongs to one, it loads the book
  and all of its editions. The documents indexed for them depend on how many
  editions the book has and which one describes it (see
  [book-works.md](book-works.md#lists)).
- It marks exactly the events its two reads returned (the oldest ready events
  and the other events of their titles) as processed, in one statement, so a
  round marks at most the oldest ready events plus 25 times the batch size.
  A matching event that commits before the fan-out read can be read, and only
  the events a read returns are marked. An event that neither read returned,
  including one the cap left out, stays pending for a later round.
- When a round of at most `sync_batch_size` fails before the mark (a read,
  loading the titles, or Meilisearch), its oldest ready events back off and are
  dead-lettered after 10 attempts. The events merged into it keep their attempts
  and stay pending.
- A larger round that fails backs off nothing, because its size may be the
  cause. The failure ends the run. The next run starts with the same oldest
  events in a round of `sync_batch_size`, which backs them off if it fails too,
  so events that cannot be synced still leave the front of the queue.
- A node lost before the mark commits leaves every event it read pending.
- A rebuild marks exactly the events that were pending when it started, read
  by ID before it scans the catalog, and no others. Event IDs come from a
  sequence, so a transaction can hold an ID below one that already committed
  and commit after the scan read its title; marking every event up to the
  highest ID would mark that event processed without indexing it. An event
  that commits during the rebuild, whatever its ID, stays pending and the next
  sync reconciles its title. A rebuild that follows a backlog (Meilisearch was
  down, or settings waited for a restart) clears that backlog.

A title with many pending events is therefore sent once per round, not once per
batch. All titles in a round share the fan-out read's cap, so a title with more
pending events than the cap can take several rounds to clear. The fan-out read
returns at most 12,500 events in a round of 500, the default first round,
125,000 in a round of 5,000, the default further round, and 250,000 in the
largest, 10,000. The oldest ready events add one more batch to the mark, so
those rounds mark at most 13,000, 130,000 and 260,000 events.
The merge happens when a round reads, not when producers write: producers write
inside catalog transactions and would contend on one row per title, and the
outbox already holds events that a write-time merge would need a migration to
fix.

## Document fingerprints

An incremental sync sends only the documents and vectors the index lacks. A
metadata refresh that changes nothing the search document reads, and an event
for a title another event already covered, used to resend the whole document
with its vector (about 81 KB written for each vector, against about 0.5 KB for
the document alone).

Each indexed document carries two hidden fields, each a 128-bit truncated
SHA-256 in hex. Neither is a searchable, filterable, or displayed attribute:

- `doc_digest` covers the document's JSON encoding without `_vectors` and
  without the two digest fields, so it covers every field the document sends
  and no list of fields can fall out of step. A field tagged `json:"-"` is the
  one exception (`Aliases` today, which `title_variants` carries).
- `vector_digest` covers the embedder name and the float32 bytes of the
  vector sent. An explicit `null` vector and an absent `_vectors` (semantic
  search off) each hash to a value of their own.

Each round of a sync loads its titles from PostgreSQL, then makes one
`POST /indexes/{index}/documents/fetch` for the titles that have no row in
`catalog_search_unconfirmed_writes` (below), asking for those two digests, and
sorts each title:

| PostgreSQL | Index | Write |
| --- | --- | --- |
| document | title has an unconfirmed write, or the fetch failed | post the whole document |
| document | absent, or a digest missing | post the whole document |
| document | both digests equal | none |
| document | `vector_digest` equal, `doc_digest` differs, vector non-empty | post without `_vectors` |
| document | `vector_digest` equal, `doc_digest` differs, vector `null` or semantic search off | post the whole document |
| document | `vector_digest` differs | post the whole document |
| none | title has an unconfirmed write, or the fetch failed | delete |
| none | absent | none |
| none | present | delete |

A post replaces the whole regular document, so a field the title no longer has
(`year`, `genres`, `library_ids`) disappears, and a post without `_vectors`
keeps the stored vector, on a binary-quantized index too. Only a non-empty
vector is ever left out; the explicit `null` every episode and unembedded item
carries is always sent. The round still marks exactly the events it read,
whatever it sent. The result stored with the task run
(`task_executions.result_data`) counts the titles that needed no write
(`unchanged`) and the vectors left out (`vectors_omitted`).

The fetch needs a Meilisearch key with the `documents.get` action. When the
fetch fails for any reason but a missing index (a key without the action, a
proxy that blocks the route, a server error), or answers with fewer documents
than its total, the round writes every title as before and the next round tries
the fetch again; the first failure and the first success after it are logged
once. A missing index fails the run, because a post would create the index
with no settings. A canceled context fails the run too. The indexer keeps one
client per Meilisearch URL and key, so the flag that remembers a gzip-refusing
proxy lasts across runs.

### Unconfirmed writes

A skip is safe only if no Silo write of the title can still apply after the
fetch. A write whose answer never arrived (a timeout, a reset, a proxy's 504)
may have registered a task that applies later and overwrites a newer state the
skip left in place.

`catalog_search_unconfirmed_writes` keeps a row, keyed by provider, index UID,
and content ID, for each title with such a write. Its `task_uid` is the
Meilisearch task known to carry the title's only write that may still apply, or
NULL when it is not known which writes may still apply. The invariant: Silo
skips a title, or leaves its vector out, only when every Silo write of that
title to the active index has been seen to finish, was refused by Meilisearch,
or never left the process. A title with a row is written in full and fetches
nothing.

In these rules a run is one round of a sync.

- **Before sending,** one statement reads the row of every title the run is
  about to write or delete and replaces it with a row that has no task UID. The
  run commits it before the first HTTP call and keeps what each row held. A
  crash, or a settle that fails, therefore leaves the title pinned with no
  task, never with an older task that could finish and release it while this
  run's write is still queued.
- **Both statements run on the session that holds the maintenance lock.** A
  server whose lock session ended mid-run can no longer change the rows, so it
  cannot delete one that the next lock holder marked for a write of its own.
  Its titles stay pinned with no task.
- **After sending,** one statement settles the rows, on success and on failure
  alike:

  | Row before the run | Write seen to finish, refused, or never sent | Registered a task `v`, polling failed | Unknown fate |
  | --- | --- | --- | --- |
  | none | row deleted | task `v` | no task |
  | task `u` | task `u` | no task | no task |
  | no task | no task | no task | no task |

  A write is seen to finish when its task is `succeeded`, `failed`, or
  `canceled`. A write is refused when Meilisearch answers with an error
  `code`, or never sent when the dial failed or an earlier request of the run
  failed first. A write is of unknown fate after a timeout or reset once the
  connection opened, a non-2xx answer without a Meilisearch error `code`, a 2xx
  answer with no task UID (absent or null) or one that does not decode, or a
  canceled context. A title with two writes in flight at once keeps no task,
  so it is written in full until a rebuild; Silo makes no assumption about the
  order in which Meilisearch applies tasks.
- **Known tasks resolve** at the start of each run with events: for each
  distinct `task_uid` of the active index, one `GET /tasks/{uid}`. A finished
  status, or `task_not_found` (Meilisearch deletes only finished tasks),
  deletes those rows. A failed lookup leaves them for the next run.
- **Rows with no task stay** until a rebuild publishes a new index UID, which
  deletes every row of another index in the statement that records the new
  state. Those titles cost a full write on every event until then.
- **Servers of an older version** never write rows. The schema version bump
  that adds the digests makes every older server skip sync and rebuild once
  the new index is active, so a rolling upgrade has no writer without rows.

`catalog_search_unconfirmed_writes` is left out of backups: a restore forces a
rebuild, which deletes the rows.

## Events the producers skip

A write that changes nothing the search document reads queues no event:

- `SetStatusUnlessMatched` queues none; the document never reads an item's
  status.
- `UpdateMetadataTx` queues none for an update that sets only artwork fields
  and the locked fields. An update that clears a rating column, or sets any
  other field, queues one. `MetadataUpdate.touchesSearchDocument` zeroes the
  fields it lists and tests the rest with `reflect`, so a field added to the
  update queues an event until it is listed.
- The `episodes` update trigger ignores every column the episode document does
  not read (it reads `content_id`, `series_id`, `title`, `episode_number`, and
  `air_date`, and checks for an `episode_libraries` row). The compare drops
  named columns from the whole row, so a column added later stays covered.
- The `media_item_libraries` and `episode_libraries` update triggers queue an
  upsert only for a title whose `(title, library)` pairs differ between the old
  and new rows, so a `first_seen_at` update queues none.

Popularity has no event of its own; it refreshes when another event reindexes
the title or a rebuild runs, so fewer events refresh it less often.

## People match whole words

Cast and crew names (the `people` attribute) match only when the search's
words are whole words of a name: "hanks" finds Tom Hanks, "han" does not, and
"heat" does not find everyone named Heather. Titles keep prefix matching
and typo tolerance; people have typo tolerance off
(`typoTolerance.disableOnAttributes`).

Meilisearch matches the last query word as a prefix in every attribute it
searches, and its `prefixSearch` setting is index-wide, with no per-attribute
or per-query form. So once the index has this server's settings, each keyword
search is two queries in one `/multi-search` request
(`meilisearchKeywordQueries`):

- the keyword query, the search as typed with `attributesToSearchOn` naming
  every searched attribute but `people` (a two-term search names only the
  title attributes, `studios`, `networks`, and `year`);
- the people query (`peopleSearchRequest`), the search's words as one quoted
  phrase, which Meilisearch matches whole-word with no prefix and no typos,
  on `people` only, with the same filter, limit, and matching strategy. The
  search's exclusions (`-word`, `-"phrase"`) follow the phrase so they still
  apply, and a year hint stays outside it and also searches `year`. A search
  with no word left to match sends no people query.

`combineMeilisearchKeywordHits` merges the two: it cuts both lists against the
better of their two first hits (see below), then puts the keyword query's
hits ahead of the people query's, as attribute ranking orders titles ahead of
names within one query. An item in both keeps its first place.
Because the combined order depends on both lists from their first hit, a
search that pages by offset ranks both from the first hit up to the end of
each batch, as a hybrid search does.

## Keyword hits kept

Every keyword query of a catalog search (keyword-only, or the keyword half of
a hybrid search, and the people query with it) asks for
`showRankingScoreDetails` and keeps a hit only while it misses no more query
words than the best hit, with no more typos, and with a proximity score of at
least `meilisearchKeywordProximityShare` of the best hit's
(`meilisearchKeywordMatchCount`). The best hit is the better of the keyword
and people queries' first hits on those three rules, so an exact name match
drops title matches with a typo and an exact title match drops scattered name
matches. Words compare as missed words because a quoted phrase need not count
as many words as the same words unquoted. Each list is cut at its first hit
that fails, which is correct only because the index's `rankingRules` begin
with `words`, `typo`, `proximity`. Keep them first. A paged keyword search without a people query
compares later pages with the first page's first hit, and a cut page ends the
ranking.

### Spellings in `title_variants`

The cut drops a title that needs a typo when another needs none. Meilisearch
splits words at apostrophes and spaces and counts a query word that spans a
split as a typo, so "queens gambit" would lose "The Queen's Gambit" to any title
spelled "Queens Gambit". `catalogSearchTitleVariants` therefore indexes, for the
title, sort title, original title, and each alias:

- the title without its apostrophes ("The Queens Gambit"), as written and
  normalized, because normalizing turns "Twelve" into "12" and the query is
  sent as typed;
- for each pair of adjacent words, the pair as one word between its neighbors
  ("bladerunner 2099"). Keeping the neighbors keeps proximity, which the cut
  also compares.

A search matches its last word as a prefix, so a joined word can match an
unrelated search: "start" matches "startrek". Pairs with a word under three
letters, a number, or an article, preposition or "and" are not joined, which leaves out
the common cases ("these" for "The Sea"). The rest rank after titles that
contain the word, because `title_variants` ranks below the title attributes.
Episodes get no joined words: they outnumber every other type, and each joined
word is a new word in the index.

## Episodes rank after movies and series

An episode often has the same title as a film or series ("Pressure",
"Apocalypse Now"), and the two tie on every other ranking rule. Popularity
does not separate them for items no rating source counts votes for, so
Meilisearch's last tiebreak, the order documents were indexed in, decides,
and the episodes, which far outnumber the film, can fill the first page.

Each document carries `type_rank` (`catalogSearchTypeRank`): 1 for an
episode, 0 for every other type. The `type_rank:asc` rule sits after
`attributeRank` and `sort` and before `wordPosition`, `exactness`, and
`popularity:desc`:

- Among hits that match in the same attribute with the same words, typos, and
  proximity, a movie or series ranks ahead of an episode, even one whose match
  is more exact: "pilot" lists the film Bush Pilot ahead of the episodes titled
  "Pilot".
- A title match still ranks ahead of a match on genres or keywords, because
  `attributeRank` comes first. So does an episode's `title` match ahead of a
  movie that matches only through `original_title`, `sort_title`, or
  `title_variants`.
- `words`, `typo`, and `proximity` still lead, so the cut above holds.

The ordering happens inside Meilisearch, before the hit limit, so it costs no
extra query. A custom rule does not change `_rankingScore`. Hybrid search
already searches media and episodes separately and merges them by that score,
so the rule does not change hybrid ranking. Keep the rule in that position.

## Searches while settings are pending

Until the fingerprint is recorded, which happens only after Meilisearch has
applied the settings, searches keep using Meilisearch but do not depend on the
new settings: they omit `attributesToSearchOn`, which Meilisearch rejects when
it names an attribute the index does not search, and search every attribute
the index searches instead. They send no people query either, so people keep
prefix matching until then. Any other request the old settings reject, such as
a filter on an attribute that is not yet filterable, gets a 4xx answer; that
request falls back to PostgreSQL and does not trip the Meilisearch circuit.

Servers of two versions with different index settings sharing one index (a
rolling upgrade) each apply their own settings when they win the lock, until
only one version runs.
