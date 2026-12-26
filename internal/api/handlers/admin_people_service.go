package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database/pgfault"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

// RefreshAdminPerson waits for the existing provider refresh and returns its result.
func (h *PeopleHandler) RefreshAdminPerson(ctx context.Context, id int64) (PersonView, error) {
	if h == nil || h.refresher == nil {
		return PersonView{}, apiError(http.StatusServiceUnavailable, "unavailable", "Person refresh is not configured")
	}
	requestCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	person, err := h.refresher.RefreshPerson(ctx, id)
	if err != nil {
		switch {
		case errors.Is(err, metadata.ErrPersonNotFound):
			return PersonView{}, apiError(http.StatusNotFound, "not_found", "person not found")
		case errors.Is(err, metadata.ErrPersonMetadataNotFound):
			return PersonView{}, apiError(http.StatusBadGateway, "provider_error", "No person metadata found")
		default:
			slog.WarnContext(ctx, "people: admin refresh failed", "component", "api", "id", id, "error", err)
			return PersonView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to refresh person")
		}
	}
	return h.toResponse(requestCtx, *person), nil
}

// UpdateAdminPerson preserves the legacy partial-update semantics: nil means no
// change, empty strings clear values, and dates are parsed before persistence.
func (h *PeopleHandler) UpdateAdminPerson(ctx context.Context, id int64, req UpdatePersonRequest) (PersonView, error) {
	if h == nil || h.personRepo == nil {
		return PersonView{}, apiError(http.StatusServiceUnavailable, "unavailable", "People are not configured")
	}
	person, err := h.personRepo.Get(ctx, id)
	if err == nil && person == nil {
		err = pgx.ErrNoRows
	}
	if err != nil {
		return PersonView{}, personStoreError(ctx, id, err)
	}
	// Work on a value copy; a rejected date must not mutate a repository-owned object.
	updated := *person
	if req.Name != nil {
		updated.Name = *req.Name
		updated.SortName = *req.Name
	}
	if req.Bio != nil {
		updated.Bio = *req.Bio
	}
	if req.BirthDate != nil {
		parsed, err := parseOptionalPersonDate(*req.BirthDate)
		if err != nil {
			return PersonView{}, fieldError("birth_date", "Invalid birth_date")
		}
		updated.BirthDate = parsed
	}
	if req.DeathDate != nil {
		parsed, err := parseOptionalPersonDate(*req.DeathDate)
		if err != nil {
			return PersonView{}, fieldError("death_date", "Invalid death_date")
		}
		updated.DeathDate = parsed
	}
	if req.Birthplace != nil {
		updated.Birthplace = *req.Birthplace
	}
	if req.Homepage != nil {
		updated.Homepage = *req.Homepage
	}
	if req.TmdbID != nil {
		updated.TmdbID = strings.TrimSpace(*req.TmdbID)
	}
	if req.ImdbID != nil {
		updated.ImdbID = strings.TrimSpace(*req.ImdbID)
	}
	if req.TvdbID != nil {
		updated.TvdbID = strings.TrimSpace(*req.TvdbID)
	}
	saved, err := h.personRepo.Update(ctx, updated)
	if err != nil {
		return PersonView{}, personStoreError(ctx, id, err)
	}
	return h.toResponse(ctx, *saved), nil
}

// personStoreError maps a person store failure of an admin edit. A canceled
// request is returned as it is, so it is recorded as abandoned and not logged
// as a server fault.
func personStoreError(ctx context.Context, id int64, err error) error {
	var held *catalog.PersonExternalIDConflictError
	switch {
	case errors.As(err, &held):
		return apiError(http.StatusConflict, "conflict", held.Error())
	case errors.Is(err, pgx.ErrNoRows):
		return apiError(http.StatusNotFound, "not_found", "person not found")
	case errors.Is(err, context.Canceled):
		return err
	}
	slog.ErrorContext(ctx, "people: admin update failed", "component", "api", "id", id, "error", err)
	if pgfault.Transient(err) {
		unavailable := apiError(http.StatusServiceUnavailable, "unavailable", "People are temporarily unavailable")
		unavailable.RetryAfter = 5
		return unavailable
	}
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to update person")
}
