# PostgreSQL catalog search

The PostgreSQL provider in `internal/catalog` combines media items, provider
aliases, and episode catalog entries. Title words use normalized `simple`
vectors; overview fallback uses English stemming. Completed title words are
ANDed and the final word uses a prefix. Short inputs follow the admission rules
in `search_query.go`. Lengths are counted after normalization, so "six" counts
as "6":

- One or two letters match whole titles only.
- Three letters match as a complete word of a title or alias, without a prefix
  or overview fallback, so "bts" finds "BTS Break the Silence".
- Common three-letter articles (`commonShortWords`: "the", "der", "les", ...)
  match whole titles only. "The" can match a quarter of a catalog, and ranking
  those rows came close to the three-second search deadline.
- Several words with a final word under four letters match titles that start
  with the query.

## Documents and maintenance

`media_items` stores the title vector, overview vector, and normalized original
and sort titles. The title vector preserves the original A/A/B weights and
concatenation positions for title, original title, and sort title. Its source
fields have a synchronous BEFORE trigger, so a committed metadata edit and its
search document become visible together. Unchanged inputs reuse their stored
documents. A content-ID move also fills a missing document, so online re-ID
cannot move an unfilled row behind the backfill's key boundary.

Episode documents live in `episode_catalog_entries`, keyed by library and
episode. Combined episode title/overview edits refresh the entry once.
Overview-only edits update the overview vector directly. File and series facet
refreshes update an existing entry in place and reuse its text documents. An
upsert would fire the BEFORE INSERT trigger, which rebuilds both documents before
ON CONFLICT discards them, so only a new entry builds documents. A moved file
refreshes both entry identities; an attribute edit within one identity refreshes
it once. A refresh writes nothing when the entry already holds the refreshed
values and both documents, so a watched change the entry does not store (a
re-probed track, a series runtime the episode overrides) costs no row or index
write. Entries store no still image; reads join it from `episodes`, so still
edits do not refresh entries. Re-ID, membership, and parent changes must keep
the entry's documents and access fields current.

The stored media document migration adds nullable columns, installs maintenance
before backfill, commits batches of 1,000 rows, then builds GIN indexes
concurrently. Retrying skips populated documents and recovers invalid index
builds. It then drops the predecessor expression indexes, which no current
query reads. A pre-upgrade binary that still issues expression queries gets the
same results without them, only slower. A normalization change must update every
stored representation.

`public.normalize_search_text` folds diacritics before it splits words, so
"shogun" and "Shōgun" share their tokens: `public.fold_search_diacritics`
decomposes text, drops combining marks U+0300-U+036F, recomposes, maps the few
letters without a decomposition (ø, đ, ł, ...) and spells out ß, æ and œ. Query
tokens built in Go pass through `foldSearchDiacritics`, which must fold exactly
like the SQL function; `TestSearchTextFoldMatchesGoPostgres` checks that they
agree.

## Ranking, counts, and continuation

The relevance order is media rank, exact title, title position, year hint,
phrase rank, title prefix rank, overview rank, whole word in the displayed
title, lower title, and content ID.
Media rank puts every series, movie, and other catalog item above every
episode: an episode often carries its show's title (Dexter's pilot is titled
"Dexter"), and its one-title document outranked the series on the later keys.
Episodes stay in the results after the catalog items. Media rank orders
full-text matches only: fuzzy matches, which run only when full text finds
fewer than five results, still follow every full-text match, so a typo match
for a series does not outrank an exact episode match. Title position
is 2 when a title, original title, sort title, or alias starts with the query,
1 when it contains the query, and 0 otherwise. When a title variant contains
the query, title prefix rank is `1 / (1 + words)` of the shortest such variant,
so shorter titles rank first. Otherwise it is `ts_rank_cd` divided by document
length (normalization 2), as is phrase rank. Cover density adds a cover for
each repeat of a query word, so it ranked "From Star Wars to Star Wars" above
the films and an alias "The Godfather & the Lady" above "The Godfather 2". The
episode exact tier computes the same rank for its constant prefix score. A
media title also counts as exact when it is the query followed by the item's
own year, as providers title remakes and reboots ("Castle (2009)");
whole-title admission accepts that form too. Episode titles have no year of
their own and do not use this rule. Access filtering precedes results, and any
accessible title or alias match suppresses the entire overview family.
Overview matches must meet the existing rank floor. This gate applies to the
complete family, including on later cursor pages.

For a single word eligible for prefix search, a whole word in the normalized
display title breaks a tie between media items. For example, a search for
"river" puts "The Blue River Story" ahead of "Amber Skies" when the sort
title "Blue River Story" and the alias "A Riverboat (2001)" tie on position
and length. This tie-break does not apply to episodes or overview matches.

When a query matches a complete three-letter word, position and length count
only variants that contain that word. If "BTSX" has the alias "Another Road
to BTS", only the alias earns a score for "BTS".

Ranks are `float8`. A cursor carries each key as text and seeks with it cast
to `numeric`; PostgreSQL compares that with a `real` rank as `float8`, so a
`real` key such as 2.4 never equals itself, and continuation skipped or
repeated rank ties. `postgresCursorConfig` names the meaning of the keys;
change it with any ranking change so older cursors are rejected
(`invalid_cursor`).

Title and alias lookups produce an indexed union of candidate IDs before media
policy checks and scoring. Media library checks remain correlated with those
identities, avoiding a scan of the entire allowed library for a rare match.
For searches with library restrictions or definition rules, episode title/library
predicates run inside an `OFFSET 0` planning boundary,
so a selective query can narrow entries through GIN before parent admission.
A LEFT JOIN checks the parent ID and series type inside a second boundary;
the outer policy requires its projected parent ID to be nonnull. The unique
parent key makes this equivalent to the original inner join/type guard while
preserving the candidate cardinality for the parent join. PostgreSQL can choose
indexed parent probes or a hash join that spills when needed. Library, maturity,
and definition checks still precede ranking and counting. These boundaries
preserve every admitted candidate. Unrestricted searches use a flattenable inner
join so PostgreSQL can parallelize admission and DISTINCT sorting for broad matches.

Ranked search uses pgx `QueryExecModeCacheDescribe`: it caches parameter and
result descriptions and executes an unnamed statement. PostgreSQL plans each
execution for the bound term and access scope. Named prepared statements can
eventually reuse a generic plan despite large differences between rare and
broad terms. The execution mode applies to cursor and legacy pages, exact
probes, counts, and fuzzy queries without changing connection-wide settings.

GIN supplies matching rows; it cannot supply this relevance order. A broad
prefix can still require scoring and sorting many matches. Candidate caps
before ranking would lose valid results. One allowed library makes episode
entries unique by episode and avoids deduplicating the full relevance tuple;
broader scopes still deduplicate memberships.

An episode-only relevance page in one allowed library can use the exact-title
tier when it has no total, year/phrase hint, grouping, rules, or seek. Equal
normalized titles share the ranking scores in this case. The index orders the
remaining lower-title/ID ties. Its four-byte normalized-title hash keeps the
tuple width at the predecessor folder/year/sort-key/ID index's shape; normalized
equality is rechecked before LIMIT to handle hash collisions. The tier returns
only when it fills the requested probe, including the has-more row. Otherwise,
the general query runs in the same snapshot. Continuations check the complete
ranking tuple before using the indexed tie boundary. FTS admission uses the
constant normalized title vector; a leading short-title lookup instead runs as a
row predicate beside the equality recheck. Correlated parent and policy checks
keep the ordered index scan ahead of LIMIT; hydration looks up only the bounded
page. The tier reuses the general query's parameter numbering, so it must
reference every bound argument: PostgreSQL rejects an unreferenced parameter
with SQLSTATE 42P18.

Exact totals use unranked candidate identities with the same admission, access,
overview gate, and overview floor. Work grouping retains scored counts because
its source cap applies before grouping. Sparse first-page FTS probes carry their
complete results and cursor keys into fuzzy augmentation, avoiding another FTS
query.

Adjacent pages use `page.next_cursor` without `seek`. Distant virtualized windows
use the root `window_cursor` with `seek`, which may scan the ordered prefix and
requires another boundary query. The wire contract and live-data continuation
rules are documented in `docs/catalog-api.md`.

## Typo fallback

A first page with fewer than five FTS hits adds trigram typo candidates for
queries with a word of four or more characters. PostgreSQL matches the query's
words other than stopwords (the whole query when none has four characters)
against title and alias trigrams and returns up to 500 candidates by trigram
rank. With "the", "the godfathr" admitted a quarter of a 190,000-title catalog
and ran close to the three-second search deadline. Whole-query similarity
favors short titles, so a long title containing every word can rank in the
hundreds. The whole-title similarity floor below still compares the full query.
The server scores each candidate's title and up to eight aliases word by word:
the four most similar to the query and the four covering the most query words,
since similarity also ranks a long alias with every word below short aliases
with one. It allows 0 edits for words of up to two characters, 1 for three to
five, and 2 for longer words (Elasticsearch's fuzziness AUTO). A word may also
match two adjacent title words joined, at one extra edit for ranking only.
Stopwords ("the", "a", "of", and similar) take no edits and need not appear. A
candidate is kept only when it matches every other query word, as
Elasticsearch's AND operator and Meilisearch's `all` strategy require. When no
candidate matches every word and FTS found nothing, the candidates missing the
fewest words remain, as Typesense's token dropping does; a candidate matching
only stopwords never does. When FTS found hits, candidates also need
whole-title similarity of at least 0.45, and none is kept unless it matches
every word. At most 50 typo rows follow the FTS hits; the total is inexact when
candidates or kept rows were capped. The offset and cursor paths share this
scoring and admission.

## People search

People search always reads PostgreSQL, whichever title search provider is
active (including Meilisearch). Matching rules are in `docs/catalog-api.md`.

`public.normalize_person_name` folds accents (`public.fold_search_diacritics`),
lowercases, collapses runs of other characters to one space, and pads both ends
with a space. `idx_people_name_normalized_trgm` indexes that expression with
GIN trigrams, avoiding a stored column and table rewrite. Padding turns
word-start matching into `LIKE '% cruz%'`, which the index serves even for a
two-letter word. Lookups disable sequential scans because PostgreSQL
overestimates rare short words and would scan the whole table expecting to hit
`LIMIT` early.

Queries matching more than 1,000 names skip credit ranking. When the query has
a word of four or more letters, or at least two words that each narrow the
search, it sorts matches by name and checks visible credits until the page is
full. A word that is only the start of another word in the query does not count
("a al" matches the same names as "al"), nor does punctuation. Other queries,
such as one short word, match too much of the table to sort, so they walk names
in index order instead.

For typos, PostgreSQL normalizes both query and names, because which characters
count as letters depends on the database locale; Go only compares the resulting
words. One edit leaves parts of a word untouched, so `LIKE` patterns over those
parts pull up to 50,000 candidates from the index, and Go computes the exact
edit distance and applies the rules. A query that hits the cap can miss typo
matches. Above 1,000 typo matches, the same sort-and-check query lists them by
typos, then name. Trigram similarity was not used because short words share too
few trigrams: "hakns" and "hanks" share only two. Two typos hitting both the
first and last third of a long word are missed.

## Card enrichment

Catalog and section badges select a file winner in SQL and decode only that
file's track metadata. Their historical tie orders differ and remain distinct.
SQL resolution and HDR ordering must match `internal/overlays`, including Go's
Unicode whitespace rules. The HDR rank runs its regex tests only for tracks
that pass a regex-free check, so that check must hold for every track those
tests can rank as HDR or Dolby Vision.

For a PostgreSQL progress store sharing the catalog pool and account, series
and season play targets select the validated anchor, newest visible resumable
episode, first unwatched episode, or first available episode in SQL. The store
supplies the visible-progress relation, so profile history hiding and the
second-precision `updated_at` used for resume ties stay defined in `pgstore`.
Availability, history hiding, library access, and quality limits apply to every
branch. First-episode selection compares indexed winners from each
scope, with regular seasons before specials. The first-unwatched walk reads
the profile's progress in the requested series once, as one primary-key range
seek per provider-anchored series (an episode ID embeds its series anchor), and
tests each episode against the completed rows before looking for its file. The
read is fenced so it never becomes a pass over the profile's history, and it
leaves completion to the lookup so the completed-history cursor index, which
cannot bound the range, never serves it. The lookup hashes the set whatever the
planner estimates for it. Episodes whose ID lacks the series prefix keep the
unique-key lookup, which also holds when statistics lag a bulk import. Each
card reads its own scopes rather than scanning every card's. Other stores
retain their own progress reads, and leaf-only cards retain the existing query.

Database tests in `scripts/ci/db-pins.txt` enforce document and ordering parity,
cursor behavior, winner accuracy, and query/row/function-call budgets. Timing
comparisons need an isolated dataset with representative statistics and load;
unit timings do not establish production capacity.
