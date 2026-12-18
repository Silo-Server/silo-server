package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/overlays"
)

const (
	adminOverlaysPath            = "/admin/overlays"
	adminOverlayItemsReplaceBody = 4 << 20 // 4 MiB for declarative full-replace syncs (Kometa)
	adminOverlayItemsPatchBody   = 1 << 20
	opListAdminOverlayItems      = "listAdminOverlayItems"
)

// CustomOverlayService is the backend seam (*overlays.CustomStore) powering
// custom card overlays and card-list enrichment.
type CustomOverlayService interface {
	List(ctx context.Context, managedBy string) ([]overlays.CustomOverlay, error)
	ListDefinitions(ctx context.Context) ([]overlays.CustomOverlay, error)
	GetBySlug(ctx context.Context, slug string) (overlays.CustomOverlay, error)
	Create(ctx context.Context, in overlays.CustomOverlayInput) (overlays.CustomOverlay, error)
	UpsertBySlug(ctx context.Context, slug string, in overlays.CustomOverlayInput, precond overlays.WritePrecondition) (overlays.CustomOverlay, bool, error)
	UpdateBySlug(ctx context.Context, slug string, precond overlays.WritePrecondition, build func(overlays.CustomOverlay) (overlays.CustomOverlayInput, error)) (overlays.CustomOverlay, error)
	DeleteBySlug(ctx context.Context, slug string, precond overlays.WritePrecondition) error
	RequestRefresh(ctx context.Context, slug string) (overlays.CustomOverlay, error)
	ListItemsPage(ctx context.Context, slug, afterContentID string, limit int) ([]overlays.CustomOverlayItem, bool, error)
	ReplaceItems(ctx context.Context, slug string, assignments []overlays.ItemAssignment) (overlays.ItemsSyncResult, error)
	PatchItems(ctx context.Context, slug string, upserts []overlays.ItemAssignment, removals []overlays.ItemRef) (overlays.ItemsSyncResult, error)
	ListBadgesForItems(ctx context.Context, contentIDs []string, access overlays.AccessScope) (map[string][]overlays.CardBadge, error)
}

// CustomOverlayDefinition is the safe, viewer-facing definition returned inside
// getOverlayConfig. It omits query_definition, collection_id, managed_by, counts,
// and diagnostics.
type CustomOverlayDefinition struct {
	ID              string            `json:"id" doc:"Stable overlay identifier (custom:<slug>)" example:"custom:imdb-top-250"`
	Slug            string            `json:"slug" doc:"Overlay slug" example:"imdb-top-250"`
	Name            string            `json:"name" doc:"Display name shown in card overlay settings" example:"IMDb Top 250"`
	Description     string            `json:"description,omitempty" doc:"Short description shown in settings"`
	Label           string            `json:"label,omitempty" doc:"Default badge label when no item value or rank applies" example:"Top 250"`
	Source          string            `json:"source" enum:"items,collection,rule,all" doc:"How items receive this overlay"`
	MediaScope      string            `json:"media_scope,omitempty" enum:"movie,series" doc:"Optional media type filter for client-side all/field overlays"`
	LabelMode       string            `json:"label_mode" enum:"static,rank,field" doc:"How the displayed badge text is chosen"`
	ValueField      string            `json:"value_field,omitempty" doc:"CatalogItem field read when label_mode is field"`
	DefaultEnabled  bool              `json:"default_enabled" doc:"Whether profiles show this overlay unless they override it"`
	DefaultPosition string            `json:"default_position" enum:"top-left,bottom-left,bottom-right,left-edge,right-edge" doc:"Default card position"`
	DefaultAccent   string            `json:"default_accent,omitempty" doc:"Default hex accent color (#RRGGBB)" example:"#f5c518"`
	Image           string            `json:"image,omitempty" doc:"Uploaded overlay image ref drawn beside the label"`
	ValueImages     map[string]string `json:"value_images,omitempty" doc:"Uploaded overlay image refs replacing the badge per value key"`
	SortOrder       int               `json:"sort_order" doc:"Display order among custom overlays"`
}

// AdminCustomOverlay is the complete administrator view of a custom overlay,
// including source configuration and asynchronous refresh status.
type AdminCustomOverlay struct {
	ID              string            `json:"id" example:"custom:imdb-top-250"`
	Slug            string            `json:"slug" example:"imdb-top-250"`
	Name            string            `json:"name" example:"IMDb Top 250"`
	Description     string            `json:"description,omitempty"`
	Label           string            `json:"label,omitempty" example:"Top 250"`
	Source          string            `json:"source" enum:"items,collection,rule,all"`
	MediaScope      string            `json:"media_scope,omitempty" enum:"movie,series"`
	CollectionID    *string           `json:"collection_id,omitempty" nullable:"true"`
	QueryDefinition json.RawMessage   `json:"query_definition,omitempty"`
	LabelMode       string            `json:"label_mode" enum:"static,rank,field"`
	ValueField      string            `json:"value_field,omitempty"`
	DefaultEnabled  bool              `json:"default_enabled"`
	DefaultPosition string            `json:"default_position" enum:"top-left,bottom-left,bottom-right,left-edge,right-edge"`
	DefaultAccent   *string           `json:"default_accent,omitempty" nullable:"true"`
	Image           *string           `json:"image,omitempty" nullable:"true"`
	ValueImages     map[string]string `json:"value_images"`
	ManagedBy       string            `json:"managed_by,omitempty" example:"kometa"`
	SortOrder       int               `json:"sort_order"`
	ETag            string            `json:"etag,omitempty" doc:"Current strong entity tag for guarded PATCH/DELETE updates"`
	ItemCount       int               `json:"item_count"`
	RefreshedAt     *Instant          `json:"refreshed_at,omitempty" nullable:"false"`
	LastError       string            `json:"last_error,omitempty"`
	LastErrorCode   string            `json:"last_error_code,omitempty" enum:"collection_deleted,match_cap_exceeded,invalid_rule,refresh_failed" doc:"Stable code identifying server-generated last_error states"`
	RefreshPending  bool              `json:"refresh_pending"`
	CreatedAt       Instant           `json:"created_at"`
	UpdatedAt       Instant           `json:"updated_at"`
}

type AdminCustomOverlayPut struct {
	Name            string            `json:"name" minLength:"1" maxLength:"64" example:"IMDb Top 250"`
	Description     string            `json:"description,omitempty" maxLength:"200"`
	Label           string            `json:"label,omitempty" maxLength:"32" example:"Top 250"`
	Source          string            `json:"source" enum:"items,collection,rule,all"`
	MediaScope      string            `json:"media_scope,omitempty" enum:"movie,series"`
	CollectionID    *string           `json:"collection_id,omitempty" nullable:"true"`
	QueryDefinition json.RawMessage   `json:"query_definition,omitempty"`
	LabelMode       string            `json:"label_mode,omitempty" enum:"static,rank,field"`
	ValueField      string            `json:"value_field,omitempty" maxLength:"64"`
	DefaultEnabled  *bool             `json:"default_enabled,omitempty" doc:"Defaults to true when omitted"`
	DefaultPosition string            `json:"default_position,omitempty" enum:"top-left,bottom-left,bottom-right,left-edge,right-edge"`
	DefaultAccent   *string           `json:"default_accent,omitempty" nullable:"true"`
	Image           *string           `json:"image,omitempty" nullable:"true"`
	ValueImages     map[string]string `json:"value_images,omitempty"`
	ManagedBy       string            `json:"managed_by,omitempty" maxLength:"64"`
	SortOrder       int               `json:"sort_order,omitempty" minimum:"-1000000" maximum:"1000000"`
}

type AdminCustomOverlayCreate struct {
	Slug string `json:"slug" minLength:"1" maxLength:"48" pattern:"^[a-z0-9][a-z0-9-]{0,47}$" example:"imdb-top-250"`
	AdminCustomOverlayPut
}

type AdminCustomOverlayPatch struct {
	Name            *string           `json:"name,omitempty" minLength:"1" maxLength:"64" nullable:"false"`
	Description     *string           `json:"description,omitempty" maxLength:"200" nullable:"false"`
	Label           *string           `json:"label,omitempty" maxLength:"32" nullable:"false"`
	Source          *string           `json:"source,omitempty" enum:"items,collection,rule,all" nullable:"false"`
	MediaScope      *string           `json:"media_scope,omitempty" enum:",movie,series" nullable:"false"`
	CollectionID    *string           `json:"collection_id,omitempty" nullable:"true"`
	QueryDefinition json.RawMessage   `json:"query_definition,omitempty"`
	LabelMode       *string           `json:"label_mode,omitempty" enum:"static,rank,field" nullable:"false"`
	ValueField      *string           `json:"value_field,omitempty" maxLength:"64" nullable:"false"`
	DefaultEnabled  *bool             `json:"default_enabled,omitempty" nullable:"false"`
	DefaultPosition *string           `json:"default_position,omitempty" enum:"top-left,bottom-left,bottom-right,left-edge,right-edge" nullable:"false"`
	DefaultAccent   *string           `json:"default_accent,omitempty" nullable:"true"`
	Image           *string           `json:"image,omitempty" nullable:"true"`
	ValueImages     map[string]string `json:"value_images,omitempty" nullable:"false"`
	ManagedBy       *string           `json:"managed_by,omitempty" maxLength:"64" nullable:"false"`
	SortOrder       *int              `json:"sort_order,omitempty" minimum:"-1000000" maximum:"1000000" nullable:"false"`
}

type AdminOverlayCapabilitiesBody struct {
	Capability
	Available                  bool     `json:"available"`
	ImageUploadsAvailable      bool     `json:"image_uploads_available"`
	MaxCustomOverlays          int      `json:"max_custom_overlays"`
	MaxRuleOverlays            int      `json:"max_rule_overlays"`
	MaxRuleMatches             int      `json:"max_rule_matches"`
	MaxRankedRuleMatches       int      `json:"max_ranked_rule_matches"`
	MaxExplicitItemsPerOverlay int      `json:"max_explicit_items_per_overlay"`
	MaxItemsPerReplaceRequest  int      `json:"max_items_per_replace_request"`
	MaxItemsPerPatchRequest    int      `json:"max_items_per_patch_request" doc:"Most upsert and remove entries one patchAdminOverlayItems request may carry, counted together"`
	MaxImages                  int      `json:"max_images"`
	Sources                    []string `json:"sources"`
	LabelModes                 []string `json:"label_modes"`
	Positions                  []string `json:"positions"`
	ValueFields                []string `json:"value_fields"`
}

func (c AdminOverlayCapabilitiesBody) capabilityState() string {
	return configuredCapabilityState(c.Available)
}

type AdminOverlayCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminOverlayCapabilitiesBody
}

type AdminOverlayListInput struct {
	ManagedBy string `query:"managed_by" maxLength:"64" doc:"Filter to custom overlays owned by this integration label"`
}

type AdminOverlayList struct{ Collection[AdminCustomOverlay] }
type AdminOverlayListOutput struct{ Body AdminOverlayList }

type AdminOverlaySlugOnlyInput struct {
	Slug string `path:"slug" pattern:"^[a-z0-9][a-z0-9-]{0,47}$" example:"imdb-top-250"`
}

type AdminOverlaySlugInput struct {
	Slug        string `path:"slug" pattern:"^[a-z0-9][a-z0-9-]{0,47}$" example:"imdb-top-250"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

type AdminOverlayCreateInput struct{ Body AdminCustomOverlayCreate }

type AdminOverlayPutInput struct {
	Slug        string `path:"slug" pattern:"^[a-z0-9][a-z0-9-]{0,47}$" example:"imdb-top-250"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminCustomOverlayPut
}

type AdminOverlayPatchInput struct {
	Slug        string `path:"slug" pattern:"^[a-z0-9][a-z0-9-]{0,47}$" example:"imdb-top-250"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminCustomOverlayPatch
	RawBody     []byte
}

type AdminOverlayOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   AdminCustomOverlay
}

type AdminOverlayCreatedOutput struct {
	Location string `header:"Location"`
	ETag     string `header:"ETag"`
	Body     AdminCustomOverlay
}

type AdminOverlayItemEntry struct {
	ContentID string  `json:"content_id" example:"movie-tmdb-949"`
	Value     *string `json:"value,omitempty"`
	Rank      *int    `json:"rank,omitempty"`
}

type AdminOverlayItemsPage struct {
	Collection[AdminOverlayItemEntry]
}
type AdminOverlayItemsPageOutput struct{ Body AdminOverlayItemsPage }

type AdminOverlayItemsListInput struct {
	Slug   string `path:"slug" pattern:"^[a-z0-9][a-z0-9-]{0,47}$" example:"imdb-top-250"`
	Limit  int    `query:"limit" minimum:"1" maximum:"200" default:"50"`
	Cursor string `query:"cursor" maxLength:"4096"`
}

// AdminOverlayItemRef identifies a catalog title by content_id, imdb_id,
// tvdb_id, or tmdb_id + type.
type AdminOverlayItemRef struct {
	ContentID string `json:"content_id,omitempty" maxLength:"128"`
	ImdbID    string `json:"imdb_id,omitempty" maxLength:"32"`
	TvdbID    string `json:"tvdb_id,omitempty" maxLength:"32"`
	TmdbID    string `json:"tmdb_id,omitempty" maxLength:"32"`
	MediaType string `json:"type,omitempty" enum:"movie,series" doc:"Required when matching by tmdb_id"`
}

// AdminOverlayItemAssignment identifies one catalog title and optional badge value/rank.
type AdminOverlayItemAssignment struct {
	AdminOverlayItemRef
	Value *string `json:"value,omitempty" maxLength:"32"`
	Rank  *int    `json:"rank,omitempty" minimum:"1" maximum:"1000000"`
}

type AdminOverlayItemsReplaceBody struct {
	Items []AdminOverlayItemAssignment `json:"items" maxItems:"20000" doc:"Complete set of items that should carry this overlay"`
}

type AdminOverlayItemsReplaceInput struct {
	Slug string `path:"slug" pattern:"^[a-z0-9][a-z0-9-]{0,47}$" example:"imdb-top-250"`
	Body AdminOverlayItemsReplaceBody
}

type AdminOverlayItemsPatchBody struct {
	Upsert []AdminOverlayItemAssignment `json:"upsert,omitempty" maxItems:"1000" doc:"Assignments to add or update. upsert and remove together hold at most max_items_per_patch_request (1,000) entries; more answers 422"`
	Remove []AdminOverlayItemRef        `json:"remove,omitempty" maxItems:"1000" doc:"Items to unassign. upsert and remove together hold at most max_items_per_patch_request (1,000) entries; more answers 422"`
}

type AdminOverlayItemsPatchInput struct {
	Slug string `path:"slug" pattern:"^[a-z0-9][a-z0-9-]{0,47}$" example:"imdb-top-250"`
	Body AdminOverlayItemsPatchBody
}

type AdminOverlayUnmatchedItem struct {
	Index  int    `json:"index"`
	Reason string `json:"reason" enum:"not_found,ambiguous,invalid"`
	Ref    string `json:"ref,omitempty"`
}

type AdminOverlayItemsSyncResult struct {
	ItemCount       int                         `json:"item_count"`
	Matched         int                         `json:"matched"`
	Unmatched       int                         `json:"unmatched"`
	Removed         int                         `json:"removed"`
	UnmatchedSample []AdminOverlayUnmatchedItem `json:"unmatched_sample"`
}

type AdminOverlayItemsSyncOutput struct{ Body AdminOverlayItemsSyncResult }

func registerAdminOverlays(reg *Registry) {
	op := func(method, path, id, summary string, guarded bool, retry RetrySafety, errs ...int) Operation {
		o := Operation{
			Operation:      humaOp(method, Prefix+path, id, "admin-settings", summary),
			Class:          ClassActingAdmin,
			DemoRestricted: isMutatingMethod(method),
			ServiceBacked:  true,
			Guarded:        guarded,
		}
		if method != http.MethodGet {
			o.RetrySafety = retry
		}
		o.Errors = append(o.Errors, errs...)
		return o
	}

	Register(reg, op(http.MethodGet, adminOverlaysPath+"/capabilities", "getAdminOverlayCapabilities",
		"Read server limits and supported source, label, and field options for custom card overlays.", false, ""),
		reg.getAdminOverlayCapabilities)
	Register(reg, op(http.MethodGet, adminOverlaysPath, "listAdminOverlays",
		"List server-defined custom card overlays and their refresh state.", false, ""),
		reg.listAdminOverlays)

	create := op(http.MethodPost, adminOverlaysPath, "createAdminOverlay",
		"Create a server-defined custom card overlay.", false, RetrySafetyNonRetryable, http.StatusConflict)
	create.DefaultStatus = http.StatusCreated
	Register(reg, create, reg.createAdminOverlay)

	Register(reg, op(http.MethodGet, adminOverlaysPath+"/{slug}", "getAdminOverlay",
		"Read one custom card overlay definition, live status, and ETag.", false, ""),
		reg.getAdminOverlay)
	Register(reg, op(http.MethodPut, adminOverlaysPath+"/{slug}", "upsertAdminOverlay",
		"Create or replace a custom card overlay by its stable slug.", false, RetrySafetyNaturalIdempotent, http.StatusConflict, http.StatusPreconditionFailed),
		reg.upsertAdminOverlay)
	Register(reg, op(http.MethodPatch, adminOverlaysPath+"/{slug}", "updateAdminOverlay",
		"Partially update a custom card overlay using its observed ETag.", true, RetrySafetyNonRetryable, http.StatusConflict),
		reg.updateAdminOverlay)

	del := op(http.MethodDelete, adminOverlaysPath+"/{slug}", "deleteAdminOverlay",
		"Delete a custom card overlay and its materialized item rows.", true, RetrySafetyNonRetryable)
	del.DefaultStatus = http.StatusNoContent
	Register(reg, del, reg.deleteAdminOverlay)

	Register(reg, op(http.MethodGet, adminOverlaysPath+"/{slug}/items", opListAdminOverlayItems,
		"List items currently carrying an items or rule custom overlay, in content_id order.", false, "", http.StatusConflict),
		reg.listAdminOverlayItems)

	replaceItems := op(http.MethodPut, adminOverlaysPath+"/{slug}/items", "replaceAdminOverlayItems",
		"Declaratively replace every item assignment on an explicit (source=items) custom overlay.", false, RetrySafetyNaturalIdempotent, http.StatusConflict)
	replaceItems.MaxBodyBytes = adminOverlayItemsReplaceBody
	Register(reg, replaceItems, reg.replaceAdminOverlayItems)

	patchItems := op(http.MethodPatch, adminOverlaysPath+"/{slug}/items", "patchAdminOverlayItems",
		"Incrementally upsert and remove item assignments on an explicit (source=items) custom overlay.", false, RetrySafetyNaturalIdempotent, http.StatusConflict)
	patchItems.MaxBodyBytes = adminOverlayItemsPatchBody
	Register(reg, patchItems, reg.patchAdminOverlayItems)

	refresh := op(http.MethodPost, adminOverlaysPath+"/{slug}/refresh", "refreshAdminOverlay",
		"Queue an asynchronous recomputation for a rule-backed custom overlay.", false, RetrySafetyNaturalIdempotent, http.StatusConflict)
	refresh.DefaultStatus = http.StatusAccepted
	Register(reg, refresh, reg.refreshAdminOverlay)
}

func (reg *Registry) customOverlaysSvc() (CustomOverlayService, *Problem) {
	if reg.deps.CustomOverlays == nil {
		return nil, unavailable("custom overlays")
	}
	return reg.deps.CustomOverlays, nil
}

func adminOverlayTag(id, revision int64) EntityTag {
	return RenderETag("admin-overlays", strconv.FormatInt(id, 10), revision)
}

func adminOverlayResponse(ov overlays.CustomOverlay, status int) *AdminOverlayOutput {
	body := adminCustomOverlayOf(ov)
	return &AdminOverlayOutput{Status: status, ETag: body.ETag, Body: body}
}

func adminOverlayWriteError(ctx context.Context, svc CustomOverlayService, slug string, err error) *Problem {
	if errors.Is(err, overlays.ErrCustomOverlayRevisionMismatch) {
		if now, gErr := svc.GetBySlug(ctx, slug); gErr == nil {
			return StaleVersionProblem(adminOverlayTag(now.ID, now.Revision))
		}
		return StaleVersionProblem(EntityTag{})
	}
	return adminOverlayProblem(err)
}

func (reg *Registry) getAdminOverlayCapabilities(_ context.Context, _ *CapabilityInput) (*AdminOverlayCapabilitiesOutput, error) {
	return &AdminOverlayCapabilitiesOutput{
		Body: AdminOverlayCapabilitiesBody{
			Available:                  reg.deps.CustomOverlays != nil,
			ImageUploadsAvailable:      reg.deps.OverlayImages != nil && reg.deps.OverlayImages.HasStorage(),
			MaxCustomOverlays:          overlays.MaxCustomOverlays,
			MaxRuleOverlays:            overlays.MaxRuleOverlays,
			MaxRuleMatches:             overlays.MaxRuleMatches,
			MaxRankedRuleMatches:       overlays.MaxRankedRuleMatches,
			MaxExplicitItemsPerOverlay: overlays.MaxExplicitItemsPerOverlay,
			MaxItemsPerReplaceRequest:  overlays.MaxItemsPerReplaceRequest,
			MaxItemsPerPatchRequest:    overlays.MaxItemsPerPatchRequest,
			MaxImages:                  overlays.MaxImages,
			Sources:                    overlays.ValidSources,
			LabelModes:                 overlays.ValidLabelModes,
			Positions:                  overlays.ValidPositions,
			ValueFields:                overlays.ValidValueFields,
		},
	}, nil
}

func (reg *Registry) listAdminOverlays(ctx context.Context, in *AdminOverlayListInput) (*AdminOverlayListOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	rows, err := svc.List(ctx, in.ManagedBy)
	if err != nil {
		return nil, adminOverlayProblem(err)
	}
	items := make([]AdminCustomOverlay, len(rows))
	for i, r := range rows {
		items[i] = adminCustomOverlayOf(r)
	}
	return &AdminOverlayListOutput{Body: AdminOverlayList{Collection: NewCollection(items)}}, nil
}

func (reg *Registry) createAdminOverlay(ctx context.Context, in *AdminOverlayCreateInput) (*AdminOverlayCreatedOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	ov, err := svc.Create(ctx, overlayInputFromPut(in.Body.Slug, in.Body.AdminCustomOverlayPut))
	if err != nil {
		return nil, adminOverlayProblem(err)
	}
	body := adminCustomOverlayOf(ov)
	return &AdminOverlayCreatedOutput{
		Location: Prefix + adminOverlaysPath + "/" + ov.Slug,
		ETag:     body.ETag,
		Body:     body,
	}, nil
}

func (reg *Registry) getAdminOverlay(ctx context.Context, in *AdminOverlaySlugOnlyInput) (*AdminOverlayOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	ov, err := svc.GetBySlug(ctx, in.Slug)
	if err != nil {
		return nil, adminOverlayProblem(err)
	}
	return adminOverlayResponse(ov, http.StatusOK), nil
}

func (reg *Registry) upsertAdminOverlay(ctx context.Context, in *AdminOverlayPutInput) (*AdminOverlayOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	precond, p := resolveUpsertPrecondition(ctx, svc, in.Slug, in.IfMatch, in.IfNoneMatch)
	if p != nil {
		return nil, p
	}
	ov, _, err := svc.UpsertBySlug(ctx, in.Slug, overlayInputFromPut(in.Slug, in.Body), precond)
	if err != nil {
		return nil, adminOverlayWriteError(ctx, svc, in.Slug, err)
	}
	return adminOverlayResponse(ov, http.StatusOK), nil
}

func resolveUpsertPrecondition(ctx context.Context, svc CustomOverlayService, slug, ifMatch, ifNoneMatch string) (overlays.WritePrecondition, *Problem) {
	if strings.TrimSpace(ifMatch) == "" && strings.TrimSpace(ifNoneMatch) == "" {
		return overlays.WritePrecondition{Mode: overlays.PreconditionNone}, nil
	}
	existing, err := svc.GetBySlug(ctx, slug)
	var existingTag *EntityTag
	switch {
	case err == nil:
		tag := adminOverlayTag(existing.ID, existing.Revision)
		existingTag = &tag
	case errors.Is(err, overlays.ErrCustomOverlayNotFound):
		existingTag = nil
	default:
		return overlays.WritePrecondition{}, adminOverlayProblem(err)
	}
	if p := EvaluateCreateOnlyPreconditions(ifMatch, ifNoneMatch, existingTag); p != nil {
		return overlays.WritePrecondition{}, p
	}
	if existingTag == nil {
		return overlays.WritePrecondition{Mode: overlays.PreconditionMustNotExist}, nil
	}
	if IsOverwrite(ifMatch) {
		precond := overlays.WritePrecondition{Mode: overlays.PreconditionMustExist}
		if strings.TrimSpace(ifNoneMatch) != "" {
			precond.RejectIf = func(cur overlays.CustomOverlay) bool {
				return EvaluateGuardedPreconditions(ifMatch, ifNoneMatch, adminOverlayTag(cur.ID, cur.Revision)) != nil
			}
		}
		return precond, nil
	}
	return overlays.WritePrecondition{
		Mode:             overlays.PreconditionMatch,
		ExpectedID:       existing.ID,
		ExpectedRevision: existing.Revision,
	}, nil
}

func resolveGuardedPrecondition(ctx context.Context, svc CustomOverlayService, slug, ifMatch, ifNoneMatch string) (overlays.WritePrecondition, *Problem) {
	current, err := svc.GetBySlug(ctx, slug)
	if err != nil {
		return overlays.WritePrecondition{}, adminOverlayProblem(err)
	}
	if p := EvaluateGuardedPreconditions(ifMatch, ifNoneMatch, adminOverlayTag(current.ID, current.Revision)); p != nil {
		return overlays.WritePrecondition{}, p
	}
	if IsOverwrite(ifMatch) {
		precond := overlays.WritePrecondition{Mode: overlays.PreconditionMustExist}
		if strings.TrimSpace(ifNoneMatch) != "" {
			precond.RejectIf = func(cur overlays.CustomOverlay) bool {
				return EvaluateGuardedPreconditions(ifMatch, ifNoneMatch, adminOverlayTag(cur.ID, cur.Revision)) != nil
			}
		}
		return precond, nil
	}
	return overlays.WritePrecondition{
		Mode:             overlays.PreconditionMatch,
		ExpectedID:       current.ID,
		ExpectedRevision: current.Revision,
	}, nil
}

var adminOverlayPatchNullableFields = map[string]bool{
	"collection_id":    true,
	"query_definition": true,
	"default_accent":   true,
	"image":            true,
}

func (reg *Registry) updateAdminOverlay(ctx context.Context, in *AdminOverlayPatchInput) (*AdminOverlayOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	if p := rejectNonNullableNulls(in.RawBody, adminOverlayPatchNullableFields); p != nil {
		return nil, p
	}
	precond, p := resolveGuardedPrecondition(ctx, svc, in.Slug, in.IfMatch, in.IfNoneMatch)
	if p != nil {
		return nil, p
	}
	rawFields := map[string]json.RawMessage{}
	_ = json.Unmarshal(in.RawBody, &rawFields)
	ov, err := svc.UpdateBySlug(ctx, in.Slug, precond, func(cur overlays.CustomOverlay) (overlays.CustomOverlayInput, error) {
		return applyAdminOverlayPatch(cur.CustomOverlayInput, in.Body, rawFields), nil
	})
	if err != nil {
		return nil, adminOverlayWriteError(ctx, svc, in.Slug, err)
	}
	return adminOverlayResponse(ov, http.StatusOK), nil
}

func (reg *Registry) deleteAdminOverlay(ctx context.Context, in *AdminOverlaySlugInput) (*struct{}, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	precond, p := resolveGuardedPrecondition(ctx, svc, in.Slug, in.IfMatch, in.IfNoneMatch)
	if p != nil {
		return nil, p
	}
	if err := svc.DeleteBySlug(ctx, in.Slug, precond); err != nil {
		return nil, adminOverlayWriteError(ctx, svc, in.Slug, err)
	}
	return nil, nil
}

func (reg *Registry) listAdminOverlayItems(ctx context.Context, in *AdminOverlayItemsListInput) (*AdminOverlayItemsPageOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	cursors := NewCursors(reg.deps.CursorSecret)
	scope := adminPolicyListScope(ctx, opListAdminOverlayItems, in.Slug+"/"+strconv.Itoa(in.Limit), "content_id", "content_id")
	after := ""
	if in.Cursor != "" {
		if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
			return nil, p
		}
		if after == "" {
			return nil, NewProblem(TypeInvalidCursor, "Invalid overlay items cursor.")
		}
	}
	rows, hasMore, err := svc.ListItemsPage(ctx, in.Slug, after, in.Limit)
	if err != nil {
		return nil, adminOverlayProblem(err)
	}
	entries := make([]AdminOverlayItemEntry, len(rows))
	for i, r := range rows {
		entries[i] = AdminOverlayItemEntry{ContentID: r.ContentID, Value: r.Value, Rank: r.Rank}
	}
	next := ""
	if hasMore && len(rows) > 0 {
		if next, err = cursors.Encode(scope, rows[len(rows)-1].ContentID); err != nil {
			return nil, NewProblem(TypeInternalError, "Unable to encode overlay items cursor.")
		}
	}
	return &AdminOverlayItemsPageOutput{Body: AdminOverlayItemsPage{Collection: Paginated(entries, next)}}, nil
}

func (reg *Registry) replaceAdminOverlayItems(ctx context.Context, in *AdminOverlayItemsReplaceInput) (*AdminOverlayItemsSyncOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	res, err := svc.ReplaceItems(ctx, in.Slug, toDomainAssignments(in.Body.Items))
	if err != nil {
		return nil, adminOverlayProblem(err)
	}
	return &AdminOverlayItemsSyncOutput{Body: syncResultOf(res)}, nil
}

func (reg *Registry) patchAdminOverlayItems(ctx context.Context, in *AdminOverlayItemsPatchInput) (*AdminOverlayItemsSyncOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	removals := make([]overlays.ItemRef, len(in.Body.Remove))
	for i, r := range in.Body.Remove {
		removals[i] = overlays.ItemRef(r)
	}
	res, err := svc.PatchItems(ctx, in.Slug, toDomainAssignments(in.Body.Upsert), removals)
	if err != nil {
		return nil, adminOverlayProblem(err)
	}
	return &AdminOverlayItemsSyncOutput{Body: syncResultOf(res)}, nil
}

func (reg *Registry) refreshAdminOverlay(ctx context.Context, in *AdminOverlaySlugOnlyInput) (*AdminOverlayOutput, error) {
	svc, p := reg.customOverlaysSvc()
	if p != nil {
		return nil, p
	}
	ov, err := svc.RequestRefresh(ctx, in.Slug)
	if err != nil {
		return nil, adminOverlayProblem(err)
	}
	return adminOverlayResponse(ov, http.StatusAccepted), nil
}

func adminCustomOverlayOf(ov overlays.CustomOverlay) AdminCustomOverlay {
	valImages := ov.ValueImages
	if valImages == nil {
		valImages = map[string]string{}
	}
	out := AdminCustomOverlay{
		ID:              overlays.CustomOverlayID(ov.Slug),
		Slug:            ov.Slug,
		Name:            ov.Name,
		Description:     ov.Description,
		Label:           ov.Label,
		Source:          ov.Source,
		MediaScope:      ov.MediaScope,
		CollectionID:    ov.CollectionID,
		QueryDefinition: ov.QueryDefinition,
		LabelMode:       ov.LabelMode,
		ValueField:      ov.ValueField,
		DefaultEnabled:  ov.DefaultEnabled,
		DefaultPosition: ov.DefaultPosition,
		DefaultAccent:   ov.DefaultAccent,
		Image:           ov.Image,
		ValueImages:     valImages,
		ManagedBy:       ov.ManagedBy,
		SortOrder:       ov.SortOrder,
		ETag:            adminOverlayTag(ov.ID, ov.Revision).String(),
		ItemCount:       ov.ItemCount,
		LastError:       ov.LastError,
		LastErrorCode:   ov.LastErrorCode,
		RefreshPending:  ov.RefreshPending,
		CreatedAt:       NewInstant(ov.CreatedAt),
		UpdatedAt:       NewInstant(ov.UpdatedAt),
	}
	if ov.RefreshedAt != nil {
		out.RefreshedAt = new(NewInstant(*ov.RefreshedAt))
	}
	return out
}

func customOverlayDefinitionOf(ov overlays.CustomOverlay, liveImageRefs map[string]struct{}) CustomOverlayDefinition {
	out := CustomOverlayDefinition{
		ID:              overlays.CustomOverlayID(ov.Slug),
		Slug:            ov.Slug,
		Name:            ov.Name,
		Description:     ov.Description,
		Label:           ov.Label,
		Source:          ov.Source,
		MediaScope:      ov.MediaScope,
		LabelMode:       ov.LabelMode,
		ValueField:      ov.ValueField,
		DefaultEnabled:  ov.DefaultEnabled,
		DefaultPosition: ov.DefaultPosition,
		SortOrder:       ov.SortOrder,
	}
	if ov.DefaultAccent != nil {
		out.DefaultAccent = *ov.DefaultAccent
	}
	if ov.Image != nil {
		if _, ok := liveImageRefs[*ov.Image]; ok {
			out.Image = *ov.Image
		}
	}
	if len(ov.ValueImages) > 0 {
		filtered := make(map[string]string, len(ov.ValueImages))
		for k, ref := range ov.ValueImages {
			if _, ok := liveImageRefs[ref]; ok {
				filtered[k] = ref
			}
		}
		if len(filtered) > 0 {
			out.ValueImages = filtered
		}
	}
	return out
}

func overlayInputFromPut(slug string, b AdminCustomOverlayPut) overlays.CustomOverlayInput {
	enabled := true
	if b.DefaultEnabled != nil {
		enabled = *b.DefaultEnabled
	}
	return overlays.CustomOverlayInput{
		Slug:            slug,
		Name:            b.Name,
		Description:     b.Description,
		Label:           b.Label,
		Source:          b.Source,
		MediaScope:      b.MediaScope,
		CollectionID:    b.CollectionID,
		QueryDefinition: b.QueryDefinition,
		LabelMode:       b.LabelMode,
		ValueField:      b.ValueField,
		DefaultEnabled:  enabled,
		DefaultPosition: b.DefaultPosition,
		DefaultAccent:   b.DefaultAccent,
		Image:           b.Image,
		ValueImages:     b.ValueImages,
		ManagedBy:       b.ManagedBy,
		SortOrder:       b.SortOrder,
	}
}

func applyAdminOverlayPatch(in overlays.CustomOverlayInput, b AdminCustomOverlayPatch, raw map[string]json.RawMessage) overlays.CustomOverlayInput {
	isNull := func(k string) bool { return bytes.Equal(bytes.TrimSpace(raw[k]), []byte("null")) }
	if b.Name != nil {
		in.Name = *b.Name
	}
	if b.Description != nil {
		in.Description = *b.Description
	}
	if b.Label != nil {
		in.Label = *b.Label
	}
	if b.Source != nil {
		in.Source = *b.Source
	}
	if b.MediaScope != nil {
		in.MediaScope = *b.MediaScope
	}
	if _, ok := raw["collection_id"]; ok {
		if isNull("collection_id") {
			in.CollectionID = nil
		} else {
			in.CollectionID = b.CollectionID
		}
	}
	if _, ok := raw["query_definition"]; ok {
		if isNull("query_definition") {
			in.QueryDefinition = nil
		} else {
			in.QueryDefinition = b.QueryDefinition
		}
	}
	if b.LabelMode != nil {
		in.LabelMode = *b.LabelMode
	}
	if b.ValueField != nil {
		in.ValueField = *b.ValueField
	}
	if b.DefaultEnabled != nil {
		in.DefaultEnabled = *b.DefaultEnabled
	}
	if b.DefaultPosition != nil {
		in.DefaultPosition = *b.DefaultPosition
	}
	if _, ok := raw["default_accent"]; ok {
		if isNull("default_accent") {
			in.DefaultAccent = nil
		} else {
			in.DefaultAccent = b.DefaultAccent
		}
	}
	if _, ok := raw["image"]; ok {
		if isNull("image") {
			in.Image = nil
		} else {
			in.Image = b.Image
		}
	}
	if _, ok := raw["value_images"]; ok {
		if b.ValueImages == nil {
			in.ValueImages = map[string]string{}
		} else {
			in.ValueImages = b.ValueImages
		}
	}
	if b.ManagedBy != nil {
		in.ManagedBy = *b.ManagedBy
	}
	if b.SortOrder != nil {
		in.SortOrder = *b.SortOrder
	}
	// A source switch drops the stored collection_id or query_definition the
	// new source cannot use, unless the body sets it, so {"source":"items"}
	// alone converts a rule or collection overlay instead of failing on a
	// field the client never sent.
	if b.Source != nil {
		source := strings.ToLower(strings.TrimSpace(in.Source))
		if _, ok := raw["collection_id"]; !ok && source != overlays.SourceCollection {
			in.CollectionID = nil
		}
		if _, ok := raw["query_definition"]; !ok && source != overlays.SourceRule {
			in.QueryDefinition = nil
		}
	}
	return in
}

func toDomainAssignments(in []AdminOverlayItemAssignment) []overlays.ItemAssignment {
	out := make([]overlays.ItemAssignment, len(in))
	for i, a := range in {
		out[i] = overlays.ItemAssignment{Ref: overlays.ItemRef(a.AdminOverlayItemRef), Value: a.Value, Rank: a.Rank}
	}
	return out
}

func syncResultOf(r overlays.ItemsSyncResult) AdminOverlayItemsSyncResult {
	sample := make([]AdminOverlayUnmatchedItem, len(r.UnmatchedSample))
	for i, u := range r.UnmatchedSample {
		sample[i] = AdminOverlayUnmatchedItem{Index: u.Index, Reason: u.Reason, Ref: u.Ref}
	}
	return AdminOverlayItemsSyncResult{
		ItemCount:       r.ItemCount,
		Matched:         r.Matched,
		Unmatched:       r.Unmatched,
		Removed:         r.Removed,
		UnmatchedSample: sample,
	}
}

func adminOverlayProblem(err error) *Problem {
	var vErr *overlays.ValidationError
	if errors.As(err, &vErr) {
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: vErr.Location, Code: codeInvalid, Detail: vErr.Detail})
	}
	switch {
	case errors.Is(err, overlays.ErrCustomOverlayNotFound):
		return NewProblem(TypeNotFound, "No custom overlay has that slug.")
	case errors.Is(err, overlays.ErrCollectionNotFound):
		return NewProblem(TypeNotFound, "The referenced collection does not exist.")
	case errors.Is(err, overlays.ErrCustomOverlayExists):
		return NewProblem(TypeConflict, "A custom overlay with that slug already exists.")
	case errors.Is(err, overlays.ErrCustomOverlayLimitReached):
		return NewProblem(TypeConflict, "This server already has the maximum of "+strconv.Itoa(overlays.MaxCustomOverlays)+" custom overlays.")
	case errors.Is(err, overlays.ErrRuleOverlayLimitReached):
		return NewProblem(TypeConflict, "This server already has the maximum of "+strconv.Itoa(overlays.MaxRuleOverlays)+" rule-backed custom overlays.")
	case errors.Is(err, overlays.ErrCustomOverlaySourceConflict):
		return NewProblem(TypeConflict, "That operation is not supported for this custom overlay's source.")
	case errors.Is(err, overlays.ErrCollectionSmartUnsupported):
		return NewProblem(TypeConflict, "Smart collections cannot back a collection overlay; use source=rule instead.")
	case errors.Is(err, overlays.ErrExplicitItemLimitExceeded):
		return NewProblem(TypeConflict, "An explicit custom overlay can hold at most "+strconv.Itoa(overlays.MaxExplicitItemsPerOverlay)+" titles.")
	default:
		return serviceProblem(err)
	}
}
