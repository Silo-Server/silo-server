package apiv2

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	adminCollectionGroupField = "group_id"
	adminCollectionNull       = "null"
	adminCollectionSyncError  = "error"
	adminCollectionSyncFailed = "failed"
)

type AdminCollection struct {
	ID                ID              `json:"id"`
	LibraryID         ID              `json:"library_id"`
	LibraryIDs        []ID            `json:"library_ids" maxItems:"1000"`
	Slug              string          `json:"slug"`
	Title             string          `json:"title"`
	Description       string          `json:"description"`
	CollectionType    string          `json:"collection_type"`
	Visibility        string          `json:"visibility"`
	SortOrder         int             `json:"sort_order"`
	GroupID           *ID             `json:"group_id" nullable:"true"`
	Featured          bool            `json:"featured"`
	HideWatched       bool            `json:"hide_watched" required:"false" doc:"Each viewer sees the collection without the titles its profile has watched: on the collection's page, in its Home and library rows, and in its counts. Members and posters stay the same for everyone; a capped smart collection picks its members first, so it can show fewer titles than its limit. A series counts as watched once every episode is. Jellyfin clients see every member. Servers that predate it omit this; read an absent value as false" example:"false"`
	PosterURL         string          `json:"poster_url" format:"uri-reference"`
	BackdropURL       string          `json:"backdrop_url" format:"uri-reference"`
	PosterThumbhash   string          `json:"poster_thumbhash,omitempty"`
	PosterIsCollage   bool            `json:"poster_is_collage" doc:"poster_url is the acting profile's collage of the collection's first members it can access, composed by the server because the collection has no uploaded or template poster. False for an uploaded or template poster and whenever poster_url is empty, including before the collage is built and on reads that carry no poster_url" example:"false"`
	BackdropThumbhash string          `json:"backdrop_thumbhash,omitempty"`
	SourceURL         string          `json:"source_url" doc:"Where an imported collection came from (a list URL or a tmdb:// source); empty when not imported; not validated as a URI"`
	QueryDefinition   json.RawMessage `json:"query_definition"`
	SortConfig        json.RawMessage `json:"sort_config"`
	SourceConfig      json.RawMessage `json:"source_config"`
	ManagementMode    string          `json:"management_mode"`
	ManagementSource  string          `json:"management_source"`
	ManagementKey     string          `json:"management_key"`
	LastSyncStatus    string          `json:"last_sync_status"`
	LastSyncMessage   string          `json:"last_sync_message"`
	LastSyncReason    string          `json:"last_sync_reason,omitempty" enum:"mdblist_api_key_required" doc:"Why the last sync read nothing, for clients to say in their own words; absent when it gives none. mdblist_api_key_required: the list may sync only with an MDBList API key the server lacks. MDBList's public feed refused it (a private list) or listed nothing (a list of episodes or seasons, or a list that is simply empty)"`
	LastSyncAt        *Instant        `json:"last_sync_at,omitempty" nullable:"false"`
	SyncSchedule      string          `json:"sync_schedule,omitempty"`
	NextSyncAt        *Instant        `json:"next_sync_at,omitempty" nullable:"false"`
	ItemCount         int             `json:"item_count"`
	HomeRowCount      *int            `json:"home_row_count,omitempty" nullable:"false" minimum:"0" doc:"Turned-on rows on the administrator Home page that show this collection; turned-off rows are not counted. Set on listAdminCollections items only. Rows profiles added themselves are not counted."`
	RowCount          *int            `json:"row_count,omitempty" nullable:"false" minimum:"0" doc:"Rows on the administrator Home and library pages that show this collection, turned-off rows included. Set on listAdminCollections items only. Rows profiles added themselves are not counted."`
	CreatedAt         Instant         `json:"created_at"`
	UpdatedAt         Instant         `json:"updated_at"`
}

type AdminCollectionCreate struct {
	LibraryID        ID              `json:"library_id,omitempty"`
	LibraryIDs       []ID            `json:"library_ids,omitempty" maxItems:"1000"`
	Slug             string          `json:"slug,omitempty"`
	Title            string          `json:"title" minLength:"1"`
	Description      string          `json:"description,omitempty"`
	CollectionType   string          `json:"collection_type,omitempty"`
	Visibility       string          `json:"visibility,omitempty"`
	SortOrder        int             `json:"sort_order,omitempty"`
	GroupID          *ID             `json:"group_id,omitempty" nullable:"true"`
	Featured         bool            `json:"featured,omitempty"`
	HideWatched      bool            `json:"hide_watched,omitempty" doc:"Hide from each viewer the titles its profile has watched; see AdminCollection.hide_watched"`
	PosterURL        string          `json:"poster_url,omitempty" format:"uri-reference"`
	BackdropURL      string          `json:"backdrop_url,omitempty" format:"uri-reference"`
	SourceURL        string          `json:"source_url,omitempty" format:"uri-reference"`
	QueryDefinition  json.RawMessage `json:"query_definition,omitempty"`
	SortConfig       json.RawMessage `json:"sort_config,omitempty"`
	SourceConfig     json.RawMessage `json:"source_config,omitempty"`
	ManagementMode   string          `json:"management_mode,omitempty"`
	ManagementSource string          `json:"management_source,omitempty"`
	ManagementKey    string          `json:"management_key,omitempty"`
	SyncSchedule     string          `json:"sync_schedule,omitempty"`
}

type AdminCollectionUpdate struct {
	LibraryIDs       *[]ID           `json:"library_ids,omitempty" nullable:"false" maxItems:"1000"`
	Slug             *string         `json:"slug,omitempty" nullable:"false"`
	Title            *string         `json:"title,omitempty" minLength:"1" nullable:"false"`
	Description      *string         `json:"description,omitempty" nullable:"false"`
	CollectionType   *string         `json:"collection_type,omitempty" nullable:"false"`
	Visibility       *string         `json:"visibility,omitempty" nullable:"false"`
	SortOrder        *int            `json:"sort_order,omitempty" nullable:"false"`
	GroupID          *ID             `json:"group_id,omitempty" nullable:"true"`
	Featured         *bool           `json:"featured,omitempty" nullable:"false"`
	HideWatched      *bool           `json:"hide_watched,omitempty" nullable:"false" doc:"Hide from each viewer the titles its profile has watched; see AdminCollection.hide_watched"`
	PosterURL        *string         `json:"poster_url,omitempty" format:"uri-reference" nullable:"false"`
	BackdropURL      *string         `json:"backdrop_url,omitempty" format:"uri-reference" nullable:"false"`
	SourceURL        *string         `json:"source_url,omitempty" format:"uri-reference" nullable:"false"`
	QueryDefinition  json.RawMessage `json:"query_definition,omitempty"`
	SortConfig       json.RawMessage `json:"sort_config,omitempty"`
	SourceConfig     json.RawMessage `json:"source_config,omitempty"`
	ManagementMode   *string         `json:"management_mode,omitempty" nullable:"false"`
	ManagementSource *string         `json:"management_source,omitempty" nullable:"false"`
	ManagementKey    *string         `json:"management_key,omitempty" nullable:"false"`
	SyncSchedule     *string         `json:"sync_schedule,omitempty" nullable:"false"`
}

type AdminMDBListImport struct {
	SortConfig       json.RawMessage `json:"sort_config,omitempty"`
	LibraryID        ID              `json:"library_id,omitempty"`
	LibraryIDs       []ID            `json:"library_ids,omitempty" maxItems:"1000"`
	Title            string          `json:"title" minLength:"1"`
	Description      string          `json:"description,omitempty"`
	URL              string          `json:"url" format:"uri"`
	Limit            *int            `json:"limit,omitempty" nullable:"false"`
	Featured         bool            `json:"featured,omitempty"`
	SortOrder        int             `json:"sort_order,omitempty"`
	PosterURL        string          `json:"poster_url,omitempty" format:"uri-reference"`
	SyncSchedule     string          `json:"sync_schedule,omitempty"`
	ManagementMode   string          `json:"management_mode,omitempty"`
	ManagementSource string          `json:"management_source,omitempty"`
	ManagementKey    string          `json:"management_key,omitempty"`
}

type AdminTMDBImport struct {
	SortConfig       json.RawMessage `json:"sort_config,omitempty"`
	LibraryID        ID              `json:"library_id,omitempty"`
	LibraryIDs       []ID            `json:"library_ids,omitempty" maxItems:"1000"`
	Title            string          `json:"title" minLength:"1"`
	Description      string          `json:"description,omitempty"`
	Preset           string          `json:"preset,omitempty"`
	TimeWindow       string          `json:"time_window,omitempty"`
	MediaType        string          `json:"media_type,omitempty"`
	Limit            *int            `json:"limit,omitempty" nullable:"false"`
	Featured         bool            `json:"featured,omitempty"`
	SortOrder        int             `json:"sort_order,omitempty"`
	PosterURL        string          `json:"poster_url,omitempty" format:"uri-reference"`
	SyncSchedule     string          `json:"sync_schedule,omitempty"`
	ManagementMode   string          `json:"management_mode,omitempty"`
	ManagementSource string          `json:"management_source,omitempty"`
	ManagementKey    string          `json:"management_key,omitempty"`
}

type AdminTMDBListImport struct {
	SortConfig       json.RawMessage `json:"sort_config,omitempty"`
	LibraryID        ID              `json:"library_id,omitempty"`
	LibraryIDs       []ID            `json:"library_ids,omitempty" maxItems:"1000"`
	Title            string          `json:"title" minLength:"1"`
	Description      string          `json:"description,omitempty"`
	URL              string          `json:"url" format:"uri-reference" minLength:"1" doc:"A public TMDB list page (https://www.themoviedb.org/list/...) or its numeric ID" example:"https://www.themoviedb.org/list/310-my-movie-list"`
	Limit            *int            `json:"limit,omitempty" nullable:"false" minimum:"1"`
	Featured         bool            `json:"featured,omitempty"`
	SortOrder        int             `json:"sort_order,omitempty"`
	PosterURL        string          `json:"poster_url,omitempty" format:"uri-reference"`
	SyncSchedule     string          `json:"sync_schedule,omitempty"`
	ManagementMode   string          `json:"management_mode,omitempty"`
	ManagementSource string          `json:"management_source,omitempty"`
	ManagementKey    string          `json:"management_key,omitempty"`
}

type AdminTemplateApply struct {
	LibraryIDs     []ID                   `json:"library_ids" minItems:"1" maxItems:"1000"`
	DryRun         bool                   `json:"dry_run,omitempty"`
	DeleteExisting bool                   `json:"delete_existing,omitempty"`
	Featured       *AdminTemplateFeatured `json:"featured,omitempty" nullable:"false"`
}

type AdminTemplateFeatured struct {
	Home      *AdminTemplateFeaturedHome `json:"home,omitempty" nullable:"false"`
	Libraries map[ID]string              `json:"libraries,omitempty"`
}

type AdminTemplateFeaturedHome struct {
	LibraryID  ID     `json:"library_id"`
	TemplateID string `json:"template_id"`
}

// templateReasonCodes are the stable, client-facing reasons the template
// bundle apply flow assigns. Anything else is a raw service error, which v2
// replaces with a generic code rather than leaking storage or provider text.
var templateReasonCodes = func() map[string]struct{} {
	codes := map[string]struct{}{}
	for _, c := range strings.Fields(`would_create created created_sync_skipped_unconfigured sync_queued
		sync_queued_no_schedule would_delete deleted in_use_by_section shared_with_unselected_library
		ineligible_library already_exists already_exists_delete_failed library_not_selected
		template_not_found template_not_in_bundle collection_not_available section_repo_not_configured`) {
		codes[c] = struct{}{}
	}
	codes[""] = struct{}{}
	return codes
}()

func templateReason(raw string) string {
	if _, ok := templateReasonCodes[raw]; ok {
		return raw
	}
	return "operation_failed"
}

type AdminTemplateEntry struct {
	TemplateID    string `json:"template_id"`
	TemplateTitle string `json:"template_title"`
	LibraryID     ID     `json:"library_id"`
	LibraryName   string `json:"library_name"`
	CollectionID  ID     `json:"collection_id,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

type AdminTemplateCollectionEntry struct {
	LibraryID       ID     `json:"library_id"`
	LibraryName     string `json:"library_name"`
	CollectionID    ID     `json:"collection_id"`
	CollectionTitle string `json:"collection_title"`
	Reason          string `json:"reason,omitempty"`
}

type AdminTemplateFeaturedEntry struct {
	Surface       string `json:"surface"`
	LibraryID     ID     `json:"library_id,omitempty"`
	LibraryName   string `json:"library_name,omitempty"`
	TemplateID    string `json:"template_id"`
	TemplateTitle string `json:"template_title"`
	CollectionID  ID     `json:"collection_id,omitempty"`
	SectionID     ID     `json:"section_id,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

type AdminTemplateResult struct {
	BundleID       string                         `json:"bundle_id"`
	DryRun         bool                           `json:"dry_run"`
	DeleteExisting bool                           `json:"delete_existing"`
	Deleted        []AdminTemplateCollectionEntry `json:"deleted"`
	DeleteSkipped  []AdminTemplateCollectionEntry `json:"delete_skipped"`
	DeleteFailed   []AdminTemplateCollectionEntry `json:"delete_failed"`
	Created        []AdminTemplateEntry           `json:"created"`
	Skipped        []AdminTemplateEntry           `json:"skipped"`
	Failed         []AdminTemplateEntry           `json:"failed"`
	SyncQueued     []AdminTemplateEntry           `json:"sync_queued"`
	Featured       []AdminTemplateFeaturedEntry   `json:"featured"`
	FeaturedFailed []AdminTemplateFeaturedEntry   `json:"featured_failed"`
}

func (v AdminCollectionCreate) command() (handlers.AdminCollectionCreate, *Problem) {
	var c handlers.AdminCollectionCreate
	if v.LibraryID != "" {
		ids, p := intsOfIDs([]ID{v.LibraryID}, "library_id")
		if p != nil {
			return c, p
		}
		c.LibraryID = ids[0]
	}
	ids, p := intsOfIDs(v.LibraryIDs, "library_ids")
	if p != nil {
		return c, p
	}
	c.LibraryIDs, c.Slug, c.Title, c.Description = ids, v.Slug, v.Title, v.Description
	c.CollectionType, c.Visibility, c.SortOrder = v.CollectionType, v.Visibility, v.SortOrder
	c.Featured, c.PosterURL, c.BackdropURL, c.SourceURL = v.Featured, v.PosterURL, v.BackdropURL, v.SourceURL
	c.HideWatched = v.HideWatched
	c.QueryDefinition, c.SortConfig, c.SourceConfig = v.QueryDefinition, v.SortConfig, v.SourceConfig
	c.ManagementMode, c.ManagementSource, c.ManagementKey, c.SyncSchedule = v.ManagementMode, v.ManagementSource, v.ManagementKey, v.SyncSchedule
	if v.GroupID != nil {
		value := string(*v.GroupID)
		c.GroupID = &value
	}
	return c, nil
}
func (v AdminCollectionUpdate) command(raw []byte) (handlers.AdminCollectionUpdate, *Problem) {
	var c handlers.AdminCollectionUpdate
	if p := rejectNonNullableNulls(raw, map[string]bool{adminCollectionGroupField: true}); p != nil {
		return c, p
	}
	if v.LibraryIDs != nil {
		ids, p := intsOfIDs(*v.LibraryIDs, "library_ids")
		if p != nil {
			return c, p
		}
		c.LibraryIDs = &ids
	}
	c.Slug, c.Title, c.Description, c.CollectionType = v.Slug, v.Title, v.Description, v.CollectionType
	c.Visibility, c.SortOrder, c.Featured, c.HideWatched = v.Visibility, v.SortOrder, v.Featured, v.HideWatched
	c.PosterURL, c.BackdropURL, c.SourceURL = v.PosterURL, v.BackdropURL, v.SourceURL
	c.QueryDefinition, c.SortConfig, c.SourceConfig = v.QueryDefinition, v.SortConfig, v.SourceConfig
	c.ManagementMode, c.ManagementSource, c.ManagementKey, c.SyncSchedule = v.ManagementMode, v.ManagementSource, v.ManagementKey, v.SyncSchedule
	if v.GroupID != nil {
		value := string(*v.GroupID)
		c.GroupID.SetValue(&value, true)
	}
	var original map[string]json.RawMessage
	if err := json.Unmarshal(raw, &original); err != nil {
		return c, NewProblem(TypeValidationFailed, "Invalid collection definition.")
	}
	if value, ok := original[adminCollectionGroupField]; ok && strings.TrimSpace(string(value)) == adminCollectionNull {
		c.GroupID.SetValue(nil, true)
	}
	return c, nil
}
func (v AdminMDBListImport) command() (handlers.AdminCollectionImportMDBList, *Problem) {
	var c handlers.AdminCollectionImportMDBList
	ids, p := intsOfIDs(v.LibraryIDs, "library_ids")
	if p != nil {
		return c, p
	}
	var libraryID int
	if v.LibraryID != "" {
		lowered, p := intsOfIDs([]ID{v.LibraryID}, "library_id")
		if p != nil {
			return c, p
		}
		libraryID = lowered[0]
	}
	c.LibraryID, c.LibraryIDs, c.Title, c.Description, c.URL = libraryID, ids, v.Title, v.Description, v.URL
	c.SortConfig, c.Limit, c.Featured, c.SortOrder, c.PosterURL, c.SyncSchedule = v.SortConfig, v.Limit, v.Featured, v.SortOrder, v.PosterURL, v.SyncSchedule
	c.ManagementMode, c.ManagementSource, c.ManagementKey = v.ManagementMode, v.ManagementSource, v.ManagementKey
	return c, nil
}
func (v AdminTMDBImport) command() (handlers.AdminCollectionImportTMDB, *Problem) {
	var c handlers.AdminCollectionImportTMDB
	ids, p := intsOfIDs(v.LibraryIDs, "library_ids")
	if p != nil {
		return c, p
	}
	var libraryID int
	if v.LibraryID != "" {
		lowered, p := intsOfIDs([]ID{v.LibraryID}, "library_id")
		if p != nil {
			return c, p
		}
		libraryID = lowered[0]
	}
	c.LibraryID, c.LibraryIDs, c.Title, c.Description = libraryID, ids, v.Title, v.Description
	c.Preset, c.TimeWindow, c.MediaType, c.Limit = v.Preset, v.TimeWindow, v.MediaType, v.Limit
	c.SortConfig, c.Featured, c.SortOrder, c.PosterURL, c.SyncSchedule = v.SortConfig, v.Featured, v.SortOrder, v.PosterURL, v.SyncSchedule
	c.ManagementMode, c.ManagementSource, c.ManagementKey = v.ManagementMode, v.ManagementSource, v.ManagementKey
	return c, nil
}
func (v AdminTMDBListImport) command() (handlers.AdminCollectionImportTMDBList, *Problem) {
	var c handlers.AdminCollectionImportTMDBList
	ids, p := intsOfIDs(v.LibraryIDs, "library_ids")
	if p != nil {
		return c, p
	}
	var libraryID int
	if v.LibraryID != "" {
		lowered, p := intsOfIDs([]ID{v.LibraryID}, "library_id")
		if p != nil {
			return c, p
		}
		libraryID = lowered[0]
	}
	c.LibraryID, c.LibraryIDs, c.Title, c.Description, c.URL = libraryID, ids, v.Title, v.Description, v.URL
	c.SortConfig, c.Limit, c.Featured, c.SortOrder, c.PosterURL, c.SyncSchedule = v.SortConfig, v.Limit, v.Featured, v.SortOrder, v.PosterURL, v.SyncSchedule
	c.ManagementMode, c.ManagementSource, c.ManagementKey = v.ManagementMode, v.ManagementSource, v.ManagementKey
	return c, nil
}
func (v AdminTemplateApply) command() (handlers.AdminCollectionTemplateApply, *Problem) {
	var c handlers.AdminCollectionTemplateApply
	ids, p := intsOfIDs(v.LibraryIDs, "library_ids")
	if p != nil {
		return c, p
	}
	if len(ids) == 0 {
		return c, NewProblem(TypeValidationFailed, "At least one library is required.")
	}
	// Featured library map keys remain strings on the wire; the service uses integer keys.
	type featuredHome struct {
		LibraryID  int    `json:"library_id"`
		TemplateID string `json:"template_id"`
	}
	type featured struct {
		Home      *featuredHome  `json:"home,omitempty" nullable:"false"`
		Libraries map[int]string `json:"libraries,omitempty"`
	}
	var lowered *featured
	if v.Featured != nil {
		lowered = &featured{Libraries: map[int]string{}}
		if v.Featured.Home != nil {
			values, p := intsOfIDs([]ID{v.Featured.Home.LibraryID}, "featured.home.library_id")
			if p != nil {
				return c, p
			}
			lowered.Home = &featuredHome{LibraryID: values[0], TemplateID: v.Featured.Home.TemplateID}
		}
		for id, template := range v.Featured.Libraries {
			values, p := intsOfIDs([]ID{id}, "featured.libraries")
			if p != nil {
				return c, p
			}
			lowered.Libraries[values[0]] = template
		}
	}
	data, err := json.Marshal(struct {
		LibraryIDs     []int     `json:"library_ids" maxItems:"1000"`
		DryRun         bool      `json:"dry_run"`
		DeleteExisting bool      `json:"delete_existing"`
		Featured       *featured `json:"featured,omitempty" nullable:"false"`
	}{ids, v.DryRun, v.DeleteExisting, lowered})
	if err != nil {
		return c, NewProblem(TypeValidationFailed, "Invalid template application.")
	}
	if err = json.Unmarshal(data, &c); err != nil {
		return c, NewProblem(TypeValidationFailed, "Invalid template application.")
	}
	return c, nil
}

type AdminCollectionSyncRun struct {
	ID             ID       `json:"id"`
	CollectionID   ID       `json:"collection_id"`
	Status         string   `json:"status"`
	Message        string   `json:"message"`
	Reason         string   `json:"reason,omitempty" enum:"mdblist_api_key_required" doc:"Why the sync read nothing, as last_sync_reason on the collection; absent when it gives none"`
	ItemsAdded     int      `json:"items_added"`
	ItemsRemoved   int      `json:"items_removed"`
	ItemsMatched   int      `json:"items_matched"`
	ItemsUnmatched int      `json:"items_unmatched"`
	StartedAt      *Instant `json:"started_at,omitempty" nullable:"false"`
	CompletedAt    *Instant `json:"completed_at,omitempty" nullable:"false"`
	CreatedAt      Instant  `json:"created_at"`
}
type AdminCollectionImportResult struct {
	Collection AdminCollection         `json:"collection"`
	SyncRun    *AdminCollectionSyncRun `json:"sync_run,omitempty" nullable:"false"`
}

func adminSyncInstant(t *time.Time) *Instant {
	if t == nil || t.IsZero() {
		return nil
	}
	return new(NewInstant(*t))
}
func adminCollectionSyncRunOf(v *models.LibraryCollectionSyncRun) *AdminCollectionSyncRun {
	if v == nil {
		return nil
	}
	message := ""
	if v.Status == adminCollectionSyncFailed || v.Status == adminCollectionSyncError {
		message = "Collection sync failed."
	}
	return &AdminCollectionSyncRun{ID: ID(v.ID), CollectionID: ID(v.CollectionID), Status: v.Status, Message: message, Reason: catalogsvc.SyncMessageReason(v.Message), ItemsAdded: v.ItemsAdded, ItemsRemoved: v.ItemsRemoved, ItemsMatched: v.ItemsMatched, ItemsUnmatched: v.ItemsUnmatched, StartedAt: adminSyncInstant(v.StartedAt), CompletedAt: adminSyncInstant(v.CompletedAt), CreatedAt: NewInstant(v.CreatedAt)}
}
func adminCollectionImportResultOf(v handlers.AdminCollectionImportResult) AdminCollectionImportResult {
	return AdminCollectionImportResult{Collection: adminCollectionOf(v.Collection), SyncRun: adminCollectionSyncRunOf(v.SyncRun)}
}

func adminCollectionOf(v handlers.AdminCollection) AdminCollection {
	out := AdminCollection{
		ID:                ID(v.ID),
		LibraryID:         IDFromInt(int64(v.LibraryID)),
		LibraryIDs:        idsOfInts(v.LibraryIDs),
		Slug:              v.Slug,
		Title:             v.Title,
		Description:       v.Description,
		CollectionType:    v.CollectionType,
		Visibility:        v.Visibility,
		SortOrder:         v.SortOrder,
		Featured:          v.Featured,
		HideWatched:       v.HideWatched,
		PosterURL:         v.PosterURL,
		BackdropURL:       v.BackdropURL,
		PosterThumbhash:   v.PosterThumbhash,
		PosterIsCollage:   v.PosterIsCollage && v.PosterURL != "",
		BackdropThumbhash: v.BackdropThumbhash,
		SourceURL:         v.SourceURL,
		QueryDefinition:   v.QueryDefinition,
		SortConfig:        v.SortConfig,
		SourceConfig:      v.SourceConfig,
		ManagementMode:    v.ManagementMode,
		ManagementSource:  v.ManagementSource,
		ManagementKey:     v.ManagementKey,
		LastSyncStatus:    v.LastSyncStatus,
		LastSyncMessage:   "",
		LastSyncReason:    catalogsvc.SyncMessageReason(v.LastSyncMessage),
		LastSyncAt:        instantOfStamp(v.LastSyncAt),
		SyncSchedule:      v.SyncSchedule,
		NextSyncAt:        instantOfStamp(v.NextSyncAt),
		ItemCount:         v.ItemCount,
	}
	if v.GroupID != nil {
		out.GroupID = new(ID(*v.GroupID))
	}
	if t := instantOfStamp(v.CreatedAt); t != nil {
		out.CreatedAt = *t
	}
	if t := instantOfStamp(v.UpdatedAt); t != nil {
		out.UpdatedAt = *t
	}
	if v.LastSyncStatus == adminCollectionSyncFailed || v.LastSyncStatus == adminCollectionSyncError {
		out.LastSyncMessage = "Collection sync failed."
	}
	return out
}

func adminTemplateResultOf(v handlers.AdminCollectionTemplateResult) AdminTemplateResult {
	out := AdminTemplateResult{BundleID: v.BundleID, DryRun: v.DryRun, DeleteExisting: v.DeleteExisting}
	out.Deleted = make([]AdminTemplateCollectionEntry, 0, len(v.Deleted))
	for _, e := range v.Deleted {
		out.Deleted = append(out.Deleted, AdminTemplateCollectionEntry{LibraryID: IDFromInt(int64(e.LibraryID)), LibraryName: e.LibraryName, CollectionID: ID(e.CollectionID), CollectionTitle: e.CollectionTitle, Reason: templateReason(e.Reason)})
	}
	out.DeleteSkipped = make([]AdminTemplateCollectionEntry, 0, len(v.DeleteSkipped))
	for _, e := range v.DeleteSkipped {
		out.DeleteSkipped = append(out.DeleteSkipped, AdminTemplateCollectionEntry{LibraryID: IDFromInt(int64(e.LibraryID)), LibraryName: e.LibraryName, CollectionID: ID(e.CollectionID), CollectionTitle: e.CollectionTitle, Reason: templateReason(e.Reason)})
	}
	out.DeleteFailed = make([]AdminTemplateCollectionEntry, 0, len(v.DeleteFailed))
	for _, e := range v.DeleteFailed {
		out.DeleteFailed = append(out.DeleteFailed, AdminTemplateCollectionEntry{LibraryID: IDFromInt(int64(e.LibraryID)), LibraryName: e.LibraryName, CollectionID: ID(e.CollectionID), CollectionTitle: e.CollectionTitle, Reason: templateReason(e.Reason)})
	}
	out.Created = make([]AdminTemplateEntry, 0, len(v.Created))
	for _, e := range v.Created {
		out.Created = append(out.Created, AdminTemplateEntry{TemplateID: e.TemplateID, TemplateTitle: e.TemplateTitle, LibraryID: IDFromInt(int64(e.LibraryID)), LibraryName: e.LibraryName, CollectionID: ID(e.CollectionID), Reason: templateReason(e.Reason)})
	}
	out.Skipped = make([]AdminTemplateEntry, 0, len(v.Skipped))
	for _, e := range v.Skipped {
		out.Skipped = append(out.Skipped, AdminTemplateEntry{TemplateID: e.TemplateID, TemplateTitle: e.TemplateTitle, LibraryID: IDFromInt(int64(e.LibraryID)), LibraryName: e.LibraryName, CollectionID: ID(e.CollectionID), Reason: templateReason(e.Reason)})
	}
	out.Failed = make([]AdminTemplateEntry, 0, len(v.Failed))
	for _, e := range v.Failed {
		out.Failed = append(out.Failed, AdminTemplateEntry{TemplateID: e.TemplateID, TemplateTitle: e.TemplateTitle, LibraryID: IDFromInt(int64(e.LibraryID)), LibraryName: e.LibraryName, CollectionID: ID(e.CollectionID), Reason: templateReason(e.Reason)})
	}
	out.SyncQueued = make([]AdminTemplateEntry, 0, len(v.SyncQueued))
	for _, e := range v.SyncQueued {
		out.SyncQueued = append(out.SyncQueued, AdminTemplateEntry{TemplateID: e.TemplateID, TemplateTitle: e.TemplateTitle, LibraryID: IDFromInt(int64(e.LibraryID)), LibraryName: e.LibraryName, CollectionID: ID(e.CollectionID), Reason: templateReason(e.Reason)})
	}
	out.Featured = make([]AdminTemplateFeaturedEntry, 0, len(v.Featured))
	for _, e := range v.Featured {
		out.Featured = append(out.Featured, AdminTemplateFeaturedEntry{Surface: e.Surface, LibraryID: adminOptionalLibraryID(e.LibraryID), LibraryName: e.LibraryName, TemplateID: e.TemplateID, TemplateTitle: e.TemplateTitle, CollectionID: ID(e.CollectionID), SectionID: ID(e.SectionID), Reason: templateReason(e.Reason)})
	}
	out.FeaturedFailed = make([]AdminTemplateFeaturedEntry, 0, len(v.FeaturedFailed))
	for _, e := range v.FeaturedFailed {
		out.FeaturedFailed = append(out.FeaturedFailed, AdminTemplateFeaturedEntry{Surface: e.Surface, LibraryID: adminOptionalLibraryID(e.LibraryID), LibraryName: e.LibraryName, TemplateID: e.TemplateID, TemplateTitle: e.TemplateTitle, CollectionID: ID(e.CollectionID), SectionID: ID(e.SectionID), Reason: templateReason(e.Reason)})
	}
	return out
}

func adminOptionalLibraryID(id int) ID {
	if id <= 0 {
		return ""
	}
	return IDFromInt(int64(id))
}
