package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ResolveItemMetadataRefresh works out what an item metadata refresh of
// contentID in mode would scan and refresh, without queueing it. A caller
// that stores something before queueing resolves first, so a refresh that
// cannot run fails before anything is stored. A reset of one season or
// episode of a series with its own episode order answers
// metadata.ErrResetReorderedChild.
func (h *AdminHandler) ResolveItemMetadataRefresh(ctx context.Context, contentID string, libraryID int, mode adminjob.ItemRefreshMode) (*adminjob.ItemRefreshRequest, error) {
	if h == nil || h.JobRepo == nil || h.ItemRefreshResolver == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Item refresh jobs are not configured")
	}
	if contentID == "" {
		return nil, apiError(http.StatusBadRequest, "bad_request", "Item ID is required")
	}
	if mode == "" {
		mode = adminjob.ItemRefreshModeQuick
	}
	switch mode {
	case adminjob.ItemRefreshModeQuick, adminjob.ItemRefreshModeComplete, adminjob.ItemRefreshModeReset:
	default:
		return nil, apiError(http.StatusBadRequest, "bad_request", "Invalid refresh mode")
	}
	payload, err := h.ItemRefreshResolver.ResolveScope(ctx, contentID, libraryID, mode)
	if err != nil {
		if scopeErr, ok := errors.AsType[*adminjob.ScopeResolutionError](err); ok {
			code := "bad_request"
			if scopeErr.StatusCode == http.StatusNotFound {
				code = "not_found"
			} else if scopeErr.StatusCode >= http.StatusConflict {
				code = "conflict"
			}
			return nil, apiError(scopeErr.StatusCode, code, scopeErr.Message)
		}
		if errors.Is(err, metadata.ErrResetReorderedChild) {
			return nil, err
		}
		slog.ErrorContext(ctx, "admin: resolve item refresh scope failed", "component", "api", "content_id", contentID, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve item refresh scope")
	}
	return payload, nil
}

// QueueItemMetadataRefresh queues the refresh ResolveItemMetadataRefresh
// resolved, as userID.
func (h *AdminHandler) QueueItemMetadataRefresh(ctx context.Context, payload *adminjob.ItemRefreshRequest, userID int) (*models.AdminJob, error) {
	if h == nil || h.JobRepo == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Item refresh jobs are not configured")
	}
	contentID := payload.RequestedContentID

	// The job runs later, possibly on another node, so the curator's scope
	// travels in its payload rather than on this request's context.
	if scope, ok := access.MetadataCurationScopeFrom(ctx); ok {
		payload.CurationScope = &scope
	}

	job, err := h.JobRepo.Create(ctx, adminjob.CreateJobInput{
		JobType:         adminjob.JobTypeItemRefresh,
		CreatedByUserID: userID,
		RequestPayload:  payload,
		Message:         "Queued item metadata refresh",
	})
	if err != nil {
		slog.ErrorContext(ctx, "admin: create item refresh job failed", "component", "api", "content_id", contentID, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to queue item metadata refresh")
	}
	if h.RealtimeHub != nil {
		publishEventJob(ctx, h.RealtimeHub.EventsHub(), "job.created", job)
	}

	return job, nil
}

// UpdateCatalogItemMetadata applies req's set fields and NULLs the fields
// named in cleared (see catalog.ClearableMetadataFields).
func (h *AdminHandler) UpdateCatalogItemMetadata(ctx context.Context, contentID string, req UpdateItemMetadataRequest, cleared []string) (*catalog.ItemDetail, error) {
	if h == nil || h.DetailSvc == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog metadata is not configured")
	}
	if contentID == "" {
		return nil, apiError(http.StatusBadRequest, "bad_request", "Item ID is required")
	}
	if req.AirTimezone != nil {
		trimmed := strings.TrimSpace(*req.AirTimezone)
		req.AirTimezone = new(trimmed)
		if !catalog.ValidateAirTimezone(trimmed) {
			return nil, apiError(http.StatusBadRequest, "bad_request", "air_timezone must be a valid IANA timezone")
		}
	}

	if req.CustomTags != nil {
		tags, apiErr := normalizeTagsField("custom_tags", *req.CustomTags)
		if apiErr != nil {
			return nil, apiErr
		}
		req.CustomTags = &tags
	}

	upd := catalog.MetadataUpdate{
		Title: req.Title, SortTitle: req.SortTitle, OriginalTitle: req.OriginalTitle,
		Overview: req.Overview, Tagline: req.Tagline, ContentRating: req.ContentRating,
		Year: req.Year, Runtime: req.Runtime,
		Genres: req.Genres, Studios: req.Studios, Networks: req.Networks, Countries: req.Countries,
		ReleaseDate: req.ReleaseDate, FirstAirDate: req.FirstAirDate, LastAirDate: req.LastAirDate,
		AirTime: req.AirTime, AirTimezone: req.AirTimezone,
		AirDate: req.AirDate, Status: req.Status,
		RatingIMDB: req.RatingIMDB, RatingTMDB: req.RatingTMDB,
		RatingRTCritic: req.RatingRTCritic, RatingRTAudience: req.RatingRTAudience,
		ImdbID: req.ImdbID, TmdbID: req.TmdbID, TvdbID: req.TvdbID,
		SeasonNumber: req.SeasonNumber, EpisodeNumber: req.EpisodeNumber,
		LockedFields: req.LockedFields, LockFields: req.LockFields, UnlockFields: req.UnlockFields,
		CustomTags: req.CustomTags,
		Clear:      cleared,
	}

	// Try media_items first, then seasons, then episodes.
	if err := h.DetailSvc.UpdateMediaItemMetadata(ctx, contentID, &upd); err != nil {
		if errors.Is(err, access.ErrMetadataCurationScope) {
			return nil, metadataCurationForbidden()
		}
		if errors.Is(err, catalog.ErrCustomTagsUnsupported) {
			return nil, customTagsUnsupported()
		}
		if !errors.Is(err, catalog.ErrItemNotFound) {
			slog.ErrorContext(ctx, "admin: update item metadata failed", "component", "api", "content_id", contentID, "error", err)
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to update metadata")
		}
		if err := h.DetailSvc.UpdateSeasonMetadata(ctx, contentID, &upd); err != nil {
			if !errors.Is(err, catalog.ErrSeasonNotFound) {
				slog.ErrorContext(ctx, "admin: update season metadata failed", "component", "api", "content_id", contentID, "error", err)
				return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to update metadata")
			}
			if err := h.DetailSvc.UpdateEpisodeMetadata(ctx, contentID, &upd); err != nil {
				if errors.Is(err, catalog.ErrEpisodeNotFound) {
					return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
				}
				slog.ErrorContext(ctx, "admin: update episode metadata failed", "component", "api", "content_id", contentID, "error", err)
				return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to update metadata")
			}
		}
	}

	h.publishItemEdit(ctx, contentID)

	detail, err := h.DetailSvc.GetItemDetail(ctx, contentID, catalog.AccessFilter{})
	if err != nil {
		slog.ErrorContext(ctx, "admin: fetch updated detail failed", "component", "api", "content_id", contentID, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Updated but failed to fetch result")
	}
	if err := h.DetailSvc.AttachCustomTags(ctx, detail); err != nil {
		slog.ErrorContext(ctx, "admin: fetch updated custom tags failed", "component", "api", "content_id", contentID, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Updated but failed to fetch result")
	}
	return detail, nil
}

// publishItemEdit announces an admin's edit of an item's metadata, so caches and
// clients read it again.
func (h *AdminHandler) publishItemEdit(ctx context.Context, contentID string) {
	if h.EventBus != nil {
		if err := h.EventBus.Publish(ctx, cache.ChannelAdmin, cache.Event{Type: cache.EventItemUpdated, Payload: contentID}); err != nil {
			slog.WarnContext(ctx, "admin: failed to publish item update", "component", "api", "content_id", contentID, "error", err)
		}
	}
	changed := []string{contentID}
	if h.pool != nil {
		changed = withBooks(ctx, catalog.NewItemRepository(h.pool), contentID)
	}
	publishCatalogItemChanged(ctx, h.EventBus, changed...)
	if h.RealtimeHub != nil {
		for _, id := range changed {
			publishEventMetadataUpdate(ctx, h.RealtimeHub.EventsHub(), 0, id)
		}
	}
}

func customTagsUnsupported() error {
	return fieldError("custom_tags", "Only movies and series have custom tags")
}
