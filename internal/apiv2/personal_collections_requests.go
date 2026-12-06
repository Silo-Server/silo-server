package apiv2

import "github.com/Silo-Server/silo-server/internal/api/handlers"

// The lowering of personal collection request bodies onto the service
// requests, shared by the profile's own operations and the administrator's
// operations on another account's profile.

// personalCollectionCreateRequest lowers a createCollection body onto the
// service request; raw is the body as sent, for its explicit nulls.
func personalCollectionCreateRequest(b PersonalCollectionCreate, raw []byte) (handlers.PersonalCollectionCreateRequest, *Problem) {
	if p := rejectNonNullableNulls(raw, nil); p != nil {
		return handlers.PersonalCollectionCreateRequest{}, p
	}
	req := handlers.PersonalCollectionCreateRequest{
		Name:                   b.Name,
		QueryDefinition:        b.QueryDefinition,
		SortConfig:             b.SortConfig,
		DisplayQueryDefinition: b.DisplayQueryDefinition,
	}
	if b.Description != nil {
		req.Description = *b.Description
	}
	if b.CollectionType != nil {
		req.CollectionType = *b.CollectionType
	}
	if b.IsShared != nil {
		req.IsShared = *b.IsShared
	}
	if b.IncludeInServerCollections != nil {
		req.IncludeInServerCollections = *b.IncludeInServerCollections
	}
	if b.PosterSourceURL != nil {
		req.PosterSourceURL = *b.PosterSourceURL
	}
	return req, nil
}

// tmdbImportRequest lowers an importTMDBCollection body onto the service
// request.
func tmdbImportRequest(b TMDBCollectionImport) (handlers.UserImportTMDBRequest, *Problem) {
	shared, p := importSharedFields(b.CollectionImportBase)
	if p != nil {
		return handlers.UserImportTMDBRequest{}, p
	}
	req := handlers.UserImportTMDBRequest{UserImportSharedFields: shared, Preset: b.Preset}
	if b.MediaType != nil {
		req.MediaType = *b.MediaType
	}
	if b.TimeWindow != nil {
		req.TimeWindow = *b.TimeWindow
	}
	return req, nil
}
