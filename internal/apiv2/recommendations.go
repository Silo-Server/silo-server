package apiv2

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/recommendations"
)

// The recommendations domain: the profile-scoped personalised reads the
// Discover and For You pages draw on. Every recommended item is the shared
// CatalogItem card, rendered by the same seam the discover page uses, so a
// plain list (popular, recently added, because-you-watched) is a
// CatalogItemCollection and a grouped read is a list of RecommendationRow.
// The engine's score and reason members of v1 are not carried: no client
// reads them, and a card already says what the row is for.

// RecommendationRow is one recommendation row with its cards.
type RecommendationRow struct {
	Type  string `json:"type" doc:"Row type: cluster, similar_users_liked, popular, recently_added, top_rated, genre_sampler" example:"cluster"`
	Title string `json:"title" doc:"Display label" example:"Because you enjoy Crime"`
	SectionTitleKey
	Kind  string        `json:"kind,omitempty" doc:"Section kind for getRecommendationSection; absent when the row has no dedicated page" example:"cluster"`
	Key   string        `json:"key,omitempty" doc:"Section key paired with kind (cluster index or genre name)" example:"0"`
	Items []CatalogItem `json:"items" doc:"Empty, never null"`
}

// RecommendationRowOutput is a single-row response.
type RecommendationRowOutput struct {
	Body RecommendationRow
}

// RecommendationRowCollection is a list of rows.
type RecommendationRowCollection struct {
	Collection[RecommendationRow]
}

// RecommendationRowCollectionOutput is a multi-row response.
type RecommendationRowCollectionOutput struct {
	Body RecommendationRowCollection
}

// DiscoverInput is the getDiscover request.
type DiscoverInput struct {
	ArtworkQuery
	// The viewer gate already documents these headers.
	Authorization string `header:"Authorization" hidden:"true"`
	ProfileToken  string `header:"X-Profile-Token" hidden:"true"`
}

// RecommendationLimitParam is the page size of a recommendation list.

type RecommendationLimitParam struct {
	Limit int `query:"limit" minimum:"1" maximum:"50" default:"20" doc:"Cards to answer; default 20, maximum 50" example:"20"`
}

// BecauseWatchedInput is the listBecauseWatched request.
type BecauseWatchedInput struct {
	ItemID string `path:"item_id" minLength:"1" doc:"The watched item recommendations are drawn from" example:"movie:heat-1995"`
	RecommendationLimitParam
	ArtworkQuery
}

// ForYouInput is the getForYouMain and listForYouRows query.
type ForYouInput struct {
	RecommendationLimitParam
	ArtworkQuery
}

// PopularInput is the listPopular query.
type PopularInput struct {
	Days int `query:"days" minimum:"1" default:"30" doc:"Window in days; default 30" example:"30"`
	RecommendationLimitParam
	ArtworkQuery
}

// RecentlyAddedInput is the listRecentlyAdded query.
type RecentlyAddedInput struct {
	Days int `query:"days" minimum:"1" default:"14" doc:"Window in days; default 14" example:"14"`
	RecommendationLimitParam
	ArtworkQuery
}

// RecommendationSectionInput is the getRecommendationSection request.
type RecommendationSectionInput struct {
	Kind  string `path:"kind" enum:"for-you-main,cluster,similar-users,popular,recently-added,top-rated,genre" doc:"Section kind, as a discover row's kind names it" example:"genre"`
	Key   string `query:"key" doc:"Section key: the cluster index of a cluster section or the genre name of a genre section" example:"Crime"`
	Limit int    `query:"limit" minimum:"1" maximum:"60" default:"60" doc:"Cards to answer; default and maximum 60" example:"60"`
	ArtworkQuery
}

// SimilarInput is the listSimilar request.
type SimilarInput struct {
	ItemID string `path:"item_id" minLength:"1" doc:"The item similar items are drawn from" example:"movie:heat-1995"`
	RecommendationLimitParam
	ArtworkQuery
}

// SimilarUsersInput is the listSimilarUsersLiked query.
type SimilarUsersInput struct {
	RecommendationLimitParam
	ArtworkQuery
}

// TasteProfile is the acting profile's taste summary; empty members, not
// an error, until the engine has computed one.
type TasteProfile struct {
	TopGenres         []string       `json:"top_genres" doc:"Strongest genres, best first; empty, never null"`
	FavoriteDirectors []string       `json:"favorite_directors" doc:"Empty, never null"`
	SignalCounts      map[string]int `json:"signal_counts" doc:"How many signals of each kind (rated, favorited, watched, …) fed the profile; empty, never null"`
	UpdatedAt         *Instant       `json:"updated_at,omitempty" doc:"When the profile was last computed; absent until it has been"`
}

// TasteProfileOutput is the getTasteProfile response.
type TasteProfileOutput struct {
	Body TasteProfile
}

// TasteSeedItemsInput is the listTasteSeedItems query.
type TasteSeedItemsInput struct {
	Limit  int    `query:"limit" minimum:"1" maximum:"60" default:"30" doc:"Cards per page; default 30, maximum 60" example:"30"`
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor" example:"eyJvIjozMH0"`
	ArtworkQuery
}

// TasteSeedSubmission is the createTasteSeed body: the items the profile
// picked in the taste-seeding picker.
type TasteSeedSubmission struct {
	ItemIDs []string `json:"item_ids" minItems:"1" maxItems:"200" doc:"Picked catalog identifiers; each is recorded as a favorite" example:"[\"movie:heat-1995\"]"`
}

// TasteSeedSubmitInput is the createTasteSeed request.
type TasteSeedSubmitInput struct {
	Body TasteSeedSubmission
}

// TasteSeedResult reports a taste-seed submission.
type TasteSeedResult struct {
	Added int `json:"added" doc:"Picks recorded as favorites by this submission" example:"3"`
}

// TasteSeedResultOutput is the createTasteSeed response.
type TasteSeedResultOutput struct {
	Body TasteSeedResult
}

// WatchTonightInput is the getWatchTonight query.
type WatchTonightInput struct {
	Limit int `query:"limit" minimum:"1" maximum:"20" default:"5" doc:"Cards to answer; default 5, maximum 20" example:"5"`
	ArtworkQuery
}

// WatchTonightItem is one Watch Tonight card: the shared card plus where
// it came from.
type WatchTonightItem struct {
	CatalogItem
	WatchTonightSource string `json:"watch_tonight_source" enum:"continue_watching,next_up,recommendation" doc:"Which pool the card came from" example:"recommendation"`
}

// WatchTonight is the merged Watch Tonight list.
type WatchTonight struct {
	Items  []WatchTonightItem `json:"items" doc:"Best first; empty, never null"`
	IsCold bool               `json:"is_cold" doc:"True when the profile has no taste profile and nothing in progress, so the list is a generic fallback" example:"false"`
}

// WatchTonightOutput is the getWatchTonight response.
type WatchTonightOutput struct {
	Body WatchTonight
}

// WatchTonightCardsInput is the listWatchTonightCards query.
type WatchTonightCardsInput struct {
	Mode       string   `query:"mode" required:"true" enum:"continue,discover" doc:"continue answers in-progress and next-up cards; discover answers taste candidates" example:"discover"`
	Genres     []string `query:"genres,explode" maxItems:"18" doc:"Discover-mode genre filter, repeated (genres=Crime&genres=Thriller); each must be a known genre" example:"Crime"`
	ExcludeIDs []string `query:"exclude_ids,explode" maxItems:"200" doc:"Catalog identifiers already swiped, repeated (exclude_ids=a&exclude_ids=b)" example:"movie:heat-1995"`
	Limit      int      `query:"limit" minimum:"1" maximum:"20" default:"12" doc:"Cards per page; default 12, maximum 20" example:"12"`
	ArtworkQuery
}

// WatchTonightCastMember is one cast member on a swipe card.
type WatchTonightCastMember struct {
	Name      string `json:"name" example:"Al Pacino"`
	Character string `json:"character,omitempty" example:"Lt. Vincent Hanna"`
	PhotoURL  string `json:"photo_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived"`
}

// WatchTonightCard is one swipe card: the shared card with its source and
// the cast for the card back.
type WatchTonightCard struct {
	CatalogItem
	WatchTonightSource string                   `json:"watch_tonight_source" enum:"continue_watching,next_up,recommendation" doc:"Which pool the card came from" example:"recommendation"`
	Cast               []WatchTonightCastMember `json:"cast" doc:"Up to four cast members; empty, never null"`
}

// WatchTonightCardPage is one page of swipe cards. Paging is by exclusion,
// not cursor: the client passes the identifiers it has swiped as
// exclude_ids, so has_more is a plain flag.
type WatchTonightCardPage struct {
	Items         []WatchTonightCard `json:"items" doc:"Empty, never null"`
	HasMore       bool               `json:"has_more" doc:"Whether eligible cards remain beyond this page; paging_limited may require restarting the swipe session" example:"true"`
	PagingLimited bool               `json:"paging_limited" doc:"True when eligible cards remain but the 200-card exclusion budget is full; restart with no exclusions" example:"false"`
	IsCold        bool               `json:"is_cold" doc:"True when the cards are a generic fallback rather than taste-driven" example:"false"`
}

// WatchTonightCardPageOutput is the listWatchTonightCards response.
type WatchTonightCardPageOutput struct {
	Body WatchTonightCardPage
}

const (
	watchTonightExclusionLimit = 200
	opListTasteSeedItems       = "listTasteSeedItems"
)

func registerRecommendations(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/because-watched/{item_id}", "listBecauseWatched", "recommendations",
		"Cards recommended because the acting profile watched the item, minus what it has watched or rated.")), grantedRecommendRead), reg.listBecauseWatched)
	discover := withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/discover", "getDiscover", "recommendations",
		"The Discover page: the acting profile's recommendation rows with their cards, blended with upcoming airings.")), grantedRecommendRead)
	Register(reg, discover, reg.getDiscover)
	if op := registeredOperation(reg.api.OpenAPI(), discover); op != nil {
		for _, code := range []string{"429", "500", "503"} {
			if response := op.Responses[code]; response != nil {
				if response.Headers == nil {
					response.Headers = map[string]*huma.Header{}
				}
				response.Headers[discoverScopeHeader] = &huma.Header{Schema: &huma.Schema{Type: huma.TypeString},
					Description: "Present only after resolving the viewer policy. Compare with the last successful Discover response."}
			}
		}
	}
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/for-you/main", "getForYouMain", "recommendations",
		"The acting profile's main For You row; empty until the engine has a profile for it.")), grantedRecommendRead), reg.getForYouMain)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/for-you/rows", "listForYouRows", "recommendations",
		"The acting profile's For You rows, one per taste cluster.")), grantedRecommendRead), reg.listForYouRows)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/popular", "listPopular", "recommendations",
		"The server's most played items over the window, minus what the acting profile has watched or marked Not interested.")), grantedRecommendRead), reg.listPopular)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/recently-added", "listRecentlyAdded", "recommendations",
		"Items added over the window, minus what the acting profile has watched or marked Not interested.")), grantedRecommendRead), reg.listRecentlyAdded)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/section/{kind}", "getRecommendationSection", "recommendations",
		"One recommendation row in full, for a dedicated see-all page; empty when the profile has no such row.")), grantedRecommendRead), reg.getRecommendationSection)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/similar/{item_id}", "listSimilar", "recommendations",
		"Cards similar to the item by content; personalised only by the acting profile's access and by leaving out the titles it marked Not interested.")), grantedRecommendRead), reg.listSimilar)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/similar-users", "listSimilarUsersLiked", "recommendations",
		"Cards profiles with similar taste liked.")), grantedRecommendRead), reg.listSimilarUsersLiked)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/taste-profile", "getTasteProfile", "recommendations",
		"The acting profile's taste summary; empty members until the engine has computed one.")), grantedRecommendRead), reg.getTasteProfile)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/taste-seed/items", opListTasteSeedItems, "recommendations",
		"A page of cards for the taste-seeding picker, most recognizable first.")), grantedRecommendRead), func(ctx context.Context, in *TasteSeedItemsInput) (*CatalogItemCollectionOutput, error) {
		return reg.listTasteSeedItems(ctx, cursors, in)
	})
	Register(reg, Operation{
		Operation: humaOp(http.MethodPost, Prefix+"/recommendations/taste-seed", "createTasteSeed", "recommendations",
			"Record the picked items as the acting profile's favorites and queue a taste-profile refresh."),
		// Favorites converge and retries report 0 added, but a crash after
		// insertion can lose the separate refresh dispatch.
		Class:          ClassProfileScoped,
		RetrySafety:    RetrySafetyNonRetryable,
		DemoRestricted: true,
		ServiceBacked:  true,
		Origins:        grantedRefusedTasteSeed,
	}, reg.createTasteSeed)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/watch-tonight", "getWatchTonight", "recommendations",
		"The acting profile's Watch Tonight list: in-progress and next-up items merged with taste candidates, best first.")), grantedRecommendRead), reg.getWatchTonight)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/recommendations/watch-tonight/cards", "listWatchTonightCards", "recommendations",
		"A page of Watch Tonight swipe cards with cast, in continue or discover mode, minus the identifiers already swiped.")), grantedRecommendRead), reg.listWatchTonightCards)
}

func (reg *Registry) recommendationsService() (RecommendationService, *Problem) {
	if reg.deps.Recommendations == nil {
		return nil, unavailable("recommendations")
	}
	return reg.deps.Recommendations, nil
}

// recommendationRowOf renders a discover row; the cards are the shared
// section card.
func recommendationRowOf(v handlers.DiscoverRowView, sel ratingsources.Selection) RecommendationRow {
	return recommendationRow(v.Type, v.Label, v.SectionKind, v.SectionKey, v.Items, sel)
}

// recommendationRow renders a recommendation row, keying its title when the
// server worded it.
func recommendationRow(rowType, label, kind, key string, items []handlers.SectionItemView, sel ratingsources.Selection) RecommendationRow {
	return RecommendationRow{
		Type:            rowType,
		Title:           label,
		SectionTitleKey: sectionTitleKeyOf(recommendations.ForYouRow{Type: rowType, Label: label}.TitleKey()),
		Kind:            kind,
		Key:             key,
		Items:           catalogItemsOfSection(items, sel),
	}
}

func catalogItemsOfSection(views []handlers.SectionItemView, sel ratingsources.Selection) []CatalogItem {
	items := make([]CatalogItem, 0, len(views))
	for _, v := range views {
		items = append(items, catalogItemOfSection(v, sel))
	}
	return items
}

func (reg *Registry) recommendationCards(ctx context.Context, fetch func(svc RecommendationService, userID int, profileID string) ([]handlers.SectionItemView, error)) (*CatalogItemCollectionOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	views, err := fetch(svc, userID, profileID)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items := catalogItemsOfSection(views, reg.ratingSelection(ctx))
	reg.attachCustomOverlaysFromContext(ctx, catalogItemPtrs(items)...)
	return &CatalogItemCollectionOutput{Body: CatalogItemCollection{Collection: NewCollection(items)}}, nil
}

func (reg *Registry) listBecauseWatched(ctx context.Context, in *BecauseWatchedInput) (*CatalogItemCollectionOutput, error) {
	return reg.recommendationCards(ctx, func(svc RecommendationService, userID int, profileID string) ([]handlers.SectionItemView, error) {
		return svc.BecauseWatchedCards(ctx, userID, profileID, in.ItemID, in.Limit, recommendationFilter(ctx, in.ArtworkQuery))
	})
}

func (reg *Registry) listPopular(ctx context.Context, in *PopularInput) (*CatalogItemCollectionOutput, error) {
	return reg.recommendationCards(ctx, func(svc RecommendationService, userID int, profileID string) ([]handlers.SectionItemView, error) {
		return svc.PopularCards(ctx, userID, profileID, in.Days, in.Limit, recommendationFilter(ctx, in.ArtworkQuery))
	})
}

func (reg *Registry) listRecentlyAdded(ctx context.Context, in *RecentlyAddedInput) (*CatalogItemCollectionOutput, error) {
	return reg.recommendationCards(ctx, func(svc RecommendationService, userID int, profileID string) ([]handlers.SectionItemView, error) {
		return svc.RecentlyAddedCards(ctx, userID, profileID, in.Days, in.Limit, recommendationFilter(ctx, in.ArtworkQuery))
	})
}

func (reg *Registry) getForYouMain(ctx context.Context, in *ForYouInput) (*RecommendationRowOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	row, err := svc.ForYouMainCards(ctx, userID, profileID, in.Limit, recommendationFilter(ctx, in.ArtworkQuery))
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := recommendationRowOf(row, reg.ratingSelection(ctx))
	reg.attachCustomOverlaysFromContext(ctx, catalogItemPtrs(out.Items)...)
	return &RecommendationRowOutput{Body: out}, nil
}

func (reg *Registry) recommendationRows(ctx context.Context, fetch func(svc RecommendationService, userID int, profileID string) ([]handlers.DiscoverRowView, error)) (*RecommendationRowCollectionOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	views, err := fetch(svc, userID, profileID)
	if err != nil {
		return nil, serviceProblem(err)
	}
	rows := make([]RecommendationRow, 0, len(views))
	sel := reg.ratingSelection(ctx)
	for _, v := range views {
		rows = append(rows, recommendationRowOf(v, sel))
	}
	reg.attachCustomOverlaysToRecommendationRows(ctx, rows)
	return &RecommendationRowCollectionOutput{Body: RecommendationRowCollection{Collection: NewCollection(rows)}}, nil
}

func (reg *Registry) listForYouRows(ctx context.Context, in *ForYouInput) (*RecommendationRowCollectionOutput, error) {
	return reg.recommendationRows(ctx, func(svc RecommendationService, userID int, profileID string) ([]handlers.DiscoverRowView, error) {
		return svc.ForYouRowCards(ctx, userID, profileID, in.Limit, recommendationFilter(ctx, in.ArtworkQuery))
	})
}

const discoverScopeHeader = "X-Silo-Discover-Scope"

// DiscoverOutput binds a successful page to the viewer policy resolved for that read.
type DiscoverOutput struct {
	Scope string `header:"X-Silo-Discover-Scope" doc:"Opaque viewer policy marker. Only a matching nonempty marker on a transient error permits keeping previously displayed rows."`
	Body  RecommendationRowCollection
}

// A failed request can confirm the last page only after a complete scope
// resolution. Use the same access fields as the events socket, but keep the
// underlying policy private and separate this value from pagination cursors.
func (reg *Registry) discoverScope(ctx context.Context) string {
	scope, ok := scopeFrom(ctx)
	if !ok || scope.PreferencesDegraded || !scope.ProfileVerified || len(reg.deps.CursorSecret) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, reg.deps.CursorSecret)
	mac.Write([]byte("discover-scope-v1\x00"))
	if err := json.NewEncoder(mac).Encode(scope); err != nil {
		return ""
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// A profile can change while Discover is loading. Only confirm cached rows
// when a fresh resolution after the failure still matches the initial policy.
func (reg *Registry) confirmDiscoverScope(ctx context.Context, in *DiscoverInput, initial string) bool {
	claims := claimsFrom(ctx)
	profileID := profileFrom(ctx)
	if initial == "" || claims == nil || profileID == "" {
		return false
	}
	current, err := reg.deps.ViewerAccess.ResolveCurrent(ctx, access.ResolveInput{
		UserID: claims.UserID, ProfileID: profileID, SessionID: claims.SessionID,
		ProfileToken: in.ProfileToken, SkipPINVerification: claims.SkipsProfilePIN(),
	})
	if err != nil || reg.discoverScope(access.SetScope(ctx, current)) != initial {
		return false
	}
	// The resolver can reuse the last known allowance. Check the setting
	// directly only when retaining rows depends on that allowance.
	if current.AllowUnratedContent && access.HasCeiling(current.MaxContentRating) {
		if reg.deps.CatalogSettings == nil {
			return false
		}
		value, readErr := reg.deps.CatalogSettings.Get(ctx, config.AccessUnratedContentSettingKey)
		if readErr != nil || !strings.EqualFold(strings.TrimSpace(value), config.AccessUnratedContentAllow) {
			return false
		}
	}
	return reg.deps.Auth.RevalidateCurrent(ctx, in.Authorization, claims, http.MethodGet, Prefix+"/recommendations/discover") == nil
}

func (reg *Registry) getDiscover(ctx context.Context, in *DiscoverInput) (*DiscoverOutput, error) {
	scope := reg.discoverScope(ctx)
	rows, err := reg.recommendationRows(ctx, func(svc RecommendationService, userID int, profileID string) ([]handlers.DiscoverRowView, error) {
		view, err := svc.Discover(ctx, userID, profileID, recommendationFilter(ctx, in.ArtworkQuery))
		if err != nil {
			return nil, err
		}
		return view.Rows, nil
	})
	if err != nil {
		var problem *Problem
		if errors.As(err, &problem) && (problem.Status == http.StatusTooManyRequests || problem.Status >= 500) &&
			reg.confirmDiscoverScope(ctx, in, scope) {
			response := *problem
			response.headers = problem.GetHeaders().Clone()
			response.headers.Set(discoverScopeHeader, scope)
			return nil, &response
		}
		return nil, err
	}
	return &DiscoverOutput{Scope: scope, Body: rows.Body}, nil
}

func (reg *Registry) getRecommendationSection(ctx context.Context, in *RecommendationSectionInput) (*RecommendationRowOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	if in.Key == "" && (in.Kind == recommendations.SectionKindCluster || in.Kind == recommendations.SectionKindGenre) {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: "query.key", Code: codeRequired, Detail: "a " + in.Kind + " section needs a key"})
	}
	if detail := invalidSectionKey(in.Kind, in.Key); detail != "" {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: "query.key", Code: codeInvalid, Detail: detail})
	}
	view, err := svc.Section(ctx, userID, profileID, in.Kind, in.Key, in.Limit, recommendationFilter(ctx, in.ArtworkQuery))
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := recommendationRow(view.Type, view.Label, view.Kind, view.Key, view.Items, reg.ratingSelection(ctx))
	reg.attachCustomOverlaysFromContext(ctx, catalogItemPtrs(out.Items)...)
	return &RecommendationRowOutput{Body: out}, nil
}

// invalidSectionKey explains why key cannot name a section of kind, or is
// empty when it can: a cluster section's key is its index, and a genre
// section's key is the genre's name as text.
func invalidSectionKey(kind, key string) string {
	switch kind {
	case recommendations.SectionKindCluster:
		if idx, err := strconv.Atoi(key); err != nil || idx < 0 {
			return "a cluster section's key is its index, a whole number from 0"
		}
	case recommendations.SectionKindGenre:
		if !utf8.ValidString(key) || strings.ContainsRune(key, 0) {
			return "a genre section's key is the genre's name"
		}
	}
	return ""
}

func (reg *Registry) listSimilar(ctx context.Context, in *SimilarInput) (*CatalogItemCollectionOutput, error) {
	return reg.recommendationCards(ctx, func(svc RecommendationService, userID int, profileID string) ([]handlers.SectionItemView, error) {
		return svc.SimilarCards(ctx, userID, profileID, in.ItemID, in.Limit, recommendationFilter(ctx, in.ArtworkQuery))
	})
}

func (reg *Registry) listSimilarUsersLiked(ctx context.Context, in *SimilarUsersInput) (*CatalogItemCollectionOutput, error) {
	return reg.recommendationCards(ctx, func(svc RecommendationService, userID int, profileID string) ([]handlers.SectionItemView, error) {
		return svc.SimilarUsersCards(ctx, userID, profileID, in.Limit, recommendationFilter(ctx, in.ArtworkQuery))
	})
}

func (reg *Registry) getTasteProfile(ctx context.Context, _ *struct{}) (*TasteProfileOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	summary := svc.TasteProfile(ctx, userID, profileID, handlers.AccessFilterFromContext(ctx, ""))
	counts := summary.SignalCounts
	if counts == nil {
		counts = map[string]int{}
	}
	return &TasteProfileOutput{Body: TasteProfile{
		TopGenres:         NonNil(summary.TopGenres),
		FavoriteDirectors: NonNil(summary.FavoriteDirectors),
		SignalCounts:      counts,
		UpdatedAt:         instantOfStamp(summary.UpdatedAt),
	}}, nil
}

func (reg *Registry) listTasteSeedItems(ctx context.Context, cursors *Cursors, in *TasteSeedItemsInput) (*CatalogItemCollectionOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	scope := CursorScope{
		OperationID: opListTasteSeedItems,
		Security:    strconv.Itoa(userID) + "/" + profileID + "/" + viewerScopeDigest(ctx),
		Sort:        "engagement",
		Tiebreaker:  "engagement",
	}
	offset, p := decodeOffset(cursors, scope, in.Cursor)
	if p != nil {
		return nil, p
	}
	views, candidates, err := svc.TasteSeedItems(ctx, userID, profileID, recommendationFilter(ctx, in.ArtworkQuery), in.Limit, offset)
	if err != nil {
		return nil, serviceProblem(err)
	}
	// v1 offers a next page whenever the candidate window was full, before
	// hydration dropped anything; the cursor carries that same offset.
	next := ""
	if candidates == in.Limit {
		next, err = cursors.Encode(scope, offsetPosition{Offset: offset + in.Limit})
		if err != nil {
			return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
		}
	}
	items := catalogItemsOfSection(views, reg.ratingSelection(ctx))
	reg.attachCustomOverlaysFromContext(ctx, catalogItemPtrs(items)...)
	return &CatalogItemCollectionOutput{Body: CatalogItemCollection{Collection: Paginated(items, next)}}, nil
}

func (reg *Registry) createTasteSeed(ctx context.Context, in *TasteSeedSubmitInput) (*TasteSeedResultOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	for i, id := range in.Body.ItemIDs {
		if strings.TrimSpace(id) == "" {
			return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationBody + ".item_ids[" + strconv.Itoa(i) + "]", Code: codeInvalid, Detail: "empty identifier"})
		}
	}
	added, err := svc.SubmitTasteSeed(ctx, userID, profileID, in.Body.ItemIDs, handlers.AccessFilterFromContext(ctx, ""))
	if err != nil {
		// The seam answers 503 when the user store is not wired, the
		// same fail-closed dependency answer a missing service gets.
		var apiErr *handlers.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusServiceUnavailable {
			return nil, unavailable("user store")
		}
		return nil, serviceProblem(err)
	}
	return &TasteSeedResultOutput{Body: TasteSeedResult{Added: added}}, nil
}

func (reg *Registry) getWatchTonight(ctx context.Context, in *WatchTonightInput) (*WatchTonightOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	view, err := svc.WatchTonight(ctx, userID, profileID, recommendationFilter(ctx, in.ArtworkQuery), in.Limit)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items := make([]WatchTonightItem, 0, len(view.Items))
	sel := reg.ratingSelection(ctx)
	for _, v := range view.Items {
		items = append(items, WatchTonightItem{CatalogItem: catalogItemOfSection(v.Card(), sel), WatchTonightSource: v.WatchTonightSource})
	}
	ptrs := make([]*CatalogItem, len(items))
	for i := range items {
		ptrs[i] = &items[i].CatalogItem
	}
	reg.attachCustomOverlaysFromContext(ctx, ptrs...)
	return &WatchTonightOutput{Body: WatchTonight{Items: items, IsCold: view.IsCold}}, nil
}

func (reg *Registry) listWatchTonightCards(ctx context.Context, in *WatchTonightCardsInput) (*WatchTonightCardPageOutput, error) {
	svc, p := reg.recommendationsService()
	if p != nil {
		return nil, p
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	genres, p := watchTonightGenres(in.Genres)
	if p != nil {
		return nil, p
	}
	var excludeIDs map[string]struct{}
	for _, id := range in.ExcludeIDs {
		if id = strings.TrimSpace(id); id != "" {
			if excludeIDs == nil {
				excludeIDs = map[string]struct{}{}
			}
			excludeIDs[id] = struct{}{}
		}
	}
	view, err := svc.WatchTonightCards(ctx, userID, profileID, recommendationFilter(ctx, in.ArtworkQuery), in.Mode, genres, excludeIDs, in.Limit)
	if err != nil {
		return nil, serviceProblem(err)
	}
	remaining := max(0, watchTonightExclusionLimit-len(excludeIDs))
	if len(view.Cards) > remaining {
		view.Cards = view.Cards[:remaining]
		view.HasMore = true
	}
	pagingLimited := view.HasMore && len(view.Cards) >= remaining
	items := make([]WatchTonightCard, 0, len(view.Cards))
	sel := reg.ratingSelection(ctx)
	for _, c := range view.Cards {
		cast := make([]WatchTonightCastMember, 0, len(c.Cast))
		for _, m := range c.Cast {
			cast = append(cast, WatchTonightCastMember{Name: m.Name, Character: m.Character, PhotoURL: m.PhotoURL})
		}
		items = append(items, WatchTonightCard{CatalogItem: catalogItemOfSection(c.Card(), sel), WatchTonightSource: c.WatchTonightSource, Cast: cast})
	}
	ptrs := make([]*CatalogItem, len(items))
	for i := range items {
		ptrs[i] = &items[i].CatalogItem
	}
	reg.attachCustomOverlaysFromContext(ctx, ptrs...)
	return &WatchTonightCardPageOutput{Body: WatchTonightCardPage{Items: items, HasMore: view.HasMore, PagingLimited: pagingLimited, IsCold: view.IsCold}}, nil
}

// watchTonightGenres validates the genre filter against the seam's known
// set, answering the deduplicated list in request order. v1 silently
// dropped an unknown genre; v2 names it.
func watchTonightGenres(raw []string) ([]string, *Problem) {
	if len(raw) == 0 {
		return nil, nil
	}
	known := make(map[string]struct{}, len(handlers.KnownWatchTonightGenres))
	for _, g := range handlers.KnownWatchTonightGenres {
		known[g] = struct{}{}
	}
	seen := make(map[string]struct{}, len(raw))
	genres := make([]string, 0, len(raw))
	for i, g := range raw {
		g = strings.TrimSpace(g)
		if _, ok := known[g]; !ok {
			return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: "query.genres[" + strconv.Itoa(i) + "]", Code: codeInvalid, Detail: "not a known genre"})
		}
		if _, dup := seen[g]; dup {
			continue
		}
		seen[g] = struct{}{}
		genres = append(genres, g)
	}
	return genres, nil
}

// recommendationFilter is the viewer filter a recommendation read resolves
// under, carrying the request's artwork sizes.
func recommendationFilter(ctx context.Context, q ArtworkQuery) catalogsvc.AccessFilter {
	filter := handlers.AccessFilterFromContext(ctx, "")
	art := q.Artwork()
	filter.ImageSize, filter.ImageWidths = art.Size, art.Widths
	return filter
}
