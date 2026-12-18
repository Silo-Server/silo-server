package overlays

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Server-wide bounds for custom card overlays.
const (
	MaxCustomOverlays          = 32
	MaxRuleOverlays            = 8
	MaxRuleMatches             = 50_000
	MaxRankedRuleMatches       = 10_000
	MaxRuleGroups              = 5
	MaxRuleTotalRules          = 25
	MaxExplicitItemsPerOverlay = 20_000
	MaxItemsPerReplaceRequest  = 20_000
	MaxItemsPerPatchRequest    = 1_000
	// MaxValueImages matches what a profile override and the web editor hold
	// (32, as for built-in badges): editing one inherited image copies the map.
	MaxValueImages     = 32
	MaxUnmatchedSample = 50
	MaxRank            = 1_000_000
	MinSortOrder       = -1_000_000
	MaxSortOrder       = 1_000_000

	MaxSlugLength        = 48
	MaxNameLength        = 64
	MaxDescriptionLength = 200
	MaxLabelLength       = 32
	MaxValueLength       = 32
	MaxValueKeyLength    = 64
	MaxManagedByLength   = 64

	CustomOverlayIDPrefix = "custom:"

	SourceItems      = "items"
	SourceCollection = "collection"
	SourceRule       = "rule"
	SourceAll        = "all"

	LabelModeStatic = "static"
	LabelModeRank   = "rank"
	LabelModeField  = "field"

	LastErrorCollectionDeleted = "collection_deleted"
	LastErrorMatchCapExceeded  = "match_cap_exceeded"
	LastErrorInvalidRule       = "invalid_rule"
	LastErrorRefreshFailed     = "refresh_failed"

	mediaTypeMovie  = "movie"
	mediaTypeSeries = "series"
)

var (
	ErrCustomOverlayNotFound         = errors.New("overlays: custom overlay not found")
	ErrCustomOverlayExists           = errors.New("overlays: custom overlay slug already exists")
	ErrCustomOverlayLimitReached     = errors.New("overlays: custom overlay limit reached")
	ErrRuleOverlayLimitReached       = errors.New("overlays: rule custom overlay limit reached")
	ErrCustomOverlayRevisionMismatch = errors.New("overlays: custom overlay revision mismatch")
	ErrCustomOverlayValidation       = errors.New("overlays: custom overlay validation failed")
	ErrCustomOverlaySourceConflict   = errors.New("overlays: operation not supported for this overlay source")
	ErrCollectionNotFound            = errors.New("overlays: backing collection not found")
	ErrCollectionSmartUnsupported    = errors.New("overlays: smart collections cannot back collection overlays; use source=rule")
	ErrExplicitItemLimitExceeded     = errors.New("overlays: explicit item limit exceeded")
)

// ValidationError carries a field location and human-readable reason for 422 responses.
type ValidationError struct {
	Location string
	Detail   string
}

func (e *ValidationError) Error() string { return fmt.Sprintf("%s: %s", e.Location, e.Detail) }
func (e *ValidationError) Unwrap() error { return ErrCustomOverlayValidation }

func validationErr(location, detail string) error {
	return &ValidationError{Location: location, Detail: detail}
}

var (
	slugPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	accentPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	reservedSlugs = map[string]bool{"capabilities": true}

	ValidPositions  = []string{"top-left", "bottom-left", "bottom-right", "left-edge", "right-edge"}
	ValidSources    = []string{SourceItems, SourceCollection, SourceRule, SourceAll}
	ValidLabelModes = []string{LabelModeStatic, LabelModeRank, LabelModeField}

	// ValidValueFields lists the CatalogItem / OverlaySummary fields clients can
	// extract when label_mode is "field". Keep in sync with web/src/lib/overlays/custom.ts.
	ValidValueFields = []string{
		"genre", "studio", "network", "original_language", "content_rating", "advisory_age",
		"show_status", "year", "runtime", "release_date", "type",
		"rating_imdb", "rating_tmdb", "rating_rt_critic", "rating_rt_audience",
		"resolution", "hdr", "audio", "audio_channels", "video_codec", "container",
		"aspect_ratio", "release_type", "edition",
	}
)

// IsValidSlug reports whether slug fits the custom overlay slug grammar and is
// not reserved by a fixed API route.
func IsValidSlug(slug string) bool { return !reservedSlugs[slug] && slugPattern.MatchString(slug) }

// CustomOverlayID formats the wire/settings identifier for a custom overlay slug.
func CustomOverlayID(slug string) string { return CustomOverlayIDPrefix + slug }

// CustomOverlayInput holds the writable fields for creating or replacing a
// custom overlay definition.
type CustomOverlayInput struct {
	Slug            string
	Name            string
	Description     string
	Label           string
	Source          string
	MediaScope      string
	CollectionID    *string
	QueryDefinition json.RawMessage
	LabelMode       string
	ValueField      string
	DefaultEnabled  bool
	DefaultPosition string
	DefaultAccent   *string
	Image           *string
	ValueImages     map[string]string
	ManagedBy       string
	SortOrder       int
}

// CustomOverlay is one server-defined custom card overlay plus server-managed
// identity, timestamps, and refresh/membership status.
type CustomOverlay struct {
	CustomOverlayInput
	ID             int64
	Revision       int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ItemCount      int
	RefreshedAt    *time.Time
	LastError      string
	LastErrorCode  string
	RefreshPending bool
}

// CustomOverlayItem is one persisted item assignment on a custom overlay.
type CustomOverlayItem struct {
	ContentID string
	Value     *string
	Rank      *int
}

// ItemRef identifies a catalog item by content_id or unambiguous external ID.
type ItemRef struct {
	ContentID string
	ImdbID    string
	TvdbID    string
	TmdbID    string
	MediaType string // required with TmdbID: "movie" or "series"
}

// ItemAssignment is one entry in a replace or patch request.
type ItemAssignment struct {
	Ref   ItemRef
	Value *string
	Rank  *int
}

// UnmatchedItem records an assignment reference that did not resolve cleanly.
type UnmatchedItem struct {
	Index  int
	Reason string // "not_found", "ambiguous", "invalid"
	Ref    string
}

// ItemsSyncResult summarizes a replace or patch operation on an explicit overlay.
type ItemsSyncResult struct {
	ItemCount       int
	Matched         int
	Unmatched       int
	Removed         int
	UnmatchedSample []UnmatchedItem
}

// CardBadge is the compact per-card custom overlay entry returned on CatalogItem.
type CardBadge struct {
	ID    string // "custom:<slug>"
	Value string
	Rank  *int
}

// AccessScope is the slice of catalog.AccessFilter custom overlay card reads inspect.
type AccessScope struct {
	NarrowsCatalog      bool
	HasAllowedLibraries bool
	AllowedLibraryIDs   []int
	DisabledLibraryIDs  []int
	// HiddenLibraryIDs are allowed libraries a restricted profile hid from its
	// own browsing (access.Scope.HiddenLibraryIDs). The resolver removes them
	// from AllowedLibraryIDs, but the profile can still open them.
	HiddenLibraryIDs []int
	MaturityActive   bool
}

// RuleMeta summarizes static properties of a validated rule QueryDefinition.
type RuleMeta struct {
	LibraryIDs      []int
	Limit           *int
	HasRelativeTime bool
	HasFileFilter   bool
}

// ExternalRefBatch holds normalized external IDs to resolve via the catalog.
type ExternalRefBatch struct {
	IMDbIDs       []string
	TVDBIDs       []string
	TMDBMovieIDs  []string
	TMDBSeriesIDs []string
}

// ExternalRefMatches maps resolved external IDs to content_ids and flags
// identifiers shared by multiple catalog titles (same-type or cross-type).
type ExternalRefMatches struct {
	ByIMDb              map[string]string
	ByTVDB              map[string]string
	ByTMDBMovie         map[string]string
	ByTMDBSeries        map[string]string
	AmbiguousIMDb       map[string]bool
	AmbiguousTVDB       map[string]bool
	AmbiguousTMDBMovie  map[string]bool
	AmbiguousTMDBSeries map[string]bool
}

// RuleCompiler validates and compiles catalog QueryDefinitions for rule overlays
// and resolves external item references through the catalog repository.
type RuleCompiler interface {
	NormalizeRule(raw json.RawMessage) (json.RawMessage, RuleMeta, error)
	MatchSQL(raw json.RawMessage, ordered bool, maxRows int, disabledLibs []int) (string, []any, error)
	ResolveExternalRefs(ctx context.Context, req ExternalRefBatch) (ExternalRefMatches, error)
}

// WritePreconditionMode describes the atomic precondition checked under the
// overlay row lock in save and DeleteBySlug.
type WritePreconditionMode int

const (
	PreconditionNone         WritePreconditionMode = iota
	PreconditionMustExist                          // If-Match: *
	PreconditionMustNotExist                       // If-None-Match: *
	PreconditionMatch                              // If-Match: "<tag>" matching row ID + revision
)

// WritePrecondition enforces conditional-write semantics atomically inside a
// store transaction, including an optional RejectIf predicate for If-None-Match
// combined with If-Match: *.
type WritePrecondition struct {
	Mode             WritePreconditionMode
	ExpectedID       int64
	ExpectedRevision int64
	RejectIf         func(CustomOverlay) bool
}

func hasForbiddenControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return true
		}
	}
	return false
}

func validateCleanText(value, location string, minLen, maxLen int) (string, error) {
	trimmed := strings.TrimSpace(value)
	n := utf8.RuneCountInString(trimmed)
	if n < minLen {
		return "", validationErr(location, fmt.Sprintf("must be at least %d character(s)", minLen))
	}
	if n > maxLen {
		return "", validationErr(location, fmt.Sprintf("must be at most %d characters", maxLen))
	}
	if hasForbiddenControlChar(trimmed) {
		return "", validationErr(location, "must not contain control or directional override characters")
	}
	return trimmed, nil
}

// NormalizeCustomOverlayInput validates and normalizes a CustomOverlayInput.
func NormalizeCustomOverlayInput(in CustomOverlayInput, compiler RuleCompiler) (CustomOverlayInput, RuleMeta, error) {
	out := in
	out.Slug = strings.TrimSpace(strings.ToLower(in.Slug))
	if reservedSlugs[out.Slug] {
		return out, RuleMeta{}, validationErr("body.slug", fmt.Sprintf("slug %q is reserved", out.Slug))
	}
	if !IsValidSlug(out.Slug) {
		return out, RuleMeta{}, validationErr("body.slug", "must be 1 to 48 lowercase letters, digits, or hyphens starting with a letter or digit")
	}
	if out.SortOrder < MinSortOrder || out.SortOrder > MaxSortOrder {
		return out, RuleMeta{}, validationErr("body.sort_order", fmt.Sprintf("must be between %d and %d", MinSortOrder, MaxSortOrder))
	}
	var err error
	if out.Name, err = validateCleanText(in.Name, "body.name", 1, MaxNameLength); err != nil {
		return out, RuleMeta{}, err
	}
	if out.Description, err = validateCleanText(in.Description, "body.description", 0, MaxDescriptionLength); err != nil {
		return out, RuleMeta{}, err
	}
	if out.Label, err = validateCleanText(in.Label, "body.label", 0, MaxLabelLength); err != nil {
		return out, RuleMeta{}, err
	}
	if out.ManagedBy, err = validateCleanText(in.ManagedBy, "body.managed_by", 0, MaxManagedByLength); err != nil {
		return out, RuleMeta{}, err
	}
	out.Source = strings.TrimSpace(strings.ToLower(in.Source))
	if !slices.Contains(ValidSources, out.Source) {
		return out, RuleMeta{}, validationErr("body.source", "must be one of items, collection, rule, all")
	}
	out.MediaScope = strings.TrimSpace(strings.ToLower(in.MediaScope))
	if out.MediaScope != "" && out.MediaScope != mediaTypeMovie && out.MediaScope != mediaTypeSeries {
		return out, RuleMeta{}, validationErr("body.media_scope", "must be empty, movie, or series")
	}
	out.LabelMode = strings.TrimSpace(strings.ToLower(in.LabelMode))
	if out.LabelMode == "" {
		out.LabelMode = LabelModeStatic
	}
	if !slices.Contains(ValidLabelModes, out.LabelMode) {
		return out, RuleMeta{}, validationErr("body.label_mode", "must be one of static, rank, field")
	}
	if out.DefaultPosition == "" {
		out.DefaultPosition = "top-left"
	}
	if !slices.Contains(ValidPositions, out.DefaultPosition) {
		return out, RuleMeta{}, validationErr("body.default_position", "must be top-left, bottom-left, bottom-right, left-edge, or right-edge")
	}
	if out.DefaultAccent, err = normalizeOptionalToken(out.DefaultAccent, "body.default_accent", accentPattern.MatchString, "must be a 6-digit hex color like #f5c518"); err != nil {
		return out, RuleMeta{}, err
	}
	if out.Image, err = normalizeOptionalToken(out.Image, "body.image", IsImageRef, "must be a valid uploaded overlay image ref"); err != nil {
		return out, RuleMeta{}, err
	}
	if out.ValueImages, err = normalizeValueImages(in.ValueImages); err != nil {
		return out, RuleMeta{}, err
	}
	if err := normalizeLabelFields(&out); err != nil {
		return out, RuleMeta{}, err
	}
	meta, err := normalizeSourceFields(&out, compiler)
	if err != nil {
		return out, RuleMeta{}, err
	}
	return out, meta, nil
}

func normalizeOptionalToken(ptr *string, loc string, valid func(string) bool, detail string) (*string, error) {
	if ptr == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*ptr)
	if trimmed == "" {
		return nil, nil
	}
	if !valid(trimmed) {
		return nil, validationErr(loc, detail)
	}
	return &trimmed, nil
}

func normalizeValueImages(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return map[string]string{}, nil
	}
	if len(raw) > MaxValueImages {
		return nil, validationErr("body.value_images", fmt.Sprintf("at most %d value images are allowed", MaxValueImages))
	}
	clean := make(map[string]string, len(raw))
	for k, v := range raw {
		key, err := validateCleanText(k, "body.value_images", 1, MaxValueKeyLength)
		if err != nil {
			return nil, err
		}
		ref := strings.TrimSpace(v)
		if !IsImageRef(ref) {
			return nil, validationErr("body.value_images", fmt.Sprintf("invalid image ref for key %q", key))
		}
		if _, dup := clean[key]; dup {
			return nil, validationErr("body.value_images", fmt.Sprintf("duplicate value_images key %q", key))
		}
		clean[key] = ref
	}
	return clean, nil
}

func normalizeLabelFields(out *CustomOverlayInput) error {
	switch out.LabelMode {
	case LabelModeField:
		out.ValueField = strings.TrimSpace(strings.ToLower(out.ValueField))
		if !slices.Contains(ValidValueFields, out.ValueField) {
			return validationErr("body.value_field", "must be a supported catalog or technical field")
		}
	case LabelModeStatic:
		out.ValueField = ""
		if out.Label == "" && out.Image == nil && out.ValueImages["match"] == "" && out.Source != SourceItems {
			return validationErr("body.label", "a label, image, or value_images[\"match\"] is required when label_mode is static")
		}
	case LabelModeRank:
		out.ValueField = ""
		if out.Source == SourceAll {
			return validationErr("body.label_mode", "rank mode is not supported when source is all")
		}
	}
	return nil
}

func normalizeSourceFields(out *CustomOverlayInput, compiler RuleCompiler) (RuleMeta, error) {
	hasCol := out.CollectionID != nil && strings.TrimSpace(*out.CollectionID) != ""
	rawRule := trimmedJSON(out.QueryDefinition)

	if out.Source != SourceCollection && hasCol {
		return RuleMeta{}, validationErr("body.collection_id", "must be omitted unless source is collection")
	}
	if out.Source != SourceRule && len(rawRule) > 0 {
		return RuleMeta{}, validationErr("body.query_definition", "must be omitted unless source is rule")
	}

	switch out.Source {
	case SourceCollection:
		if !hasCol {
			return RuleMeta{}, validationErr("body.collection_id", "collection_id is required when source is collection")
		}
		cid := strings.TrimSpace(*out.CollectionID)
		out.CollectionID = &cid
		out.QueryDefinition = nil
		return RuleMeta{}, nil
	case SourceRule:
		out.CollectionID = nil
		if compiler == nil {
			return RuleMeta{}, validationErr("body.query_definition", "rule overlays are not configured on this server")
		}
		if len(rawRule) == 0 {
			return RuleMeta{}, validationErr("body.query_definition", "query_definition is required when source is rule")
		}
		normalized, meta, err := compiler.NormalizeRule(rawRule)
		if err != nil {
			return RuleMeta{}, validationErr("body.query_definition", err.Error())
		}
		if out.LabelMode == LabelModeRank && (meta.Limit == nil || *meta.Limit <= 0 || *meta.Limit > MaxRankedRuleMatches) {
			return RuleMeta{}, validationErr("body.query_definition", fmt.Sprintf("rank mode requires a limit between 1 and %d", MaxRankedRuleMatches))
		}
		out.QueryDefinition = normalized
		return meta, nil
	default:
		out.CollectionID = nil
		out.QueryDefinition = nil
		return RuleMeta{}, nil
	}
}

func trimmedJSON(raw json.RawMessage) json.RawMessage {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil
	}
	return json.RawMessage(s)
}

// ValidateItemValue normalizes an optional per-item value label.
func ValidateItemValue(value *string, location string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	cleaned, err := validateCleanText(*value, location, 0, MaxValueLength)
	if err != nil || cleaned == "" {
		return nil, err
	}
	return &cleaned, nil
}
