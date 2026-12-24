package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// RatingsBackupData is a profile's own ratings as backups and profile
// exports carry them (userdata.Ratings). A rating is taken only for an item
// the profile has not rated here.
type RatingsBackupData struct{}

func (RatingsBackupData) ID() string       { return userdata.Ratings }
func (RatingsBackupData) Tables() []string { return []string{"user_ratings"} }

type ratingsDocument struct {
	Ratings []ratingEntry `json:"ratings"`
}

// ratingEntry is one rating. Backups carry Score (1 to 10); a backup written
// before scores (a restore set before version 7, a profile export before
// version 2) carries whole stars (1 to 5) as Rating instead.
type ratingEntry struct {
	Item    string    `json:"item"`
	Score   int       `json:"score,omitempty"`
	Rating  int       `json:"rating,omitempty"`
	RatedAt time.Time `json:"rated_at"`
}

// score answers the entry's rating as a score, converting legacy stars.
func (e ratingEntry) score() int {
	if e.Rating != 0 {
		return ScoreFromStars(e.Rating)
	}
	return e.Score
}

// valid reports whether the entry carries exactly one rating in range.
func (e ratingEntry) valid() bool {
	if e.Rating != 0 {
		return e.Score == 0 && e.Rating >= 1 && e.Rating <= MaxRatingScore/2
	}
	return e.Score >= 1 && e.Score <= MaxRatingScore
}

func (RatingsBackupData) Export(ctx context.Context, tx pgx.Tx, owner userdata.Owner, keep userdata.Keep) (userdata.Export, error) {
	rows, err := tx.Query(ctx, `SELECT media_item_id, rating, rated_at FROM user_ratings WHERE user_id = $1 AND profile_id = $2 ORDER BY media_item_id`,
		owner.UserID, owner.ProfileID)
	if err != nil {
		return userdata.Export{}, fmt.Errorf("reading ratings: %w", err)
	}
	defer rows.Close()
	doc := ratingsDocument{Ratings: []ratingEntry{}}
	var items []string
	for rows.Next() {
		var e ratingEntry
		if err := rows.Scan(&e.Item, &e.Score, &e.RatedAt); err != nil {
			return userdata.Export{}, err
		}
		if !keep.Has(e.Item) {
			continue
		}
		doc.Ratings = append(doc.Ratings, e)
		items = append(items, e.Item)
	}
	if err := rows.Err(); err != nil {
		return userdata.Export{}, err
	}
	data, err := json.Marshal(doc)
	return userdata.Export{Data: data, Count: len(doc.Ratings), Items: items}, err
}

func decodeRatings(data json.RawMessage) (ratingsDocument, userdata.Summary, error) {
	var doc ratingsDocument
	if err := userdata.DecodeStrict(data, &doc); err != nil {
		return doc, userdata.Summary{}, err
	}
	if err := userdata.CheckEntries("ratings", len(doc.Ratings)); err != nil {
		return doc, userdata.Summary{}, err
	}
	sum := userdata.Summary{Count: len(doc.Ratings)}
	seen := userdata.Distinct{}
	for _, e := range doc.Ratings {
		if !userdata.ValidContentID(e.Item) || !e.valid() {
			return doc, sum, fmt.Errorf("rating of %q is not valid", e.Item)
		}
		if err := seen.Add("ratings", e.Item); err != nil {
			return doc, sum, err
		}
		sum.Items = append(sum.Items, e.Item)
	}
	return doc, sum, nil
}

func (RatingsBackupData) Validate(data json.RawMessage) (userdata.Summary, error) {
	_, sum, err := decodeRatings(data)
	return sum, err
}

func (RatingsBackupData) Import(ctx context.Context, tx pgx.Tx, target userdata.Target, data json.RawMessage) (userdata.Result, error) {
	doc, _, err := decodeRatings(data)
	if err != nil {
		return userdata.Result{}, err
	}
	var res userdata.Result
	var items []string
	var ratings []int
	var at []time.Time
	for _, e := range doc.Ratings {
		local, ok, err := target.Items.Resolve(ctx, e.Item)
		if err != nil {
			return res, err
		}
		if !ok {
			res.LeftOut++
			continue
		}
		ratedAt := e.RatedAt
		if ratedAt.IsZero() {
			ratedAt = target.Now
		}
		items, ratings, at = append(items, local), append(ratings, e.score()), append(at, ratedAt)
	}
	if len(items) == 0 {
		return res, nil
	}
	entries := len(items)
	state, err := reattribute.LockBookState(ctx, tx, items)
	if err != nil {
		return res, err
	}
	if len(state) > 0 {
		// Of the ratings of one book's editions, the newest counts.
		newest := make(map[string]int, len(items))
		for i, item := range items {
			if best, ok := newest[state.Of(item)]; !ok || at[i].After(at[best]) {
				newest[state.Of(item)] = i
			}
		}
		books := slices.Sorted(maps.Keys(newest))
		bookRatings, bookTimes := make([]int, len(books)), make([]time.Time, len(books))
		for i, book := range books {
			bookRatings[i], bookTimes[i] = ratings[newest[book]], at[newest[book]]
		}
		items, ratings, at = books, bookRatings, bookTimes
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating, rated_at)
		SELECT $1, $2, u.* FROM unnest($3::text[], $4::int[], $5::timestamptz[]) AS u
		ON CONFLICT (user_id, profile_id, media_item_id) DO NOTHING`, target.UserID, target.ProfileID, items, ratings, at)
	if err != nil {
		return res, fmt.Errorf("restoring ratings: %w", err)
	}
	res.Added = int(tag.RowsAffected())
	res.Unchanged = entries - res.Added
	return res, nil
}

// Pending counts the ratings Import would add: those of items the profile
// has not rated here.
func (RatingsBackupData) Pending(ctx context.Context, tx pgx.Tx, target userdata.Target, data json.RawMessage) (userdata.Result, error) {
	doc, _, err := decodeRatings(data)
	if err != nil {
		return userdata.Result{}, err
	}
	var res userdata.Result
	ids := make([]string, 0, len(doc.Ratings))
	for _, e := range doc.Ratings {
		ids = append(ids, e.Item)
	}
	if err := userdata.PendingMissing(ctx, tx, target, &res, MissingStateSQL("user_ratings"), ids); err != nil {
		return res, fmt.Errorf("comparing ratings: %w", err)
	}
	return res, nil
}
