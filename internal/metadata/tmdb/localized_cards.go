package tmdb

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Saved requests can span many pages. Reuse the small, public TMDB cards
// search, discovery and detail already read, never the viewer's request state.
func cardKey(language, mediaType string, id int) string {
	return "card:" + language + ":" + mediaType + ":" + strconv.Itoa(id)
}

func (c *Client) rememberCard(language string, card MediaResult) {
	if c.mediaCardCache != nil && language != "" && card.ID > 0 {
		c.mediaCardCache.Set(cardKey(language, card.MediaType, card.ID), card, c.responseCacheTTL)
	}
}

func languageSuffix(language string) string {
	if language == "" {
		return ""
	}
	return "&language=" + url.QueryEscape(language)
}

func (c *Client) localizedPage(ctx context.Context, mediaType, path, language string) (*MediaPage, error) {
	page, err := c.fetchMediaPage(ctx, mediaType, path+languageSuffix(language))
	if language != "" && errors.Is(err, errInvalidParameters) {
		// TMDB can reject a language that the profile accepts. Retry the
		// same page once without it, leaving the translated card cache alone.
		fallbackCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return c.fetchMediaPage(fallbackCtx, mediaType, path)
	}
	if err != nil || language == "" {
		return page, err
	}
	// One fallback page, never one call per incomplete translation. Search
	// results can change order or membership when the language changes.
	if language != "en" && language != "en-US" && slices.ContainsFunc(page.Results, func(card MediaResult) bool {
		return strings.TrimSpace(card.Title) == "" || strings.TrimSpace(card.Overview) == ""
	}) {
		fallbackCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if base, err := c.fetchMediaPage(fallbackCtx, mediaType, path); err == nil {
			fillMissingText(page.Results, base.Results)
		}
	}
	for _, card := range page.Results {
		c.rememberCard(language, card)
	}
	return page, nil
}

type mediaKey struct {
	mediaType string
	id        int
}

func indexCards(cards []MediaResult) map[mediaKey]MediaResult {
	byID := make(map[mediaKey]MediaResult, len(cards))
	for _, card := range cards {
		byID[mediaKey{card.MediaType, card.ID}] = card
	}
	return byID
}

func fillMissingText(cards, fallback []MediaResult) {
	byID := indexCards(fallback)
	for i, card := range cards {
		other := byID[mediaKey{card.MediaType, card.ID}]
		cards[i].Title = cmp.Or(strings.TrimSpace(card.Title), other.Title)
		cards[i].Overview = cmp.Or(strings.TrimSpace(card.Overview), other.Overview)
	}
}

// LocalizeRelated keeps the default detail's genre and recommendation order.
// A translation can omit entries, reorder them or supply only some fields.
func (d *MediaDetail) LocalizeRelated(local *MediaDetail) {
	if len(d.genreEntries) > 0 && len(local.genreEntries) > 0 {
		names := make(map[int]string, len(local.genreEntries))
		for _, genre := range local.genreEntries {
			if genre.ID > 0 {
				names[genre.ID] = strings.TrimSpace(genre.Name)
			}
		}
		genres := slices.Clone(d.genreEntries)
		for i, genre := range genres {
			genres[i].Name = cmp.Or(names[genre.ID], genre.Name)
		}
		d.Genres = namesFromGenres(genres)
	}
	if len(local.Recommendations) == 0 {
		return
	}
	byID := indexCards(local.Recommendations)
	d.Recommendations = slices.Clone(d.Recommendations)
	for i := range d.Recommendations {
		card := &d.Recommendations[i]
		translated := byID[mediaKey{card.MediaType, card.ID}]
		card.Title = cmp.Or(strings.TrimSpace(translated.Title), card.Title)
		card.Overview = cmp.Or(strings.TrimSpace(translated.Overview), card.Overview)
		card.PosterPath = cmp.Or(translated.PosterPath, card.PosterPath)
		card.BackdropPath = cmp.Or(translated.BackdropPath, card.BackdropPath)
	}
}

// LocalizedCards fills a page of (media type, ID) pairs in place. TMDB has
// no batch lookup by ID. Spend at most four misses on a cold page, in
// parallel, and leave the stored fields in use on a miss or timeout. Further
// reads fill the next misses, including on a server restarted mid-request.
func (c *Client) LocalizedCards(ctx context.Context, language string, cards []MediaResult) {
	if c.mediaCardCache == nil || language == "" || len(cards) == 0 {
		return
	}
	const budget = 4
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var wg sync.WaitGroup
	started := make(map[string]bool)
	for _, card := range cards {
		key := cardKey(language, card.MediaType, card.ID)
		if _, ok := c.mediaCardCache.Get(key); ok || started[key] || card.ID <= 0 {
			continue
		}
		started[key] = true
		wg.Go(func() {
			_, _ = c.sharedFetch(ctx, key, func(ctx context.Context) (any, error) {
				if _, ok := c.mediaCardCache.Get(key); ok {
					return nil, nil
				}
				result, err := c.mediaCard(ctx, card.MediaType, card.ID, language)
				if err == nil && result.ID == card.ID {
					c.rememberCard(language, *result)
				} else if errors.Is(err, ErrNotFound) {
					// Removed titles at the start of a page must not spend
					// every read's budget and starve the rest of the list.
					c.mediaCardCache.Set(key, MediaResult{ID: card.ID, MediaType: card.MediaType}, time.Minute)
				}
				return nil, err
			})
		})
		if len(started) == budget {
			break
		}
	}
	wg.Wait()
	for i, card := range cards {
		if cached, ok := c.mediaCardCache.Get(cardKey(language, card.MediaType, card.ID)); ok {
			cards[i] = cached
		}
	}
}
