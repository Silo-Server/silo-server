package handlers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/overlays"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	// AdminCollectionMaxReplaceItems bounds synchronous full replacement of a
	// manual admin collection (diff-only unnest SQL under a 4 MiB body cap).
	AdminCollectionMaxReplaceItems = 5000
	// AdminCollectionMaxPatchItems bounds combined add and remove entries in one
	// incremental manual collection patch.
	AdminCollectionMaxPatchItems = 1000
	// AdminCollectionMaxUnmatchedSample caps unmatched entries returned in a
	// sync result.
	AdminCollectionMaxUnmatchedSample = 25
	adminCollectionBatchCodeInvalid   = "invalid"
	adminCollectionBatchCodeConflict  = "conflict"
)

// AdminCollectionItemRef identifies one catalog item by content_id, imdb_id,
// tvdb_id, or typed tmdb_id.
type AdminCollectionItemRef struct {
	ContentID string
	ImdbID    string
	TvdbID    string
	TmdbID    string
	MediaType string
}

// AdminCollectionUnmatchedItem records one reference that could not be matched
// to a title in the collection's libraries.
type AdminCollectionUnmatchedItem struct {
	Index  int
	Reason string
	Ref    string
}

// AdminCollectionItemsSyncResult summarizes a replace or patch of a manual
// admin collection's items.
type AdminCollectionItemsSyncResult struct {
	Revision        int64
	ItemCount       int
	Matched         int
	Unmatched       int
	Removed         int
	UnmatchedSample []AdminCollectionUnmatchedItem
}

// AdminCollectionBatchError carries an indexed validation refusal back to v2.
type AdminCollectionBatchError struct {
	Location string
	Code     string
	Detail   string
}

func (e *AdminCollectionBatchError) Error() string {
	return fmt.Sprintf("%s: %s", e.Location, e.Detail)
}

func validateAdminCollectionItemRef(ref AdminCollectionItemRef, loc string) error {
	count := 0
	for _, v := range []string{ref.ContentID, ref.ImdbID, ref.TvdbID, ref.TmdbID} {
		if strings.TrimSpace(v) != "" {
			count++
		}
	}
	if count != 1 {
		return &AdminCollectionBatchError{
			Location: loc,
			Code:     adminCollectionBatchCodeInvalid,
			Detail:   "specify exactly one of content_id, imdb_id, tvdb_id, or tmdb_id",
		}
	}
	if strings.TrimSpace(ref.TmdbID) != "" {
		mt := strings.ToLower(strings.TrimSpace(ref.MediaType))
		if mt != catalog.AdminCatalogTypeMovie && mt != catalog.AdminCatalogTypeSeries {
			return &AdminCollectionBatchError{
				Location: loc + ".type",
				Code:     adminCollectionBatchCodeInvalid,
				Detail:   "type must be movie or series when matching by tmdb_id",
			}
		}
	} else if strings.TrimSpace(ref.MediaType) != "" {
		return &AdminCollectionBatchError{
			Location: loc + ".type",
			Code:     adminCollectionBatchCodeInvalid,
			Detail:   "type is only allowed with tmdb_id",
		}
	}
	return nil
}

func normalizeCollectionTMDBID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	end := 0
	for end < len(trimmed) && trimmed[end] >= '0' && trimmed[end] <= '9' {
		end++
	}
	if end > 0 && (end == len(trimmed) || trimmed[end] == '-') {
		return trimmed[:end]
	}
	return trimmed
}

func dedupeTrimmed(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// lockRefBooks finds and locks the books that the content IDs of a request name,
// the additions and removals of a patch together.
func lockRefBooks(ctx context.Context, lookup catalog.ManualItemLookup, refs ...AdminCollectionItemRef) (userstore.BookState, error) {
	var ids []string
	for _, ref := range refs {
		if id := strings.TrimSpace(ref.ContentID); id != "" {
			ids = append(ids, id)
		}
	}
	return lookup.LockBooks(ctx, ids)
}

// resolveCollectionRefs returns the catalog items that refs name, in order.
// books is lockRefBooks' answer: an edition stands for its book, and an old ID
// for the present one. Editions of one book are one item.
//
// For removals, added contains the resolved additions in the same patch.
// Check overlap before compacting unmatched references so errors name the input index.
func resolveCollectionRefs(
	ctx context.Context,
	lookup catalog.ManualItemLookup,
	books userstore.BookState,
	refs []AdminCollectionItemRef,
	locPrefix string,
	added map[string]bool,
) (orderedIDs []string, unmatched int, sample []AdminCollectionUnmatchedItem, err error) {
	sample = []AdminCollectionUnmatchedItem{}
	if len(refs) == 0 {
		return nil, 0, sample, nil
	}
	var contentIDs, imdbIDs, tvdbIDs, tmdbMovies, tmdbSeries []string
	for i, ref := range refs {
		loc := fmt.Sprintf("%s[%d]", locPrefix, i)
		if err := validateAdminCollectionItemRef(ref, loc); err != nil {
			return nil, 0, nil, err
		}
		switch {
		case strings.TrimSpace(ref.ContentID) != "":
			contentIDs = append(contentIDs, books.Of(strings.TrimSpace(ref.ContentID)))
		case strings.TrimSpace(ref.ImdbID) != "":
			imdbIDs = append(imdbIDs, strings.ToLower(strings.TrimSpace(ref.ImdbID)))
		case strings.TrimSpace(ref.TvdbID) != "":
			tvdbIDs = append(tvdbIDs, strings.TrimSpace(ref.TvdbID))
		case strings.TrimSpace(ref.TmdbID) != "":
			norm := normalizeCollectionTMDBID(ref.TmdbID)
			if strings.EqualFold(strings.TrimSpace(ref.MediaType), catalog.AdminCatalogTypeMovie) {
				tmdbMovies = append(tmdbMovies, norm)
			} else {
				tmdbSeries = append(tmdbSeries, norm)
			}
		}
	}

	// A direct removal may name a stored member that has since left the
	// library, just as in RemoveAdminCollectionItem. External IDs always
	// resolve in the collection's libraries.
	var contentFound map[string]bool
	if added == nil {
		contentFound, err = lookup.AccessibleIDs(ctx, dedupeTrimmed(contentIDs))
		if err != nil {
			return nil, 0, nil, err
		}
	}

	var ext overlays.ExternalRefMatches
	if len(imdbIDs) > 0 || len(tvdbIDs) > 0 || len(tmdbMovies) > 0 || len(tmdbSeries) > 0 {
		ext, err = lookup.ResolveExternalRefs(ctx, overlays.ExternalRefBatch{
			IMDbIDs:       dedupeTrimmed(imdbIDs),
			TVDBIDs:       dedupeTrimmed(tvdbIDs),
			TMDBMovieIDs:  dedupeTrimmed(tmdbMovies),
			TMDBSeriesIDs: dedupeTrimmed(tmdbSeries),
		})
		if err != nil {
			return nil, 0, nil, err
		}
	}

	orderedIDs = make([]string, 0, len(refs))
	seenResolved := make(map[string]int, len(refs))
	for i, ref := range refs {
		loc := fmt.Sprintf("%s[%d]", locPrefix, i)
		cid, ambiguous, refLabel := matchCollectionRef(ref, books, contentFound, ext)
		if ambiguous {
			return nil, 0, nil, &AdminCollectionBatchError{
				Location: loc,
				Code:     "ambiguous",
				Detail:   fmt.Sprintf("reference %s matches multiple catalog items in this collection's libraries", refLabel),
			}
		}
		if cid == "" {
			unmatched++
			if len(sample) < AdminCollectionMaxUnmatchedSample {
				sample = append(sample, AdminCollectionUnmatchedItem{Index: i, Reason: "not_found", Ref: refLabel})
			}
			continue
		}
		if added[cid] {
			return nil, 0, nil, &AdminCollectionBatchError{
				Location: loc,
				Code:     adminCollectionBatchCodeConflict,
				Detail:   "cannot both add and remove the same catalog item in one request",
			}
		}
		if first, dup := seenResolved[cid]; dup {
			if named := strings.TrimSpace(ref.ContentID); named != "" && named != strings.TrimSpace(refs[first].ContentID) {
				continue // Another edition of the same book, or its old ID.
			}
			return nil, 0, nil, &AdminCollectionBatchError{
				Location: loc,
				Code:     "duplicate",
				Detail:   "resolves to the same catalog item as an earlier entry",
			}
		}
		seenResolved[cid] = i
		orderedIDs = append(orderedIDs, cid)
	}
	return orderedIDs, unmatched, sample, nil
}

func matchCollectionRef(ref AdminCollectionItemRef, books userstore.BookState, contentFound map[string]bool, ext overlays.ExternalRefMatches) (cid string, ambiguous bool, label string) {
	switch {
	case strings.TrimSpace(ref.ContentID) != "":
		k := strings.TrimSpace(ref.ContentID)
		if id := books.Of(k); contentFound == nil || contentFound[id] {
			return id, false, k
		}
		return "", false, k
	case strings.TrimSpace(ref.ImdbID) != "":
		k := strings.ToLower(strings.TrimSpace(ref.ImdbID))
		if ext.AmbiguousIMDb[k] {
			return "", true, "imdb:" + k
		}
		return ext.ByIMDb[k], false, "imdb:" + k
	case strings.TrimSpace(ref.TvdbID) != "":
		k := strings.TrimSpace(ref.TvdbID)
		if ext.AmbiguousTVDB[k] {
			return "", true, "tvdb:" + k
		}
		return ext.ByTVDB[k], false, "tvdb:" + k
	default:
		k := normalizeCollectionTMDBID(ref.TmdbID)
		mt := strings.ToLower(strings.TrimSpace(ref.MediaType))
		by, amb := ext.ByTMDBSeries, ext.AmbiguousTMDBSeries
		if mt == catalog.AdminCatalogTypeMovie {
			by, amb = ext.ByTMDBMovie, ext.AmbiguousTMDBMovie
		}
		if amb[k] {
			return "", true, "tmdb:" + mt + ":" + k
		}
		return by[k], false, "tmdb:" + mt + ":" + k
	}
}

// ReplaceAdminCollectionItems replaces the complete manual membership of an
// admin collection in requested order. Unmatched external references are
// tolerated and reported, except when a non-empty list matches nothing (to
// prevent accidental wipes) or any reference is ambiguous or resolves to a
// duplicate target.
func (h *LibraryCollectionHandler) ReplaceAdminCollectionItems(ctx context.Context, id string, refs []AdminCollectionItemRef) (AdminCollectionItemsSyncResult, error) {
	if len(refs) > AdminCollectionMaxReplaceItems {
		return AdminCollectionItemsSyncResult{}, &AdminCollectionBatchError{
			Location: "body.items",
			Code:     adminCollectionBatchCodeInvalid,
			Detail:   fmt.Sprintf("at most %d items per replace request", AdminCollectionMaxReplaceItems),
		}
	}
	var unmatched int
	var sample []AdminCollectionUnmatchedItem
	res, err := h.repo.ReplaceManualItems(ctx, id, adminCollectionExpectedRevision(ctx), func(lookup catalog.ManualItemLookup) ([]string, error) {
		// Resolve again on every serialization retry, including wildcard writes.
		books, err := lockRefBooks(ctx, lookup, refs...)
		if err != nil {
			return nil, err
		}
		var ids []string
		ids, unmatched, sample, err = resolveCollectionRefs(ctx, lookup, books, refs, "body.items", nil)
		if err == nil && len(refs) > 0 && len(ids) == 0 {
			return nil, noCollectionMatches()
		}
		return ids, err
	})
	if errors.Is(err, catalog.ErrLibraryCollectionItemNotFound) {
		return AdminCollectionItemsSyncResult{}, noCollectionMatches()
	}
	if err != nil {
		return AdminCollectionItemsSyncResult{}, err
	}
	if h.service != nil {
		h.service.MaybeGenerateCollage(ctx, id)
	}
	return AdminCollectionItemsSyncResult{
		Revision:        res.Revision,
		ItemCount:       res.ItemCount,
		Matched:         res.Matched,
		Unmatched:       unmatched + res.Dropped,
		Removed:         res.Removed,
		UnmatchedSample: sample,
	}, nil
}

func noCollectionMatches() error {
	return &AdminCollectionBatchError{
		Location: "body.items",
		Code:     adminCollectionBatchCodeInvalid,
		Detail:   "none of the requested items matched this collection's libraries; send an empty array to clear it",
	}
}

// PatchAdminCollectionItems incrementally adds and removes manual memberships
// on an admin collection in one transaction.
func (h *LibraryCollectionHandler) PatchAdminCollectionItems(ctx context.Context, id string, addRefs, removeRefs []AdminCollectionItemRef) (AdminCollectionItemsSyncResult, error) {
	total := len(addRefs) + len(removeRefs)
	if total == 0 || total > AdminCollectionMaxPatchItems {
		return AdminCollectionItemsSyncResult{}, &AdminCollectionBatchError{
			Location: "body",
			Code:     adminCollectionBatchCodeInvalid,
			Detail:   fmt.Sprintf("add and remove combined must contain between 1 and %d entries", AdminCollectionMaxPatchItems),
		}
	}
	var addUnmatched, removeUnmatched int
	var addSample, removeSample []AdminCollectionUnmatchedItem
	res, err := h.repo.PatchManualItems(ctx, id, func(lookup catalog.ManualItemLookup) (addIDs, removeIDs []string, err error) {
		books, err := lockRefBooks(ctx, lookup, slices.Concat(addRefs, removeRefs)...)
		if err != nil {
			return nil, nil, err
		}
		addIDs, addUnmatched, addSample, err = resolveCollectionRefs(ctx, lookup, books, addRefs, "body.add", nil)
		if err != nil {
			return nil, nil, err
		}
		addSet := make(map[string]bool, len(addIDs))
		for _, cid := range addIDs {
			addSet[cid] = true
		}
		removeIDs, removeUnmatched, removeSample, err = resolveCollectionRefs(ctx, lookup, books, removeRefs, "body.remove", addSet)
		return addIDs, removeIDs, err
	})
	if err != nil {
		return AdminCollectionItemsSyncResult{}, err
	}
	if h.service != nil && (res.Added > 0 || res.Removed > 0) {
		h.service.MaybeGenerateCollage(ctx, id)
	}
	sample := append([]AdminCollectionUnmatchedItem{}, addSample...)
	for _, u := range removeSample {
		if len(sample) >= AdminCollectionMaxUnmatchedSample {
			break
		}
		sample = append(sample, u)
	}
	return AdminCollectionItemsSyncResult{
		ItemCount:       res.ItemCount,
		Matched:         res.Matched,
		Unmatched:       addUnmatched + removeUnmatched + res.Dropped,
		Removed:         res.Removed,
		UnmatchedSample: sample,
	}, nil
}
