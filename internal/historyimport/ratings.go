package historyimport

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// RatingsWriter writes a profile's rating of an item. *catalog.RatingsRepo
// implements it.
type RatingsWriter interface {
	SetIfUnchanged(ctx context.Context, userID int, profileID, mediaItemID string, observed catalog.ObservedRating, score int, ratedAt time.Time) (bool, error)
}

// SetRatingsWriter installs where runs write the ratings they import.
func (s *Service) SetRatingsWriter(ratings RatingsWriter) {
	if s != nil {
		s.ratings = ratings
	}
}

// applyRating writes a matched record's rating. Silo rates only movies and
// series, so an episode's rating is counted for one run warning instead. A
// repeat is not counted, because its item's watch record carried the rating.
func (a *runApplier) applyRating(ctx context.Context, record Record, match *Match) {
	summary := a.summary
	if match.Kind != KindMovie && match.Kind != KindSeries {
		if !record.RepeatOfWatch {
			summary.EpisodeRatingsSkipped++
			upsertCountWarning(summary, warnEpisodeRatingsSkipped, summary.EpisodeRatingsSkipped)
		}
		return
	}
	applied, err := a.service.importRating(ctx, a.run.UserID, a.run.ProfileID, match.MediaItemID, record)
	if err != nil {
		addRunWarning(summary, err.Error())
	} else if applied {
		summary.RatingsImported++
	}
}

// importRating adds the record's rating only where the profile has none, so a
// rating made in Silo always wins and re-running an import changes nothing. It
// keeps the source's rating time, which a watch provider's rating merge
// compares; without one the rating is dated now.
func (s *Service) importRating(ctx context.Context, userID int, profileID, mediaItemID string, record Record) (bool, error) {
	if s.ratings == nil {
		return false, errors.New("ratings import: ratings store not configured")
	}
	ratedAt := time.Now().UTC()
	if record.RatedAt != nil {
		ratedAt = record.RatedAt.UTC()
	}
	applied, err := s.ratings.SetIfUnchanged(ctx, userID, profileID, mediaItemID, catalog.ObservedRating{}, record.Rating, ratedAt)
	if err != nil {
		return false, fmt.Errorf("ratings import: rate %s: %w", mediaItemID, err)
	}
	return applied, nil
}
