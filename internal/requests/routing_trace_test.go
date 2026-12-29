package requests

import (
	"context"
	"testing"
)

func ratingPtr(r string) *string { return &r }

type certTMDB struct {
	fakeTMDBClient
	rating string
	err    error
	calls  int
}

func (c *certTMDB) GetCertification(context.Context, string, int) (string, error) {
	c.calls++
	return c.rating, c.err
}

var _ TMDBCertificationClient = (*certTMDB)(nil)

// A ceiling compares ratings by their own ages, not parental-control tiers:
// "TV-Y7 or lower" does not take TV-PG.
func TestRatingCeilingUsesEachRatingsOwnAge(t *testing.T) {
	for _, tc := range []struct {
		rating, max string
		want        bool
	}{
		{"TV-PG", "TV-Y7", false},
		{"TV-Y", "TV-Y7", true},
		{"PG-13", "PG", false},
		{"G", "PG", true},
		{"NC-17", "R", false},
	} {
		if got := ratingWithin(ratingPtr(tc.rating), tc.max); got != tc.want {
			t.Errorf("%s within %s = %v, want %v", tc.rating, tc.max, got, tc.want)
		}
	}
}
