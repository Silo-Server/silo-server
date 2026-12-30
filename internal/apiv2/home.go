package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
)

// The home domain: the profile-scoped home page (layout, sections, cards),
// the airing calendar, and the per-profile dismissals that hide a card from
// Continue Watching or Next Up. Home is the same shape as a library page
// (library_views.go) with scope=home, so it reuses those types.

// CalendarInput is the getCalendar query: an inclusive window of the
// viewer's local days, at most 31 days wide.
type CalendarInput struct {
	Start     string `query:"start" required:"true" format:"date" doc:"First local day of the window, YYYY-MM-DD" example:"2026-01-05"`
	End       string `query:"end" required:"true" format:"date" doc:"Last local day of the window, YYYY-MM-DD; at most 30 days after start" example:"2026-01-11"`
	Filter    string `query:"filter" enum:"all,everything,following,favorites,watchlist,popular,trending" doc:"Which items to include; absent is all" example:"all"`
	Timezone  string `query:"timezone" doc:"IANA zone the days are reckoned in; absent is UTC" example:"America/New_York"`
	LibraryID ID     `query:"library_id" doc:"Restrict to one library" example:"1"`
}

// CalendarEvent is one airing or release on the calendar.
type CalendarEvent struct {
	ContentID       string   `json:"content_id" example:"episode:severance-s02e01"`
	Type            string   `json:"type" doc:"movie, episode, or season_premiere" example:"episode"`
	Title           string   `json:"title" doc:"The movie or series title" example:"Severance"`
	EpisodeTitle    *string  `json:"episode_title,omitempty"`
	SeriesID        *string  `json:"series_id,omitempty" example:"series:severance"`
	SeasonNumber    *int     `json:"season_number,omitempty" example:"2"`
	EpisodeNumber   *int     `json:"episode_number,omitempty" example:"1"`
	AirDate         string   `json:"air_date" format:"date" doc:"The source air date, YYYY-MM-DD" example:"2026-01-09"`
	AirTime         *string  `json:"air_time,omitempty" doc:"Wall-clock time in the network's zone, HH:MM" example:"21:00"`
	AirAt           *Instant `json:"air_at,omitempty" doc:"The airing as an instant, when the network's time and zone are known"`
	AirTimezone     *string  `json:"air_timezone,omitempty" doc:"The network's IANA zone" example:"America/New_York"`
	LocalAirDate    string   `json:"local_air_date" format:"date" doc:"The air date in the viewer's zone, YYYY-MM-DD; the day this event is listed under" example:"2026-01-10"`
	PosterURL       string   `json:"poster_url,omitempty" format:"uri-reference" example:"https://s3.example.test/poster.jpg"`
	PosterThumbhash string   `json:"poster_thumbhash,omitempty"`
	Watched         bool     `json:"watched" example:"false"`
	Badges          []string `json:"badges" doc:"series_premiere, season_premiere, finale; on a movie, digital or physical: the home release it is listed on. Empty, never null"`
}

// CalendarDay is one local day with its events in airing order.
type CalendarDay struct {
	Date  string          `json:"date" format:"date" doc:"YYYY-MM-DD in the viewer's zone" example:"2026-01-10"`
	Items []CalendarEvent `json:"items" doc:"Empty, never null"`
}

// Calendar is the window's days, ascending; days without events are absent.
type Calendar struct {
	Events []CalendarDay `json:"events" doc:"Empty, never null"`
}

// CalendarOutput is the getCalendar response.
type CalendarOutput struct {
	Body Calendar
}

// HomeDismissalInput names one dismissal: the home surface and the item.
type HomeDismissalInput struct {
	Surface string `path:"surface" enum:"continue_watching,next_up" doc:"The home surface the item is hidden from" example:"continue_watching"`
	ItemID  string `path:"item_id" minLength:"1" doc:"Content identifier of the card" example:"movie:heat-1995"`
}

// HomeDismissal is what a dismissal is anchored to, by surface.
type HomeDismissal struct {
	SeriesID          string   `json:"series_id,omitempty" doc:"Required for next_up: the series the episode card belongs to" example:"series:severance"`
	ProgressUpdatedAt *Instant `json:"progress_updated_at,omitempty" doc:"Required for continue_watching: the card's progress_updated_at; the dismissal holds until the item is played again. An episode dismissal drops its whole show instead, which holds until any episode of it is played again."`
}

// HomeDismissalUpsertInput is the dismissHomeItem request.
type HomeDismissalUpsertInput struct {
	HomeDismissalInput
	Body HomeDismissal
}

// HomeLayoutInput is the getHomeLayout query.
type HomeLayoutInput struct {
	// The maximum must equal handlers.MaxHomeLayoutIncludedSections, which
	// getHomeCapabilities advertises; TestHomeCapabilities pins the two.
	IncludeItems int `query:"include_items" default:"0" minimum:"0" maximum:"4" doc:"Also answer the cards of the first N sections in display order (featured sections count where they appear) in included_sections, saving a getHomeSectionItems call per row. 0 answers the layout alone. Send it only when getHomeCapabilities reports include_items_max; an older server rejects the parameter" example:"2"`
	// The maximum must equal handlers.MaxSectionItemLimitCap, which
	// getHomeCapabilities advertises as row_item_limit_max;
	// TestHomeCapabilities pins the two.
	ItemLimit int `query:"item_limit" minimum:"1" maximum:"100" doc:"Answer at most this many cards in each included section, exactly as getHomeSectionItems answers it with the same item_limit. The entries in sections keep each section's own item_limit. Absent keeps each section's own limit. Send it only when getHomeCapabilities reports row_item_limit_max; an older server rejects the parameter" example:"20"`
	ArtworkQuery
	SectionClient
}

// HomeLayout is the home page's sections in display order and, on request,
// the cards of the first of them.
type HomeLayout struct {
	Sections         []SectionLayoutEntry `json:"sections" doc:"Empty, never null"`
	IncludedSections []Section            `json:"included_sections" doc:"The first include_items sections with their cards, in display order, each exactly as getHomeSectionItems answers it for the same viewer and image_size. A section whose cards failed to load or were not ready in time is absent; fetch it with getHomeSectionItems. Empty, never null"`
}

// HomeLayoutOutput is the getHomeLayout response.
type HomeLayoutOutput struct {
	UserStateMarker string `header:"X-Silo-User-State-Marker" required:"false" doc:"Opaque process-local marker recorded before reading Home for the acting account and profile, used only for equality with the first user_state subscribed frame as a hint to keep a fresh Home read"`
	Body            HomeLayout
}

// HomeCapabilities is the getHomeCapabilities body.
type HomeCapabilities struct {
	Capability
	IncludeItemsMax     int  `json:"include_items_max,omitzero" doc:"The largest include_items getHomeLayout accepts: the layout then also answers that many first sections with their cards in included_sections. Absent when the home sections service is not configured" example:"4"`
	SectionItemLimitMax int  `json:"section_item_limit_max,omitzero" doc:"The largest item_limit listHomeSections and listLibrarySections accept: each section then answers at most that many cards. Absent when the home sections service is not configured" example:"100"`
	RowItemLimitMax     int  `json:"row_item_limit_max,omitzero" doc:"The largest item_limit getHomeSectionItems and getHomeLayout accept: the section, or each section the layout includes, then answers at most that many cards. Absent when the home sections service is not configured, and on a server whose Home row reads take no item_limit" example:"100"`
	CollectionRows      bool `json:"collection_rows,omitzero" doc:"Sections may be rows of collections (section_type collection_posters): such a section answers its cards in collections instead of items, and the section recipe gallery offers the collection_posters recipe. A client that does not show collections leaves the row out, as it leaves out any section with no items. Absent when the home sections service is not configured, and on a server that predates rows of collections" example:"true"`
	SectionTitleKeys    bool `json:"section_title_keys,omitzero" doc:"Sections, profile section settings, admin section definitions and recommendation rows carry title_key, with title_args when its message has placeholders, for titles the server writes, so a client can translate them (a few, such as an editorial row's subject title, have none; a client shows title whenever the key is absent or unknown), and profile section settings carry default_title_key and default_title_args the same way for default_title. Request Discover rows carry title_key the same way, and the section recipe gallery's presets carry display_name_key, description_short_key and description_long_key for their text; those came later, so a server that reports this flag may not send them. Informational: clients act on each key whenever it is present. Absent when the home sections service is not configured, and on a server that predates section title keys" example:"true"`
}

// HomeCapabilitiesOutput is the getHomeCapabilities response.
type HomeCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         HomeCapabilities
}

// HomeSectionsInput is the listHomeSections query.
type HomeSectionsInput struct {
	SectionItemLimitQuery
	ArtworkQuery
	SectionClient
}

// HomeSectionItemsInput is the getHomeSectionItems query.
type HomeSectionItemsInput struct {
	ID string `path:"id" minLength:"1" doc:"Section identifier from the home layout" example:"continue_watching"`
	// The maximum must equal handlers.MaxSectionItemLimitCap, which
	// getHomeCapabilities advertises as row_item_limit_max;
	// TestHomeCapabilities pins the two.
	ItemLimit int `query:"item_limit" minimum:"1" maximum:"100" doc:"Answer at most this many cards: the section's item_limit becomes the smaller of its own and this value; total_count keeps its meaning. Absent keeps the section's own limit. Send it only when getHomeCapabilities reports row_item_limit_max; an older server rejects the parameter" example:"20"`
	ArtworkQuery
	SectionClient
}

// RecipePreset is one gallery preset: a recipe plus the config it starts from.
type RecipePreset struct {
	Key              string        `json:"key" example:"new_this_week"`
	DisplayName      string        `json:"display_name" example:"New this week"`
	Icon             string        `json:"icon" example:"sparkles"`
	DescriptionShort string        `json:"description_short" example:"Items added in the last seven days"`
	DescriptionLong  string        `json:"description_long" doc:"Empty when the preset has none"`
	DefaultParams    SectionConfig `json:"default_params" doc:"The config the preset starts from; empty, never null"`
	// The keys name shared translation catalog messages whose English is the
	// matching text above. A client that has a key shows its translation and
	// otherwise the text. The text stays English in every answer.
	DisplayNameKey      string `json:"display_name_key,omitempty" doc:"Key of the shared translation catalog message whose English is display_name. A client that has the key shows its translation and otherwise display_name" example:"home.recipe.mwWeek.name"`
	DescriptionShortKey string `json:"description_short_key,omitempty" doc:"Key of the shared translation catalog message whose English is description_short, with the same fallback" example:"home.recipe.mwWeek.description"`
	DescriptionLongKey  string `json:"description_long_key,omitempty" doc:"Key of the shared translation catalog message whose English is description_long; absent when the preset has no description_long" example:"home.recipe.seAuto.details"`
}

// RecipeDefinition is one recipe as the gallery shows it.
type RecipeDefinition struct {
	Type             string         `json:"type" example:"recently_added"`
	Category         string         `json:"category" example:"library_staples"`
	Presets          []RecipePreset `json:"presets" doc:"Empty, never null"`
	AvoidDuplicates  bool           `json:"avoid_duplicates" example:"true"`
	SupportsRotation bool           `json:"supports_rotation" example:"false"`
	AdminOnly        bool           `json:"admin_only" doc:"Only an admin may add a new section of this recipe; a profile keeps and changes the ones it already has" example:"false"`
}

// RecipeCategory is one gallery category with its recipes.
type RecipeCategory struct {
	Category string             `json:"category" example:"library_staples"`
	Recipes  []RecipeDefinition `json:"recipes" doc:"Empty, never null"`
}

// RecipeCatalog is the listSectionRecipes response: the visible recipes
// grouped by category, categories in key order.
type RecipeCatalog struct {
	Categories []RecipeCategory `json:"categories" doc:"Empty, never null"`
}

// SeasonalVibe is one curated take on a holiday: a public MDBList list whose
// titles a Seasonal Picks row shows, most popular on IMDb first.
type SeasonalVibe struct {
	Key         string `json:"key" doc:"Stored in the row's vibes config; stable" example:"family"`
	Name        string `json:"name" example:"Family Halloween"`
	Title       string `json:"title" doc:"The row's title while this vibe is in season, unless the row sets its own" example:"Family Halloween"`
	Description string `json:"description" example:"Spooky fun for all ages."`
	ListURL     string `json:"list_url" format:"uri" doc:"The MDBList list behind the vibe" example:"https://mdblist.com/lists/purple_smurf/halloween-family2"`
}

// SeasonalTheme is one holiday a Seasonal Picks row can follow.
type SeasonalTheme struct {
	Key           string         `json:"key" doc:"Stored in the row's enabled_themes config; stable" example:"halloween"`
	Name          string         `json:"name" example:"Halloween"`
	When          string         `json:"when" doc:"When the holiday is in season by default, for display" example:"October"`
	Start         string         `json:"start,omitempty" doc:"First day of the default window, MM-DD. Absent when the holiday moves (Easter) or recurs weekly." example:"10-01"`
	End           string         `json:"end,omitempty" doc:"Last day of the default window, MM-DD, inclusive; before start when the window wraps across New Year" example:"10-31"`
	DatesEditable bool           `json:"dates_editable" doc:"Whether a row may set its own yearly window for this holiday in theme_dates. False for weekly themes."`
	Vibes         []SeasonalVibe `json:"vibes" doc:"The first vibe is the default; never empty"`
}

// SeasonalThemeCatalog is the listSeasonalThemes response.
type SeasonalThemeCatalog struct {
	Themes            []SeasonalTheme `json:"themes" doc:"In calendar order, for display: dated holidays by their usual start, then the weekly ones"`
	MaxCustomHolidays int             `json:"max_custom_holidays" doc:"The most custom holidays one row may define" example:"12"`
}

// SeasonalThemeCatalogOutput wraps SeasonalThemeCatalog.
type SeasonalThemeCatalogOutput struct {
	Body SeasonalThemeCatalog
}

// RecipeCatalogOutput is the listSectionRecipes response.
type RecipeCatalogOutput struct {
	Body RecipeCatalog
}

// RecipeCandidatesInput names the recipe type whose candidates are listed.
type RecipeCandidatesInput struct {
	Type string `path:"type" minLength:"1" doc:"Recipe type from the catalog" example:"custom_filter"`
}

// RecipeCandidate is one UI-pickable value for a parameterized recipe.
type RecipeCandidate struct {
	Value       string `json:"value" example:"action"`
	DisplayName string `json:"display_name" example:"Action"`
	Subtitle    string `json:"subtitle" doc:"Empty when the candidate has none"`
}

// RecipeCandidateCollection is the listSectionRecipeCandidates response, a
// bounded list.
type RecipeCandidateCollection struct {
	Candidates []RecipeCandidate `json:"candidates" doc:"Empty, never null"`
}

// RecipeCandidateCollectionOutput is the listSectionRecipeCandidates response.
type RecipeCandidateCollectionOutput struct {
	Body RecipeCandidateCollection
}

// The section's operation ids, shared with the fixture cases.
const (
	opGetCalendar                 = "getCalendar"
	opDismissHomeItem             = "dismissHomeItem"
	opUndismissHomeItem           = "undismissHomeItem"
	opGetHomeLayout               = "getHomeLayout"
	opGetHomeCapabilities         = "getHomeCapabilities"
	opListHomeSections            = "listHomeSections"
	opGetHomeSectionItems         = "getHomeSectionItems"
	opListSectionRecipes          = "listSectionRecipes"
	opListSectionRecipeCandidates = "listSectionRecipeCandidates"
	opListSeasonalThemes          = "listSeasonalThemes"
)

func registerHome(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/calendar", opGetCalendar, "home",
		"Upcoming and recent airings and releases in a window of the viewer's local days, grouped by day.")), grantedHomeRead), reg.getCalendar)

	dismiss := humaOp(http.MethodPut, Prefix+"/home/dismissals/{surface}/{item_id}", opDismissHomeItem, "home",
		"Hide a card from Continue Watching or Next Up for the acting profile; repeating it refreshes the dismissal. Dismissing an episode or series drops the whole show: every card of it leaves both rows until the profile watches it again or the dismissal is undone. Watch provider connections with dropped-show sync on, for providers that support it, send the drop to the provider.")
	dismiss.DefaultStatus = http.StatusNoContent
	dismissOp := viewerOperation(dismiss)
	dismissOp.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, withOrigins(dismissOp, grantedProfileState), reg.dismissHomeItem)

	undismiss := humaOp(http.MethodDelete, Prefix+"/home/dismissals/{surface}/{item_id}", opUndismissHomeItem, "home",
		"Show a dismissed card again; an item that was not dismissed is left as is. For an episode or series this undrops the show.")
	undismiss.DefaultStatus = http.StatusNoContent
	undismissOp := viewerOperation(undismiss)
	undismissOp.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, withOrigins(undismissOp, grantedProfileState), reg.undismissHomeItem)

	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/home/capabilities", opGetHomeCapabilities, "home",
		"The home page features this server supports, such as the cards of the first sections on getHomeLayout.")), grantedCapability), reg.getHomeCapabilities)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/home/layout", opGetHomeLayout, "home",
		"The home page's section layout for the acting profile; include_items also answers the cards of the first sections.")), grantedHomeRead), reg.getHomeLayout)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/home/sections", opListHomeSections, "home",
		"The home page's sections that have cards for the acting profile, with those cards.")), grantedHomeRead), reg.listHomeSections)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/home/sections/{id}/items", opGetHomeSectionItems, "home",
		"One section of the home page with its cards.")), grantedHomeRead), reg.getHomeSectionItems)
	// The recipe gallery is profile scoped without a required header, as
	// v1 GET /sections/recipes: the routes run viewer access but no
	// RequireProfile, so an account-scoped caller reads the static gallery.
	gallery := func(op huma.Operation) Operation {
		return Operation{Operation: op, Class: ClassProfileScoped, ProfileOptional: true, ServiceBacked: true}
	}
	Register(reg, withOrigins(gallery(humaOp(http.MethodGet, Prefix+"/sections/recipes", opListSectionRecipes, "home",
		"The section recipe gallery: every visible recipe with its presets, grouped by category.")), grantedHomeRead), reg.listSectionRecipes)
	Register(reg, withOrigins(gallery(humaOp(http.MethodGet, Prefix+"/sections/recipes/{type}/candidates", opListSectionRecipeCandidates, "home",
		"The values a parameterized recipe offers for its parameter.")), grantedHomeRead), reg.listSectionRecipeCandidates)
	Register(reg, Operation{Operation: humaOp(http.MethodGet, Prefix+"/sections/seasonal-themes", opListSeasonalThemes, "home",
		"The holidays a Seasonal Picks row can follow, with the curated vibes each offers."), Class: ClassProfileScoped, ProfileOptional: true, Origins: grantedHomeRead}, reg.listSeasonalThemes)
}

func (reg *Registry) recipes() (RecipeService, *Problem) {
	if reg.deps.Recipes == nil {
		return nil, unavailable("section recipe")
	}
	return reg.deps.Recipes, nil
}

func (reg *Registry) calendar() (CalendarService, *Problem) {
	if reg.deps.Calendar == nil {
		return nil, unavailable("calendar")
	}
	return reg.deps.Calendar, nil
}

func (reg *Registry) homeDismissals() (HomeDismissalService, *Problem) {
	if reg.deps.HomeDismissals == nil {
		return nil, unavailable("home dismissal")
	}
	return reg.deps.HomeDismissals, nil
}

func (reg *Registry) homeSections() (HomeSectionService, *Problem) {
	if reg.deps.HomeSections == nil {
		return nil, unavailable("home sections")
	}
	return reg.deps.HomeSections, nil
}

const (
	locationQueryStart    = "query.start"
	locationQueryEnd      = "query.end"
	locationQueryTimezone = "query.timezone"
	// maxCalendarWindow is v1's limit: end at most 30 days after start, so
	// a window spans at most 31 local days.
	maxCalendarWindow = 30 * 24 * time.Hour
)

func validationProblem(location, code, detail string) *Problem {
	return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
		WithErrors(ProblemError{Location: location, Code: code, Detail: detail})
}

// calendarQuery turns the validated input into the seam's query. The
// schema has already checked the date format and the filter enum.
func calendarQuery(in *CalendarInput) (handlers.CalendarQuery, *Problem) {
	start, err := time.Parse(time.DateOnly, in.Start)
	if err != nil {
		return handlers.CalendarQuery{}, validationProblem(locationQueryStart, codeInvalid, "expected a calendar date, YYYY-MM-DD")
	}
	end, err := time.Parse(time.DateOnly, in.End)
	if err != nil {
		return handlers.CalendarQuery{}, validationProblem(locationQueryEnd, codeInvalid, "expected a calendar date, YYYY-MM-DD")
	}
	if end.Before(start) {
		return handlers.CalendarQuery{}, validationProblem(locationQueryEnd, codeInvalid, "end must not be before start")
	}
	if end.Sub(start) > maxCalendarWindow {
		return handlers.CalendarQuery{}, validationProblem(locationQueryEnd, codeInvalid, "the window cannot exceed 31 days")
	}
	q := handlers.CalendarQuery{Start: start, End: end, Filter: in.Filter, Location: time.UTC}
	if q.Filter == "" {
		q.Filter = "all"
	}
	if in.Timezone != "" {
		loc, err := time.LoadLocation(in.Timezone)
		if err != nil {
			return handlers.CalendarQuery{}, validationProblem(locationQueryTimezone, codeInvalid, "expected an IANA time zone name")
		}
		q.Location = loc
	}
	if in.LibraryID != "" {
		id, err := intOfID(in.LibraryID)
		if err != nil || id <= 0 {
			return handlers.CalendarQuery{}, validationProblem(locationQueryLibraryID, codeInvalid, detailNotLibraryID)
		}
		q.LibraryID = &id
	}
	return q, nil
}

func calendarEventOf(v handlers.CalendarEventView) CalendarEvent {
	return CalendarEvent{
		ContentID: v.ContentID, Type: v.Type, Title: v.Title, EpisodeTitle: v.EpisodeTitle, SeriesID: v.SeriesID,
		SeasonNumber: v.SeasonNumber, EpisodeNumber: v.EpisodeNumber, AirDate: v.AirDate, AirTime: v.AirTime,
		AirAt: instantOfRFC3339(v.AirAt), AirTimezone: v.AirTimezone, LocalAirDate: v.LocalAirDate,
		PosterURL: v.PosterURL, PosterThumbhash: v.PosterThumbhash, Watched: v.Watched, Badges: NonNil(v.Badges),
	}
}

func (reg *Registry) getCalendar(ctx context.Context, in *CalendarInput) (*CalendarOutput, error) {
	svc, p := reg.calendar()
	if p != nil {
		return nil, p
	}
	if _, _, p := viewerIdentity(ctx); p != nil {
		return nil, p
	}
	q, p := calendarQuery(in)
	if p != nil {
		return nil, p
	}
	view, err := svc.Calendar(ctx, q, handlers.AccessFilterFromContext(ctx, ""))
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := Calendar{Events: make([]CalendarDay, 0, len(view.Events))}
	for _, day := range view.Events {
		items := make([]CalendarEvent, 0, len(day.Items))
		for _, ev := range day.Items {
			items = append(items, calendarEventOf(ev))
		}
		out.Events = append(out.Events, CalendarDay{Date: day.Date, Items: items})
	}
	return &CalendarOutput{Body: out}, nil
}

func (reg *Registry) dismissHomeItem(ctx context.Context, in *HomeDismissalUpsertInput) (*struct{}, error) {
	svc, p := reg.homeDismissals()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	if err := svc.DismissHomeItem(ctx, homeDismissalCommand(userID, profileID, in.HomeDismissalInput, in.Body)); err != nil {
		return nil, libraryProblem(err)
	}
	return nil, nil
}

// homeDismissalCommand is the dismissal of in for profileID on account
// userID.
func homeDismissalCommand(userID int, profileID string, in HomeDismissalInput, body HomeDismissal) handlers.HomeDismissalCommand {
	cmd := handlers.HomeDismissalCommand{UserID: userID, ProfileID: profileID, Surface: in.Surface, ItemID: in.ItemID, SeriesID: body.SeriesID}
	if body.ProgressUpdatedAt != nil {
		// The store compares the stamp byte-for-byte with the progress
		// row's RFC 3339 second-precision string, so the instant is
		// rendered the way the store renders it, not as a wire instant.
		cmd.ProgressUpdatedAt = body.ProgressUpdatedAt.Time.UTC().Format(time.RFC3339)
	}
	return cmd
}

func (reg *Registry) undismissHomeItem(ctx context.Context, in *HomeDismissalInput) (*struct{}, error) {
	svc, p := reg.homeDismissals()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	if err := svc.UndismissHomeItem(ctx, userID, profileID, in.Surface, in.ItemID); err != nil {
		return nil, serviceProblem(err)
	}
	return nil, nil
}

func (reg *Registry) getHomeCapabilities(_ context.Context, _ *CapabilityInput) (*HomeCapabilitiesOutput, error) {
	if reg.deps.HomeSections == nil {
		return &HomeCapabilitiesOutput{Body: HomeCapabilities{Capability: Capability{State: StateNotConfigured}}}, nil
	}
	return &HomeCapabilitiesOutput{Body: HomeCapabilities{
		Capability:          Capability{State: StateAvailable},
		IncludeItemsMax:     handlers.MaxHomeLayoutIncludedSections,
		SectionItemLimitMax: handlers.MaxSectionItemLimitCap,
		RowItemLimitMax:     handlers.MaxSectionItemLimitCap,
		SectionTitleKeys:    true,
		CollectionRows:      true,
	}}, nil
}

func (reg *Registry) getHomeLayout(ctx context.Context, in *HomeLayoutInput) (*HomeLayoutOutput, error) {
	svc, p := reg.homeSections()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	// Sampling after the read could hide a playback stop that raced a row.
	var marker string
	if in.IncludeItems > 0 && in.web() && capabilityLoginAllowed(ctx) && reg.deps.UserStateMarker != nil {
		marker = reg.deps.UserStateMarker(ctx, userID, profileID)
	}
	view, err := svc.HomeLayoutWithItems(ctx, sectionViewerCapped(ctx, in.Artwork(), in.SectionClient, in.ItemLimit), in.IncludeItems)
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := HomeLayout{Sections: sectionLayoutOf(view.Layout).Sections, IncludedSections: make([]Section, 0, len(view.IncludedSections))}
	if len(view.IncludedSections) > 0 {
		sel := reg.ratingSelection(ctx)
		for _, s := range view.IncludedSections {
			out.IncludedSections = append(out.IncludedSections, sectionOf(s, sel))
		}
		reg.attachCustomOverlaysToSections(ctx, out.IncludedSections)
	}
	return &HomeLayoutOutput{Body: out, UserStateMarker: marker}, nil
}

func (reg *Registry) listHomeSections(ctx context.Context, in *HomeSectionsInput) (*SectionCollectionOutput, error) {
	svc, p := reg.homeSections()
	if p != nil {
		return nil, p
	}
	if _, _, p := viewerIdentity(ctx); p != nil {
		return nil, p
	}
	view, err := svc.HomeSections(ctx, sectionViewerCapped(ctx, in.Artwork(), in.SectionClient, in.ItemLimit))
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := SectionCollection{Sections: make([]Section, 0, len(view.Sections))}
	sel := reg.ratingSelection(ctx)
	for _, s := range view.Sections {
		out.Sections = append(out.Sections, sectionOf(s, sel))
	}
	reg.attachCustomOverlaysToSections(ctx, out.Sections)
	return &SectionCollectionOutput{Body: out}, nil
}

func (reg *Registry) getHomeSectionItems(ctx context.Context, in *HomeSectionItemsInput) (*SectionOutput, error) {
	svc, p := reg.homeSections()
	if p != nil {
		return nil, p
	}
	if _, _, p := viewerIdentity(ctx); p != nil {
		return nil, p
	}
	view, err := svc.HomeSectionItems(ctx, in.ID, sectionViewerCapped(ctx, in.Artwork(), in.SectionClient, in.ItemLimit))
	if err != nil {
		return nil, serviceProblem(err)
	}
	sec := sectionOf(view, reg.ratingSelection(ctx))
	reg.attachCustomOverlaysFromContext(ctx, catalogItemPtrs(sec.Items)...)
	return &SectionOutput{Body: sec}, nil
}

// recipeDefaultConfigOf decodes a recipe's raw config document; anything that is
// not a JSON object (including null and empty) is the empty bag.
func recipeDefaultConfigOf(raw json.RawMessage) SectionConfig {
	out := SectionConfig{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out == nil {
		out = SectionConfig{}
	}
	return out
}

func recipeDefinitionOf(def recipes.RecipeDefinition) RecipeDefinition {
	presets := make([]RecipePreset, 0, len(def.Presets))
	for _, p := range def.Presets {
		text := recipes.PresetTextKeys(p)
		presets = append(presets, RecipePreset{Key: p.Key, DisplayName: p.DisplayName, Icon: p.Icon, DescriptionShort: p.DescriptionShort, DescriptionLong: p.DescriptionLong, DefaultParams: recipeDefaultConfigOf(p.DefaultParams),
			DisplayNameKey: text.DisplayName, DescriptionShortKey: text.DescriptionShort, DescriptionLongKey: text.DescriptionLong})
	}
	return RecipeDefinition{Type: def.Type, Category: string(def.Category), Presets: presets, AvoidDuplicates: def.AvoidDuplicates, SupportsRotation: def.SupportsRotation, AdminOnly: def.AdminOnly}
}

func (reg *Registry) listSectionRecipes(ctx context.Context, _ *struct{}) (*RecipeCatalogOutput, error) {
	svc, p := reg.recipes()
	if p != nil {
		return nil, p
	}
	if claimsFrom(ctx) == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	out := RecipeCatalog{Categories: []RecipeCategory{}}
	for _, cat := range svc.Recipes(ctx) {
		defs := make([]RecipeDefinition, 0, len(cat.Recipes))
		for _, def := range cat.Recipes {
			defs = append(defs, recipeDefinitionOf(def))
		}
		out.Categories = append(out.Categories, RecipeCategory{Category: cat.Category, Recipes: defs})
	}
	return &RecipeCatalogOutput{Body: out}, nil
}

func (reg *Registry) listSeasonalThemes(ctx context.Context, _ *struct{}) (*SeasonalThemeCatalogOutput, error) {
	if claimsFrom(ctx) == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	out := SeasonalThemeCatalog{Themes: []SeasonalTheme{}, MaxCustomHolidays: recipes.MaxSeasonalCustomHolidays}
	themes := reg.deps.SeasonalThemes
	if themes == nil {
		themes = recipes.SeasonalThemes
	}
	for _, theme := range themes {
		if theme.Hidden {
			continue
		}
		vibes := make([]SeasonalVibe, 0, len(theme.Vibes))
		for _, v := range theme.Vibes {
			vibes = append(vibes, SeasonalVibe{Key: v.Key, Name: v.Name, Title: v.Title, Description: v.Description, ListURL: v.ListURL})
		}
		out.Themes = append(out.Themes, SeasonalTheme{
			Key: theme.Key, Name: theme.Name, When: theme.When,
			Start: theme.Start, End: theme.End, DatesEditable: !theme.Weekly,
			Vibes: vibes,
		})
	}
	return &SeasonalThemeCatalogOutput{Body: out}, nil
}

func (reg *Registry) listSectionRecipeCandidates(ctx context.Context, in *RecipeCandidatesInput) (*RecipeCandidateCollectionOutput, error) {
	svc, p := reg.recipes()
	if p != nil {
		return nil, p
	}
	if claimsFrom(ctx) == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	cands, err := svc.RecipeCandidates(ctx, in.Type)
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := RecipeCandidateCollection{Candidates: make([]RecipeCandidate, 0, len(cands))}
	for _, c := range cands {
		out.Candidates = append(out.Candidates, RecipeCandidate{Value: c.Value, DisplayName: c.DisplayName, Subtitle: c.Subtitle})
	}
	return &RecipeCandidateCollectionOutput{Body: out}, nil
}
