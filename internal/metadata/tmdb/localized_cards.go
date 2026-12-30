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

// CachedMediaCard lets a poster read use the queue's localized artwork
// without starting a new TMDB lookup for each image.
func (c *Client) CachedMediaCard(language, mediaType string, id int) (MediaResult, bool) {
	if c.mediaCardCache == nil || language == "" {
		return MediaResult{}, false
	}
	return c.mediaCardCache.Get(cardKey(language, mediaType, id))
}

func languageSuffix(language string) string {
	if language == "" {
		return ""
	}
	return "&language=" + url.QueryEscape(language)
}

func (c *Client) localizedPage(ctx context.Context, mediaType, path, language string) (*MediaPage, error) {
	page, err := c.fetchMediaPage(ctx, mediaType, path+languageSuffix(language))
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

func fillMissingText(cards, fallback []MediaResult) {
	type key struct {
		mediaType string
		id        int
	}
	byID := make(map[key]MediaResult, len(fallback))
	for _, card := range fallback {
		byID[key{card.MediaType, card.ID}] = card
	}
	for i, card := range cards {
		other := byID[key{card.MediaType, card.ID}]
		cards[i].Title = cmp.Or(strings.TrimSpace(card.Title), other.Title)
		cards[i].Overview = cmp.Or(strings.TrimSpace(card.Overview), other.Overview)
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
		if cached, ok := c.CachedMediaCard(language, card.MediaType, card.ID); ok {
			cards[i] = cached
		}
	}
}
