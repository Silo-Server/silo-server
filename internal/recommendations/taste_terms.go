package recommendations

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A taste vector says which plots a profile likes. Its terms say whose films
// they are and what they are about: the directors, cast, writers and keywords
// of the titles that shaped the vector, each weighed by how much of the
// profile's taste carries it and by how rare it is in the library.

const (
	// tasteTermsKept is how many of each field's terms a profile stores,
	// strongest first. Ranking loses nothing measurable at this length and
	// starts to at 200.
	tasteTermsKept = 500
	// titleCastRead is how many of a title's leading cast count.
	titleCastRead = 10
	// keywordCountTTL is how long a server reuses its count of the library's
	// keywords, which reads every title.
	keywordCountTTL = 6 * time.Hour
	// keywordCountRetry is how long the last counts stand in after a failed
	// one, and keywordCountTimeout bounds one count.
	keywordCountRetry   = 10 * time.Minute
	keywordCountTimeout = 2 * time.Minute
)

// The fields a title's terms come from.
const (
	fieldDirector = iota
	fieldCast
	fieldWriter
	fieldKeyword
	termFieldCount
)

// titleTerms is one title's terms by field, without repeats, people by ID,
// and its public vote count, nil when unknown.
type titleTerms struct {
	fields [termFieldCount][]string
	votes  *int64
}

// tasteTerms is a profile's weight for each term of each field.
type tasteTerms [termFieldCount]map[string]float32

// tasteTermNames are the fields' names in a stored profile.
var tasteTermNames = [termFieldCount]string{"director", "cast", "writer", "keyword"}

func (t tasteTerms) MarshalJSON() ([]byte, error) {
	named := make(map[string]map[string]float32, len(t))
	for field, weights := range t {
		if len(weights) > 0 {
			named[tasteTermNames[field]] = weights
		}
	}
	return json.Marshal(named)
}

func (t *tasteTerms) UnmarshalJSON(raw []byte) error {
	var named map[string]map[string]float32
	if err := json.Unmarshal(raw, &named); err != nil {
		return err
	}
	for field, name := range tasteTermNames {
		t[field] = named[name]
	}
	return nil
}

// match is how strongly a title's terms of one field match the profile's: the
// sum of their weights over the square root of how many the title has, so a
// long list of keywords does not win by its length.
func (t tasteTerms) match(field int, title titleTerms) float64 {
	terms := title.fields[field]
	if len(terms) == 0 || len(t[field]) == 0 {
		return 0
	}
	var sum float64
	for _, term := range terms {
		sum += float64(t[field][term])
	}
	return sum / math.Sqrt(float64(len(terms)))
}

// termCounts is how many of the library's titles carry each term.
type termCounts struct {
	titles int
	fields [termFieldCount]map[string]int
}

// rarity is a term's inverse document frequency: 0 for one that every title
// or no second title carries, which cannot tell two candidates apart.
func (c termCounts) rarity(field int, term string) float64 {
	n := c.fields[field][term]
	if n < 2 || n >= c.titles {
		return 0
	}
	return math.Log(float64(c.titles) / float64(n))
}

// buildTasteTerms weighs the terms of the titles that shape a profile. Each
// title spreads its share of the profile's weight over its terms by rarity,
// at unit length per field, and a term's total is weighed by its rarity once
// more for the candidate's side of the match. It keeps the tasteTermsKept
// strongest terms of each field.
func buildTasteTerms(items []clusterItem, titles map[string]titleTerms, counts termCounts) tasteTerms {
	var out tasteTerms
	var total float64
	for _, item := range items {
		total += item.weight
	}
	if total <= 0 {
		return out
	}
	type weighed struct {
		term   string
		weight float64
	}
	for field := range out {
		sums := make(map[string]float64)
		for _, item := range items {
			var row []weighed
			var squares float64
			for _, term := range titles[item.itemID].fields[field] {
				if w := counts.rarity(field, term); w > 0 {
					row = append(row, weighed{term, w})
					squares += w * w
				}
			}
			for _, r := range row {
				sums[r.term] += item.weight / total * r.weight / math.Sqrt(squares) * r.weight
			}
		}
		ranked := make([]weighed, 0, len(sums))
		for term, w := range sums {
			ranked = append(ranked, weighed{term, w})
		}
		slices.SortFunc(ranked, func(a, b weighed) int {
			if c := cmp.Compare(b.weight, a.weight); c != 0 {
				return c
			}
			return strings.Compare(a.term, b.term)
		})
		ranked = ranked[:min(len(ranked), tasteTermsKept)]
		out[field] = make(map[string]float32, len(ranked))
		for _, r := range ranked {
			out[field][r.term] = float32(r.weight)
		}
	}
	return out
}

// readTitleTerms returns the terms and vote count of each item in itemIDs that
// exists, keyed by item ID.
func (r *Repo) readTitleTerms(ctx context.Context, itemIDs []string) (map[string]titleTerms, error) {
	out := make(map[string]titleTerms, len(itemIDs))
	if len(itemIDs) == 0 {
		return out, nil
	}
	people := `ARRAY(SELECT ip.person_id::text FROM item_people ip WHERE ip.content_id = mi.content_id AND ip.kind = `
	rows, err := r.pool.Query(ctx, `
		SELECT mi.content_id, mi.tmdb_vote_count, mi.keywords,
		       `+people+`$2),
		       `+people+`$3 ORDER BY ip.sort_order, ip.id LIMIT $4),
		       `+people+`$5)
		FROM   media_items mi
		WHERE  mi.content_id = ANY($1)`,
		itemIDs, models.PersonKindDirector, models.PersonKindActor, titleCastRead, models.PersonKindWriter)
	if err != nil {
		return nil, fmt.Errorf("get title terms: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var t titleTerms
		if err := rows.Scan(&id, &t.votes, &t.fields[fieldKeyword], &t.fields[fieldDirector], &t.fields[fieldCast], &t.fields[fieldWriter]); err != nil {
			return nil, fmt.Errorf("scan title terms: %w", err)
		}
		for field := range t.fields {
			t.fields[field] = distinctStrings(t.fields[field])
		}
		out[id] = t
	}
	return out, rows.Err()
}

// countTitleTerms counts the library's titles carrying each term of titles.
// People are counted for these titles alone, by their credits: a second
// character on one title counts again, which rarity barely notices, and
// telling them apart would read the table instead of an index. Keywords come
// from the server's shared count (see keywordCounts).
func (r *Repo) countTitleTerms(ctx context.Context, titles map[string]titleTerms) (termCounts, error) {
	keywords, total, err := r.keywords.get(ctx, r.countKeywords)
	if err != nil {
		return termCounts{}, err
	}
	counts := termCounts{titles: total}
	counts.fields[fieldKeyword] = keywords
	for field, kind := range map[int]models.PersonKind{
		fieldDirector: models.PersonKindDirector,
		fieldCast:     models.PersonKindActor,
		fieldWriter:   models.PersonKindWriter,
	} {
		people := make(map[string]struct{})
		for _, t := range titles {
			for _, id := range t.fields[field] {
				people[id] = struct{}{}
			}
		}
		ids := make([]string, 0, len(people))
		for id := range people {
			ids = append(ids, id)
		}
		counts.fields[field], err = r.countTerms(ctx, `
			SELECT person_id::text, COUNT(*) FROM item_people
			WHERE  person_id = ANY($1::text[]::bigint[]) AND kind = $2
			GROUP  BY person_id`, ids, kind)
		if err != nil {
			return termCounts{}, fmt.Errorf("count credits: %w", err)
		}
	}
	return counts, nil
}

func (r *Repo) countTerms(ctx context.Context, query string, args ...any) (map[string]int, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int)
	for rows.Next() {
		var term string
		var n int
		if err := rows.Scan(&term, &n); err != nil {
			return nil, err
		}
		counts[term] = n
	}
	return counts, rows.Err()
}

// keywordCounts holds how many of the library's recommendable titles carry
// each keyword, and how many titles there are. Each server keeps its own.
type keywordCounts struct {
	mu      sync.Mutex
	last    keywordCount
	expires time.Time
	// counting runs one count at a time, which the refreshes that need it
	// wait for together.
	counting singleflight.Group
}

// keywordCount is one count. Its map is never changed.
type keywordCount struct {
	keywords map[string]int
	titles   int
}

// get returns the counts, taking them again when they are older than
// keywordCountTTL. The count runs detached from ctx, so a refresh that is
// canceled does not cancel it for the others, and each waits only as long as
// its own ctx. A failed count gives the last counts, and is not repeated for
// keywordCountRetry; with none yet, the refresh fails and is retried like any
// other.
func (k *keywordCounts) get(ctx context.Context, count func(context.Context) (keywordCount, error)) (map[string]int, int, error) {
	if last, fresh := k.lookup(); fresh {
		return last.keywords, last.titles, nil
	}
	result := k.counting.DoChan("", func() (any, error) {
		if _, fresh := k.lookup(); fresh {
			return nil, nil
		}
		countCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keywordCountTimeout)
		defer cancel()
		counted, err := count(countCtx)
		k.mu.Lock()
		defer k.mu.Unlock()
		if err == nil {
			k.last, k.expires = counted, time.Now().Add(keywordCountTTL)
		} else if k.last.keywords != nil {
			slog.WarnContext(countCtx, "counting keywords for taste profiles failed; reusing the last counts", "component", "recommendations", "error", err)
			k.expires = time.Now().Add(keywordCountRetry)
			err = nil
		}
		return nil, err
	})
	select {
	case res := <-result:
		last, _ := k.lookup()
		return last.keywords, last.titles, res.Err
	case <-ctx.Done():
		return nil, 0, fmt.Errorf("count keywords: %w", ctx.Err())
	}
}

// lookup returns the last counts and whether they are fresh.
func (k *keywordCounts) lookup() (keywordCount, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.last, time.Now().Before(k.expires)
}

// countKeywords counts the library for keywordCounts. A keyword of a single
// title cannot match another, so it is left out.
func (r *Repo) countKeywords(ctx context.Context) (keywordCount, error) {
	var counted keywordCount
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM media_items WHERE type = ANY($1)`, recommendableMediaTypes).Scan(&counted.titles)
	if err != nil {
		return counted, fmt.Errorf("count titles: %w", err)
	}
	counted.keywords, err = r.countTerms(ctx, `
		SELECT keyword, COUNT(*)
		FROM   media_items mi, unnest(mi.keywords) AS keyword
		WHERE  mi.type = ANY($1)
		GROUP  BY keyword
		HAVING COUNT(*) > 1`, recommendableMediaTypes)
	if err != nil {
		return counted, fmt.Errorf("count keywords: %w", err)
	}
	return counted, nil
}

// getTasteTerms returns the terms stored with a profile's taste vector, none
// for a profile without one or last refreshed before terms were stored.
func (r *Repo) getTasteTerms(ctx context.Context, userID int, profileID string) (tasteTerms, error) {
	var terms tasteTerms
	var raw []byte
	err := r.pool.QueryRow(ctx,
		`SELECT taste_terms FROM user_taste_profiles WHERE user_id = $1 AND profile_id = $2 AND embedding IS NOT NULL`,
		userID, profileID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return terms, nil
	}
	if err != nil {
		return terms, fmt.Errorf("get taste terms for user %d profile %s: %w", userID, profileID, err)
	}
	if err := json.Unmarshal(raw, &terms); err != nil {
		return terms, fmt.Errorf("read taste terms for user %d profile %s: %w", userID, profileID, err)
	}
	return terms, nil
}
