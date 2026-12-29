// Package bookenrich holds the enrichment steps the book kinds share. Ebooks and
// manga use all of it. Audiobooks have their own matcher and author handling,
// and use the metadata update, artwork and literary work steps.
package bookenrich

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Kind is what sets one book kind apart in the shared steps.
type Kind struct {
	// ContentType is the item type, as providers and provider IDs name it. Only
	// lookups use it.
	ContentType string
	// Component is the slog component of the kind's enrichment.
	Component string
	// ArtworkProviderID and ArtworkContentType place cached artwork.
	ArtworkProviderID  string
	ArtworkContentType string
	// IgnoreProvider, when set, names further provider IDs to leave out of
	// lookups. It gets the lowercase provider name.
	IgnoreProvider func(provider string) bool
}

// FilterProviderIDs returns the trimmed IDs a lookup may use under lowercase
// provider names, or nil when there are none. ASINs identify an edition sold by
// one store, so they are never used.
func (k Kind) FilterProviderIDs(providerIDs map[string]string) map[string]string {
	filtered := make(map[string]string, len(providerIDs))
	for provider, providerID := range providerIDs {
		provider = strings.ToLower(strings.TrimSpace(provider))
		providerID = strings.TrimSpace(providerID)
		if provider == "" || providerID == "" || bookid.IsASINProvider(provider) ||
			(k.IgnoreProvider != nil && k.IgnoreProvider(provider)) {
			continue
		}
		filtered[provider] = providerID
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// StoredProviderIDs filters an item's stored rows like FilterProviderIDs.
func (k Kind) StoredProviderIDs(rows []*models.MediaItemProviderID) map[string]string {
	stored := make(map[string]string, len(rows))
	for _, row := range rows {
		if row != nil {
			maps.Copy(stored, k.FilterProviderIDs(map[string]string{row.Provider: row.ProviderID}))
		}
	}
	return stored
}

// EnqueueArtwork queues the remote images in result, which the caller has just
// stored on the item, for caching.
func (k Kind) EnqueueArtwork(ctx context.Context, jobs metadata.ImageCacheJobEnqueuer, contentID string, result *metadata.MetadataResult) {
	if jobs == nil || result == nil || contentID == "" {
		return
	}
	var inputs []metadata.EnqueueImageCacheJobInput
	for _, image := range []struct {
		path      string
		imageType metadata.ImageType
	}{
		{result.PosterPath, metadata.ImagePoster},
		{result.BackdropPath, metadata.ImageBackdrop},
		{result.LogoPath, metadata.ImageLogo},
	} {
		if !IsRemoteImage(image.path) {
			continue
		}
		inputs = append(inputs, metadata.EnqueueImageCacheJobInput{
			TargetType:        metadata.ImageCacheTargetItem,
			TargetContentID:   contentID,
			SeriesID:          contentID,
			SourcePath:        image.path,
			ProviderID:        k.ArtworkProviderID,
			ProviderContentID: contentID,
			ContentType:       k.ArtworkContentType,
			ImageType:         metadata.ImageTypeToString(image.imageType),
			// Enrichment has just replaced the slot's stored copy with this
			// URL, so a finished job for it no longer vouches for a copy.
			RequeueSucceeded: true,
		})
	}
	if len(inputs) == 0 {
		return
	}
	enqueueCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := jobs.EnqueueBatch(enqueueCtx, inputs); err != nil {
		slog.WarnContext(ctx, "book enrichment: failed to enqueue image cache jobs", "component", k.Component,
			"content_id", contentID,
			"count", len(inputs),
			"error", err,
		)
	}
}

// WorkLinker ties an item to the literary work its other formats belong to.
type WorkLinker interface {
	AutoLinkContent(ctx context.Context, contentID string) (string, bool, error)
}

// LinkWork links an enriched item to its literary work.
func (k Kind) LinkWork(ctx context.Context, linker WorkLinker, contentID string) {
	if linker == nil || strings.TrimSpace(contentID) == "" {
		return
	}
	workID, linked, err := linker.AutoLinkContent(ctx, contentID)
	if err != nil {
		slog.WarnContext(ctx, "book enrichment: literary work auto-link failed", "component", k.Component,
			"content_id", contentID, "error", err)
		return
	}
	if linked {
		slog.InfoContext(ctx, "book enrichment: literary work auto-linked", "component", k.Component,
			"content_id", contentID, "work_id", workID)
	}
}

// PersistAuthors replaces an item's authors with the ones in people, unless an
// admin locked them. It does nothing when people has no author.
func PersistAuthors(ctx context.Context, items *catalog.ItemRepository, persons *catalog.PersonRepository, contentID string, people []models.ItemPerson) error {
	authors := Authors(people)
	if len(authors) == 0 || items == nil || persons == nil {
		return nil
	}
	named := make([]models.Person, len(authors))
	for i := range authors {
		named[i] = authors[i].Person
	}
	personIDs, err := persons.BatchFindOrCreate(ctx, named)
	if err != nil {
		return fmt.Errorf("BatchFindOrCreate people: %w", err)
	}
	linked := make([]models.ItemPerson, 0, len(authors))
	for i, author := range authors {
		if i >= len(personIDs) || personIDs[i] == 0 {
			continue
		}
		author.ID = personIDs[i]
		linked = append(linked, author)
	}
	if len(linked) == 0 {
		return nil
	}
	existing, err := items.GetPeople(ctx, contentID)
	if err != nil {
		return fmt.Errorf("get existing people: %w", err)
	}
	merged := MergeAuthors(existing, linked)
	return items.WithFieldLocks(ctx, contentID, func(tx pgx.Tx, locks catalog.ItemFieldLocks) error {
		if metadata.BookAuthorsLocked(locks) {
			return nil
		}
		return items.ReplacePeopleTx(ctx, tx, contentID, merged)
	})
}

// Authors returns the authors in people, renumbered from zero.
func Authors(people []models.ItemPerson) []models.ItemPerson {
	authors := make([]models.ItemPerson, 0, len(people))
	for _, person := range people {
		if person.Kind != models.PersonKindAuthor {
			continue
		}
		person.SortOrder = len(authors)
		authors = append(authors, person)
	}
	return authors
}

// MergeAuthors mirrors the scanner's mergeEbookPeople semantics: the provider
// authors replace existing author (and stale narrator) credits, while every
// other curated people kind on the item is preserved.
func MergeAuthors(existing, authors []models.ItemPerson) []models.ItemPerson {
	merged := make([]models.ItemPerson, 0, len(existing)+len(authors))
	for _, person := range existing {
		if person.Kind == models.PersonKindAuthor || person.Kind == models.PersonKindNarrator {
			continue
		}
		person.SortOrder = len(merged)
		merged = append(merged, person)
	}
	for _, author := range authors {
		author.SortOrder = len(merged)
		merged = append(merged, author)
	}
	return merged
}

// MetadataUpdate builds the update for the fields the provider returned.
func MetadataUpdate(result *metadata.MetadataResult) *catalog.MetadataUpdate {
	upd := &catalog.MetadataUpdate{
		PosterPath:         nonZero(&result.PosterPath),
		PosterSourcePath:   remoteImage(&result.PosterPath),
		PosterThumbhash:    nonZero(&result.PosterThumbhash),
		BackdropPath:       nonZero(&result.BackdropPath),
		BackdropSourcePath: remoteImage(&result.BackdropPath),
		BackdropThumbhash:  nonZero(&result.BackdropThumbhash),
		LogoPath:           nonZero(&result.LogoPath),
		LogoSourcePath:     remoteImage(&result.LogoPath),
		Overview:           nonZero(&result.Overview),
		Tagline:            nonZero(&result.Tagline),
		ReleaseDate:        nonZero(&result.ReleaseDate),
		ContentRating:      nonZero(&result.ContentRating),
	}
	if len(result.Genres) > 0 {
		genres := append([]string(nil), result.Genres...)
		upd.Genres = &genres
	}
	if len(result.Studios) > 0 {
		studios := append([]string(nil), result.Studios...)
		upd.Studios = &studios
	}
	if result.Runtime > 0 {
		upd.Runtime = &result.Runtime
	}
	if result.Year > 0 {
		upd.Year = &result.Year
	}
	return upd
}

func nonZero(value *string) *string {
	if *value == "" {
		return nil
	}
	return value
}

func remoteImage(path *string) *string {
	if !IsRemoteImage(*path) {
		return nil
	}
	return path
}

// IsRemoteImage reports whether path is a URL rather than stored artwork.
func IsRemoteImage(path string) bool {
	return strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://")
}

// StampRefreshed records that enrichment settled an item, whether or not a
// provider knew it.
func StampRefreshed(ctx context.Context, pool *pgxpool.Pool, contentID string) error {
	if pool == nil {
		return nil
	}
	_, err := pool.Exec(ctx, `
		UPDATE media_items
		SET last_refreshed = $1,
		    matched_at = COALESCE(matched_at, $1),
		    status = CASE WHEN status = 'pending' THEN 'matched' ELSE status END
		WHERE content_id = $2
	`, time.Now().UTC(), contentID)
	return err
}

// PositiveEnv returns the environment variable's value when it is a positive
// integer, and fallback otherwise.
func PositiveEnv(name string, fallback int) int {
	if parsed, err := strconv.Atoi(os.Getenv(name)); err == nil && parsed > 0 {
		return parsed
	}
	return fallback
}
