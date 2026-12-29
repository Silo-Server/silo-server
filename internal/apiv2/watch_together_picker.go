package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// WatchTogetherPickerService computes the "together" rows and resolves them
// to cards the caller may see.
type WatchTogetherPickerService interface {
	CheckSuggestionRoomProof(string, int, string, string) error
	RoomPicker(context.Context, string, int, string, mediacatalog.AccessFilter) (watchtogether.PickerView, error)
}
type WatchTogetherPickerInput struct {
	RoomID    string `path:"room_id"`
	RoomToken string `header:"X-Room-Token" maxLength:"4096"`
}
type WatchTogetherPickerMember struct {
	UserID          ID       `json:"user_id"`
	ProfileID       string   `json:"profile_id"`
	DisplayName     string   `json:"display_name"`
	PositionSeconds *float64 `json:"position_seconds,omitempty"`
	DurationSeconds *float64 `json:"duration_seconds,omitempty"`
}
type WatchTogetherPickerNextUp struct {
	ContentID     ID     `json:"content_id"`
	SeasonNumber  int    `json:"season_number"`
	EpisodeNumber int    `json:"episode_number"`
	Title         string `json:"title,omitempty"`
	MemberCount   int    `json:"member_count" doc:"Members whose next episode this is"`
}
type WatchTogetherPickerEntry struct {
	ResumePositionSeconds *float64                    `json:"resume_position_seconds,omitempty" doc:"Shared position on this title. An episode ready to start has no resume position."`
	Item                  CatalogItem                 `json:"item"`
	Members               []WatchTogetherPickerMember `json:"members" doc:"Members the row applies to"`
	NextUp                *WatchTogetherPickerNextUp  `json:"next_up,omitempty" doc:"For a series: the episode most members would play next"`
}
type WatchTogetherPicker struct {
	HiddenPersonal   []string                    `json:"hidden_personal,omitempty" doc:"Personal Continue Watching card IDs hidden by this profile in the party picker until new progress."`
	SharedHistory    *[]WatchTogetherPickerEntry `json:"shared_history,omitempty" doc:"Private picks from actual joint viewing, with exact episode or movie cards. Previous rosters are never included."`
	Members          []WatchTogetherRoomMember   `json:"members"`
	ContinueTogether []WatchTogetherPickerEntry  `json:"continue_together" doc:"Items two or more connected members are mid-way through, most shared first"`
	WatchlistUnion   []WatchTogetherPickerEntry  `json:"watchlist_union" doc:"Items on any connected member's watchlist, most shared first"`
}
type WatchTogetherPickerOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         WatchTogetherPicker
}

func registerWatchTogetherPicker(reg *Registry) {
	op := Operation{Operation: humaOp(http.MethodGet, Prefix+"/watch-together/rooms/{room_id}/picker", "getWatchTogetherRoomPicker", "realtime", "Read the rows the room picker leads with: what connected members are watching together and the union of their watchlists, resolved to cards the caller may see. Connected members across API servers are included."), Class: ClassProfileScoped, ServiceBacked: true}
	op.Errors = []int{409}
	Register(reg, withOrigins(op, grantedRoomMember), func(ctx context.Context, in *WatchTogetherPickerInput) (*WatchTogetherPickerOutput, error) {
		svc := reg.deps.WatchTogetherPicker
		if svc == nil {
			return nil, unavailable("watch together")
		}
		if reg.deps.CatalogAccess == nil {
			return nil, unavailable("catalog access")
		}
		user, profile, p := viewerIdentity(ctx)
		if p != nil {
			return nil, p
		}
		if err := svc.CheckSuggestionRoomProof(in.RoomID, user, profile, in.RoomToken); err != nil {
			return nil, serviceProblem(err)
		}
		filter, err := reg.deps.CatalogAccess.ContextAccessFilter(ctx, handlers.AccessFilterOptions{})
		if err != nil {
			return nil, collectionProblem(err)
		}
		view, err := svc.RoomPicker(ctx, in.RoomID, user, profile, filter)
		if err != nil {
			return nil, suggestionProblem(err)
		}
		out := &WatchTogetherPickerOutput{CacheControl: adminLogsSocketCacheControl}
		out.Body.Members = watchTogetherMembersOf(view.Members)
		sel := reg.ratingSelection(ctx)
		out.Body.HiddenPersonal = view.HiddenPersonal
		sharedHistory := watchTogetherPickerEntriesOf(view.SharedHistory, sel)
		out.Body.ContinueTogether = watchTogetherPickerEntriesOf(view.ContinueTogether, sel)
		out.Body.WatchlistUnion = watchTogetherPickerEntriesOf(view.WatchlistUnion, sel)
		ptrs := make([]*CatalogItem, 0, len(sharedHistory)+len(out.Body.ContinueTogether)+len(out.Body.WatchlistUnion))
		for i := range sharedHistory {
			ptrs = append(ptrs, &sharedHistory[i].Item)
		}
		for i := range out.Body.ContinueTogether {
			ptrs = append(ptrs, &out.Body.ContinueTogether[i].Item)
		}
		for i := range out.Body.WatchlistUnion {
			ptrs = append(ptrs, &out.Body.WatchlistUnion[i].Item)
		}
		reg.attachCustomOverlays(ctx, filter, ptrs...)
		out.Body.SharedHistory = &sharedHistory
		return out, nil
	})
}

func watchTogetherPickerEntriesOf(rows []watchtogether.PickerViewEntry, sel ratingsources.Selection) []WatchTogetherPickerEntry {
	out := make([]WatchTogetherPickerEntry, 0, len(rows))
	for _, row := range rows {
		if row.Item == nil {
			continue
		}
		entry := WatchTogetherPickerEntry{Item: withShownRatings(catalogItemCardOf(row.Item), sel), Members: make([]WatchTogetherPickerMember, 0, len(row.Members))}
		if entry.Item.Type == themeOwnerEpisode && entry.Item.PosterURL == "" {
			entry.Item.PosterURL, entry.Item.PosterThumbhash = entry.Item.SeriesPosterURL, entry.Item.SeriesPosterThumbhash
			entry.Item.PosterIsEpisodeStill = new(false)
		}
		if row.ResumePositionSeconds != nil {
			entry.ResumePositionSeconds = row.ResumePositionSeconds
			entry.Item.PositionSeconds, entry.Item.DurationSeconds = row.ResumePositionSeconds, row.DurationSeconds
		}
		for _, m := range row.Members {
			entry.Members = append(entry.Members, WatchTogetherPickerMember{UserID: IDFromInt(int64(m.UserID)), ProfileID: m.ProfileID, DisplayName: m.DisplayName, PositionSeconds: m.PositionSeconds, DurationSeconds: m.DurationSeconds})
		}
		if n := row.NextUp; n != nil {
			entry.NextUp = &WatchTogetherPickerNextUp{ContentID: ID(n.ContentID), SeasonNumber: n.SeasonNumber, EpisodeNumber: n.EpisodeNumber, Title: n.Title, MemberCount: n.MemberCount}
		}
		out = append(out, entry)
	}
	return out
}
