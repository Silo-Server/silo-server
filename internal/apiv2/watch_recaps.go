package apiv2

import (
	"context"
	"errors"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/imagesize"
)

const (
	opGetWatchCompanion          = "getWatchCompanion"
	opListWatchCompanionEarlier  = "listWatchCompanionEarlier"
	opRequestWatchCompanionRecap = "requestWatchCompanionRecap"

	reasonRefusedRecap = "refused by decision: a recap spends the server's AI budget and writes a row every profile shares"

	locationBodyAtSeconds = locationBody + ".at_seconds"
	soFarTooEarly         = "expected a position at least two minutes into the file, after rounding down to 30 seconds and to the file's duration"
)

// The messages of a request with no playback attempt, the title page's.
const (
	soFarResumeTooEarly   = "expected a profile resume point at least two minutes into the file Play starts, after rounding down to 30 seconds and to the file's duration; the title page recaps up to the resume point"
	titlePageNamesNoPoint = "expected no at_seconds without a playback_attempt_id: the title page uses the profile's resume point"
	titlePageReadsNoPoint = "expected no at on a title page read (no file_id, or title_page set): the title page reads the profile's resume point"
	attemptNamesItsFile   = "expected the file playing with a playback_attempt_id"
)

var grantedRefusedRecap = grantedApp(decideRefused(reasonRefusedRecap))

// WatchRecapService is the slice of *handlers.WatchCompanionHandler that the
// Watch Companion's recaps and questions use. It is nil while they are not
// wired.
type WatchRecapService interface {
	TextProvider(ctx context.Context) companion.Provider
	WatchCompanion(ctx context.Context, v handlers.ItemViewer, id string, fileID int, q handlers.WatchCompanionQuery) (handlers.WatchCompanionView, error)
	WatchCompanionEarlier(ctx context.Context, v handlers.ItemViewer, id string, fileID int, q handlers.WatchEarlierQuery, cursor func(language string) (*companion.Place, error)) (handlers.WatchEarlierView, error)
	RequestWatchRecap(ctx context.Context, v handlers.ItemViewer, id string, req handlers.WatchRecapRequest) (companion.Section, error)
	Ask(ctx context.Context, v handlers.ItemViewer, id string, req handlers.WatchAskRequest) (handlers.WatchAskView, error)
}

// WatchCompanionInput is the getWatchCompanion request.
type WatchCompanionInput struct {
	ID        string `path:"id" doc:"The movie or episode playing, or the series or movie of a title page" example:"episode:example-s03e15"`
	FileID    ID     `query:"file_id" doc:"The file playing; it must be one the viewer may play under the item. Absent on a title page: the response then holds target, the file Play starts for the profile, and the sections are those of that file. With title_page, the version the page will play: it must be a version of the movie or episode Play starts that the viewer may play, else 404" example:"48213"`
	TitlePage bool   `query:"title_page" doc:"true: a title page read that names file_id. The response holds target, with that file and the profile's resume point, and the sections of that file, So far at the resume point. Without file_id a read is always the title page's"`
	Open      string `query:"open" enum:"last_season" doc:"last_season: include the bullets of the Last season section"`
	At        string `query:"at" pattern:"^[0-9]{1,6}([.][0-9]{1,3})?$" maxLength:"10" doc:"The paused position in seconds from the start of the video, whole or with up to three decimals. With it the response holds the So far section for the point rounded down to 30 seconds; the point must be at least two minutes in. Refused with 422 on a title page read, which has no file_id or sets title_page: its So far section is at the profile's resume point" example:"1213.4"`

	AppLanguage string `query:"app_language" maxLength:"35" doc:"The interface language the client shows, as a BCP 47 tag. It is used only when the profile has no app language of its own; a ready recap shows translated into it once the translation is stored" example:"fr"`
	Original    bool   `query:"original" doc:"true: show every recap as written, with no translation"`
}

// WatchRecapEpisode is an episode a recap cites.
type WatchRecapEpisode struct {
	ID     string `json:"id" doc:"The episode's content id" example:"episode:example-s03e14"`
	Season int    `json:"season" example:"3"`
	Number int    `json:"number" example:"14"`
	Title  string `json:"title,omitempty" doc:"The episode's title" example:"The One With the Storm"`
}

// WatchRecapLine is the subtitle line a bullet rests on.
type WatchRecapLine struct {
	Text         string  `json:"text" doc:"The line as subtitles show it" example:"So that's it, we're stranded?"`
	StartSeconds float64 `json:"start_seconds" doc:"When the line appears, in seconds from the start of the video" example:"1119.8"`
}

// WatchRecapBullet is one bullet of a recap.
type WatchRecapBullet struct {
	Text    string             `json:"text" doc:"One sentence of the recap, in the recap's language"`
	Episode *WatchRecapEpisode `json:"episode,omitempty" doc:"The episode the bullet is about"`
	Line    *WatchRecapLine    `json:"line,omitempty" doc:"The subtitle line the bullet rests on; absent for a bullet that rests on an episode synopsis"`
}

// WatchRecapRange is the stretch of a season a Last season recap covers.
type WatchRecapRange struct {
	Season       int `json:"season" example:"2"`
	FirstEpisode int `json:"first_episode" example:"8"`
	LastEpisode  int `json:"last_episode" example:"10"`
}

// WatchSoFarEvent is one event of a So far recap.
type WatchSoFarEvent struct {
	Text string          `json:"text" doc:"One sentence of what happened, in the recap's language"`
	Line *WatchRecapLine `json:"line,omitempty" doc:"The subtitle line the event rests on"`
}

// WatchTranslation is how the translation of a ready recap into the
// viewer's app language stands.
type WatchTranslation struct {
	State    string `json:"state" enum:"not_started,preparing,ready,failed" doc:"not_started: nothing is stored for the recap as it stands now and none is being written, a POST starts it; preparing: being written, ask again soon; ready: the section's text is the translation; failed: the last attempt failed and the server waits before trying again, the section's text is the recap as written"`
	Language string `json:"language" doc:"The app language the recap is translated into, as a BCP 47 tag" example:"fr"`
}

// WatchRecapSection is one recap as the viewer sees it.
type WatchRecapSection struct {
	State             string             `json:"state" enum:"not_started,preparing,ready,empty,failed,off" doc:"not_started: nothing is stored for the viewer's sources and none is being written; preparing: a recap is being written, ask again soon; ready: bullets (events on So far) holds the recap; empty: the playing file has no earlier episode to recap, or on So far has no subtitles the server can read, see reason; failed: the last attempt failed and the server waits retry_after_seconds before trying again; off: the library is disabled or not opted in, or no AI provider can write recaps because none is set or the selected ChatGPT account is usage-paused, needs sign-in or is plan-ineligible. On So far it is the state of the point asked for, which events may stand in for with an earlier stored point"`
	Reason            string             `json:"reason,omitempty" enum:"nothing_earlier,not_an_episode,not_a_premiere,no_subtitles" doc:"Why an empty section is empty"`
	RetryAfterSeconds *int               `json:"retry_after_seconds,omitempty" doc:"Seconds until a failed recap is tried again"`
	Language          string             `json:"language,omitempty" doc:"The language the recap is written in, as a BCP 47 tag" example:"en"`
	Translation       *WatchTranslation  `json:"translation,omitempty" doc:"Present on a ready recap whose language differs from the viewer's app language; absent when the viewer needs no translation or asked for the original. While ready, the text of bullets and events is the translation; the cited lines and times are the recap's"`
	Bullets           []WatchRecapBullet `json:"bullets,omitempty" doc:"The recap, four to six bullets, when ready"`
	Range             *WatchRecapRange   `json:"range,omitempty" doc:"On Last season: the episodes the recap covers"`
	UpToSeconds       *int               `json:"up_to_seconds,omitempty" doc:"On So far, the point represented by displayed events, in seconds and a multiple of 30. Absent when there are no events, including empty responses even if a recap was stored before the subtitle was removed." example:"1200"`
	Exact             *bool              `json:"exact,omitempty" doc:"On So far, with up_to_seconds: true when that point is the one asked for, false when an earlier stored point stands in while the asked one is written"`
	Events            []WatchSoFarEvent  `json:"events,omitempty" doc:"On So far: two to five events of what happened up to up_to_seconds, in order"`
}

// WatchCompanionTarget is what Play starts under a title page's item.
type WatchCompanionTarget struct {
	ContentID     string  `json:"content_id" doc:"The movie or episode Play starts for the profile: the item's own id, or for a series the episode its Play button opens" example:"episode:example-s03e15"`
	FileID        ID      `json:"file_id" doc:"The version Play starts: the file_id the request names, else the one the profile last played while it is listed, else the recommended edition's default file" example:"48213"`
	ResumeSeconds float64 `json:"resume_seconds" doc:"The profile's resume point in that version, in seconds; 0 with none" example:"1325.5"`

	CatchUpSuggested bool `json:"catch_up_suggested" doc:"True when the profile started the title and has not watched it for three days, so the page may offer to catch the viewer up. For an episode, a play of any episode of its season or the season before counts. When the request is for an episode itself, this is true only if the profile stopped partway through that episode, or finished the episode shown just before it and has not finished this one. It says nothing of whether a recap is stored"`
}

// WatchCompanionBody is the getWatchCompanion response.
type WatchCompanionBody struct {
	Target           *WatchCompanionTarget `json:"target,omitempty" doc:"Present on a title page read (no file_id, or title_page=true): what Play starts for the profile. The sections below are those of this file"`
	ChipHidden       bool                  `json:"chip_hidden" doc:"True when the viewer finished the previous episode in the last 12 hours, so the start chip stays away"`
	EarlierAvailable bool                  `json:"earlier_available" doc:"Whether an earlier episode beyond Previously on has a stored digest or a synopsis to show"`
	Previously       WatchRecapSection     `json:"previously" doc:"Previously on: the nearest six earlier episodes of the playing episode's season"`
	LastSeason       WatchRecapSection     `json:"last_season" doc:"Last season: the closing episodes of the nearest earlier season, on a season's first episode; bullets only with open=last_season"`
	SoFar            *WatchRecapSection    `json:"so_far,omitempty" doc:"So far: what happened up to the point named by at; present only when the request names at, or on a title page when the resume point is at least two minutes in"`
}

// WatchCompanionOutput is the getWatchCompanion response.
type WatchCompanionOutput struct {
	Body WatchCompanionBody
}

// WatchEarlierInput is the listWatchCompanionEarlier request.
type WatchEarlierInput struct {
	ID     string `path:"id" doc:"The movie or episode playing, or the series it belongs to" example:"episode:example-s03e15"`
	FileID ID     `query:"file_id" required:"true" doc:"The file playing; it must be one the viewer may play under the item" example:"48213"`

	Recapped bool `query:"recapped" doc:"true: list the episodes Previously on covers, the nearest six, instead of the ones before them"`

	AppLanguage string `query:"app_language" maxLength:"35" doc:"With recapped: the interface language the client shows, as a BCP 47 tag, used only when the profile has no app language of its own. Events show translated into it once their translation is stored" example:"fr"`
	Original    bool   `query:"original" doc:"With recapped: true shows events as written, with no translation"`

	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor"`
	Limit  int    `query:"limit" minimum:"1" maximum:"6" default:"6" doc:"Page size; default and maximum 6" example:"6"`
}

// WatchEarlierEvent is one event of an earlier episode.
type WatchEarlierEvent struct {
	Text string          `json:"text" doc:"What happened, in the model's words"`
	Line *WatchRecapLine `json:"line,omitempty" doc:"The subtitle line the event rests on"`
}

// WatchEarlierItem is one earlier episode.
type WatchEarlierItem struct {
	Episode  WatchRecapEpisode   `json:"episode"`
	Events   []WatchEarlierEvent `json:"events,omitempty" doc:"What happened, when a stored digest matches the file's current subtitles"`
	Synopsis string              `json:"synopsis,omitempty" doc:"The episode's synopsis, when no digest shows"`

	Translation *WatchTranslation `json:"translation,omitempty" doc:"With recapped, present on events written in another language than the viewer's app language. not_started: a POST of kind episode starts it; while ready, the text of events is the translation"`
}

// WatchEarlier is the listWatchCompanionEarlier response.
type WatchEarlier struct {
	Collection[WatchEarlierItem]
}

// WatchEarlierOutput is the listWatchCompanionEarlier response.
type WatchEarlierOutput struct {
	Body WatchEarlier
}

// WatchRecapRequestBody is the requestWatchCompanionRecap body.
type WatchRecapRequestBody struct {
	FileID            ID       `json:"file_id,omitempty" doc:"The file playing. Required with playback_attempt_id. Without one, the title page's request, it is the version the page will play: it must be a version of the movie or episode Play starts that the viewer may play, else 404; absent, the server takes the version Play starts" example:"48213"`
	Kind              string   `json:"kind" required:"true" enum:"previously,last_season,so_far,episode" doc:"Which recap to write. episode writes none: it translates what is stored of one episode Previously on covers into the viewer's app language"`
	EpisodeID         string   `json:"episode_id,omitempty" maxLength:"200" doc:"Required with episode, and only then: an episode that listWatchCompanionEarlier lists with recapped" example:"episode:example-s03e14"`
	PlaybackAttemptID string   `json:"playback_attempt_id,omitempty" minLength:"1" maxLength:"200" doc:"The viewer's live playback attempt at file_id. Absent on a title page, which takes the file Play starts and, for so_far, the profile's resume point"`
	AtSeconds         *float64 `json:"at_seconds,omitempty" minimum:"0" maximum:"1000000" doc:"Required with so_far and playback_attempt_id: the paused position in seconds from the start of the video. It must be within 30 seconds of the attempt's last progress report and, rounded down to 30 seconds and to the file's duration, at least two minutes in. Without playback_attempt_id it must be absent" example:"1213.4"`
	AppLanguage       string   `json:"app_language,omitempty" maxLength:"35" doc:"The interface language the client shows, as a BCP 47 tag. It is used only when the profile has no app language of its own; a ready recap in another language starts one translation into it" example:"fr"`
}

// WatchRecapRequestInput is the requestWatchCompanionRecap request.
type WatchRecapRequestInput struct {
	ID   string `path:"id" doc:"The movie or episode playing" example:"episode:example-s03e15"`
	Body WatchRecapRequestBody
}

// WatchRecapOutput is the requestWatchCompanionRecap response.
type WatchRecapOutput struct {
	Status     int
	RetryAfter string `header:"Retry-After" doc:"Seconds before asking again, while the recap is being prepared"`
	Body       WatchRecapSection
}

func registerWatchRecaps(reg *Registry, cursors *Cursors) {
	get := withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/watch/{id}/companion", opGetWatchCompanion, "watch",
		"The Watch Companion's recaps for the file playing: Previously on and Last season as stored for the viewer's own sources.")), grantedCatalogRead)
	get.Errors = append(get.Errors, http.StatusConflict)
	Register(reg, get, reg.getWatchCompanion)

	earlier := withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/watch/{id}/companion/earlier", opListWatchCompanionEarlier, "watch",
		"Earlier episodes of the playing season beyond Previously on, newest first, each with what a stored digest says or its synopsis. Sends nothing to an AI provider.")), grantedCatalogRead)
	earlier.Errors = append(earlier.Errors, http.StatusConflict)
	Register(reg, earlier, func(ctx context.Context, in *WatchEarlierInput) (*WatchEarlierOutput, error) {
		return reg.listWatchCompanionEarlier(ctx, cursors, in)
	})

	request := humaOp(http.MethodPost, Prefix+"/watch/{id}/companion/recaps", opRequestWatchCompanionRecap, "watch",
		"Ask for a Previously on, Last season or So far recap. Answers 200 with the recap when it is stored for the viewer's sources, else 202 while it is written; the request spends nothing when a stored recap matches.")
	request.DefaultStatus = http.StatusAccepted
	request.Responses = map[string]*huma.Response{
		"200": {Description: "The recap is ready, empty or failed; nothing was started.",
			Content: map[string]*huma.MediaType{mediaTypeJSON: {Schema: reg.api.OpenAPI().Components.Schemas.Schema(reflect.TypeOf(WatchRecapSection{}), true, "")}}},
	}
	request.Errors = []int{http.StatusConflict, http.StatusTooManyRequests, http.StatusServiceUnavailable}
	requestOperation := viewerOperation(request)
	requestOperation.RetrySafety = RetrySafetyCoalescing
	Register(reg, withOrigins(requestOperation, grantedRefusedRecap), reg.requestWatchCompanionRecap)
}

// watchRecaps is the recap service, or the problem that says why there is
// none.
func (reg *Registry) watchRecaps() (WatchRecapService, *Problem) {
	if state := reg.watchCompanionState(); state != StateAvailable {
		return nil, CapabilityProblem(state, watchCompanionDomain)
	}
	if reg.deps.WatchRecaps == nil {
		return nil, CapabilityProblem(StateNotConfigured, watchCompanionDomain)
	}
	if reg.deps.CatalogAccess == nil {
		return nil, unavailable("catalog")
	}
	return reg.deps.WatchRecaps, nil
}

// watchTextProvider reads the capability's three provider members at once: the
// text_provider state, and whether recaps and questions are offered (the
// capability is available, a text provider works and the session may call the
// operation). With no recap service, or with the capability not available,
// neither runs and no text is sent, so the state is none and the provider is
// not read.
func (reg *Registry) watchTextProvider(ctx context.Context, companionState string) (state string, recaps, ask bool) {
	if companionState != StateAvailable || reg.deps.WatchRecaps == nil {
		return string(companion.ProviderNone), false, false
	}
	provider := reg.deps.WatchRecaps.TextProvider(ctx)
	permitted := func(operation string) bool {
		return provider.Usable && reg.permittedFor(judgedKind(claimsFrom(ctx)), []string{operation})
	}
	return string(provider.State), permitted(opRequestWatchCompanionRecap), permitted(opAskWatchCompanion)
}

func (reg *Registry) getWatchCompanion(ctx context.Context, in *WatchCompanionInput) (*WatchCompanionOutput, error) {
	svc, p := reg.watchRecaps()
	if p != nil {
		return nil, p
	}
	// No file is the title page's read, which the service answers with the file
	// Play starts; so is a read that names one with title_page.
	var fileID int
	if in.FileID != "" {
		if fileID, p = in.FileID.positive(locationQueryFile); p != nil {
			return nil, p
		}
	}
	if (in.FileID == "" || in.TitlePage) && in.At != "" {
		return nil, validationProblem(locationQueryAt, codeInvalid, titlePageReadsNoPoint)
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	var at *time.Duration
	if in.At != "" {
		seconds, err := strconv.ParseFloat(in.At, 64)
		if err != nil {
			return nil, validationProblem(locationQueryAt, codeInvalid, "expected seconds")
		}
		d := time.Duration(math.Round(seconds * float64(time.Second)))
		at = &d
	}
	view, err := svc.WatchCompanion(ctx, viewer, in.ID, fileID, handlers.WatchCompanionQuery{
		OpenLastSeason: in.Open == "last_season", TitlePage: in.TitlePage, At: at, AppLanguage: in.AppLanguage, Original: in.Original,
	})
	if errors.Is(err, companion.ErrPointTooEarly) {
		return nil, validationProblem(locationQueryAt, codeOutOfRange, soFarTooEarly)
	}
	if err != nil {
		return nil, watchRecapProblem(err)
	}
	body := WatchCompanionBody{
		ChipHidden:       view.ChipHidden,
		EarlierAvailable: view.EarlierAvailable,
		Previously:       recapSectionOf(view.Previously),
		LastSeason:       recapSectionOf(view.LastSeason),
	}
	if t := view.Target; t != nil {
		body.Target = &WatchCompanionTarget{ContentID: t.ContentID, FileID: IDFromInt(int64(t.FileID)), ResumeSeconds: t.ResumeSeconds, CatchUpSuggested: t.CatchUpSuggested}
	}
	if view.SoFar != nil {
		soFar := recapSectionOf(*view.SoFar)
		body.SoFar = &soFar
	}
	return &WatchCompanionOutput{Body: body}, nil
}

func (reg *Registry) listWatchCompanionEarlier(ctx context.Context, cursors *Cursors, in *WatchEarlierInput) (*WatchEarlierOutput, error) {
	svc, p := reg.watchRecaps()
	if p != nil {
		return nil, p
	}
	fileID, p := in.FileID.positive(locationQueryFile)
	if p != nil {
		return nil, p
	}
	if p := cursors.Unconfigured(); p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	// The cursor is scoped to the viewer, the title, the file and the recap
	// language, which the service knows once it has planned.
	scope := func(language string) CursorScope {
		return CursorScope{
			OperationID: opListWatchCompanionEarlier,
			Security:    viewerCursorSecurity(ctx, viewer),
			Filter:      in.ID + "\x00" + strconv.Itoa(fileID) + "\x00" + language + "\x00" + strconv.Itoa(in.Limit) + "\x00" + strconv.FormatBool(in.Recapped),
			Sort:        "episode_order_desc",
			Tiebreaker:  "season,number",
		}
	}
	query := handlers.WatchEarlierQuery{Limit: in.Limit, Recapped: in.Recapped, AppLanguage: in.AppLanguage, Original: in.Original}
	view, err := svc.WatchCompanionEarlier(ctx, viewer, in.ID, fileID, query, func(language string) (*companion.Place, error) {
		if in.Cursor == "" {
			return nil, nil
		}
		var from companion.Place
		if p := cursors.Decode(scope(language), in.Cursor, &from); p != nil {
			return nil, p
		}
		return &from, nil
	})
	if err != nil {
		return nil, watchRecapProblem(err)
	}
	next := ""
	if view.Next != nil {
		if next, err = cursors.Encode(scope(view.Language), *view.Next); err != nil {
			return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
		}
	}
	items := make([]WatchEarlierItem, len(view.Items))
	for i, it := range view.Items {
		items[i] = earlierItemOf(it)
	}
	return &WatchEarlierOutput{Body: WatchEarlier{Collection: Paginated(items, next)}}, nil
}

func (reg *Registry) requestWatchCompanionRecap(ctx context.Context, in *WatchRecapRequestInput) (*WatchRecapOutput, error) {
	svc, p := reg.watchRecaps()
	if p != nil {
		return nil, p
	}
	req := handlers.WatchRecapRequest{Kind: companion.Kind(in.Body.Kind), AttemptID: in.Body.PlaybackAttemptID, AppLanguage: in.Body.AppLanguage, EpisodeID: in.Body.EpisodeID}
	if p := recapRequestPoint(in.Body, &req); p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	sec, err := svc.RequestWatchRecap(ctx, viewer, in.ID, req)
	if errors.Is(err, companion.ErrPointTooEarly) && req.AttemptID == "" {
		return nil, validationProblem(locationBody+".kind", codeOutOfRange, soFarResumeTooEarly)
	}
	if errors.Is(err, companion.ErrPointTooEarly) {
		return nil, validationProblem(locationBodyAtSeconds, codeOutOfRange, soFarTooEarly)
	}
	if err != nil {
		return nil, watchRecapProblem(err)
	}
	out := &WatchRecapOutput{Status: http.StatusOK, Body: recapSectionOf(sec)}
	if sec.State == companion.SectionPreparing || (sec.Translation != nil && sec.Translation.State == companion.SectionPreparing) {
		out.Status = http.StatusAccepted
		out.RetryAfter = strconv.Itoa(max(int((sec.RetryAfter+time.Second-1)/time.Second), 1))
	}
	return out, nil
}

// recapRequestPoint sets the file and the paused position of req from the body
// and refuses a body that does not fit its kind of request. A player's request
// carries its playback attempt, the file and, for so_far, the position. The
// title page's carries neither the attempt nor a position, since a client
// cannot name a point there, so the server's own cannot be mistaken for the
// client's; it may name the version the page will play.
func recapRequestPoint(body WatchRecapRequestBody, req *handlers.WatchRecapRequest) *Problem {
	if (req.Kind == handlers.KindEpisode) != (body.EpisodeID != "") {
		return validationProblem(locationBody+".episode_id", codeInvalid, "expected an episode_id with kind episode, and only then")
	}
	if req.AttemptID == "" && body.AtSeconds != nil {
		return validationProblem(locationBodyAtSeconds, codeInvalid, titlePageNamesNoPoint)
	}
	if req.AttemptID != "" && body.FileID == "" {
		return validationProblem(locationBody+".file_id", codeRequired, attemptNamesItsFile)
	}
	if body.FileID != "" {
		var p *Problem
		if req.FileID, p = body.FileID.positive(locationBody + ".file_id"); p != nil {
			return p
		}
	}
	if req.AttemptID == "" {
		return nil
	}
	if req.Kind == companion.KindSoFar {
		if body.AtSeconds == nil {
			return validationProblem(locationBodyAtSeconds, codeRequired, "expected the paused position for a so_far recap")
		}
		req.At = time.Duration(math.Round(*body.AtSeconds * float64(time.Second)))
	} else if body.AtSeconds != nil {
		return validationProblem(locationBodyAtSeconds, codeInvalid, "expected at_seconds with kind so_far only")
	}
	return nil
}

// viewerCursorSecurity is the viewer's part of a cursor scope: account,
// profile, access policy, quality ceiling and library scoping.
func viewerCursorSecurity(ctx context.Context, viewer handlers.ItemViewer) string {
	access := viewer.Access
	scopedLibrary := "-"
	if access.ScopeFilesToLibrary && access.PresentationLibraryID != nil {
		scopedLibrary = strconv.Itoa(*access.PresentationLibraryID)
	}
	return strconv.Itoa(claimsFrom(ctx).UserID) + "/" + viewer.ProfileID + "/" + viewerScopeDigest(ctx) +
		"/q=" + access.MaxPlaybackQuality + "/scoped_lib=" + scopedLibrary
}

// watchRecapProblem maps a recap seam failure: a library that is off or not
// opted in and no provider that can write are the two capability problems, a rejected
// playback attempt is a 422 at its member, the rest follow the status.
func watchRecapProblem(err error) *Problem {
	var apiErr *handlers.APIError
	switch {
	case errors.Is(err, companion.ErrLibraryOff):
		return NewProblem(TypeCapabilityDisabled, "The Watch Companion is turned off for this server or library.")
	case errors.Is(err, companion.ErrNoProvider):
		return NewProblem(TypeCapabilityNotConfigured, "No AI provider can write recaps right now.")
	case errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest && apiErr.Field != "":
		return validationProblem(locationBody+"."+apiErr.Field, codeInvalid, apiErr.Message)
	}
	return serviceProblem(err)
}

func recapSectionOf(sec companion.Section) WatchRecapSection {
	out := WatchRecapSection{State: string(sec.State), Reason: string(sec.Reason), Language: sec.Language}
	if sec.State == companion.SectionFailed {
		seconds := max(int((sec.RetryAfter+time.Second-1)/time.Second), 1)
		out.RetryAfterSeconds = &seconds
	}
	if sec.Point != nil {
		upTo, exact := int(*sec.Point/time.Second), sec.Exact
		out.UpToSeconds, out.Exact, out.Events = &upTo, &exact, soFarEventsOf(sec.Bullets)
	} else {
		out.Bullets = recapBulletsOf(sec)
	}
	if sec.Translation != nil {
		out.Translation = &WatchTranslation{State: string(sec.Translation.State), Language: sec.Translation.Language}
	}
	if sec.Range != nil {
		out.Range = &WatchRecapRange{Season: sec.Range.Season, FirstEpisode: sec.Range.FirstEpisode, LastEpisode: sec.Range.LastEpisode}
	}
	return out
}

func recapBulletsOf(sec companion.Section) []WatchRecapBullet {
	var out []WatchRecapBullet
	for _, b := range sec.Bullets {
		bullet := WatchRecapBullet{Text: b.Text, Line: recapLineOf(b)}
		if b.EpisodeID != nil {
			e := sec.Episodes[*b.EpisodeID]
			bullet.Episode = &WatchRecapEpisode{ID: *b.EpisodeID, Season: e.Season, Number: e.Number, Title: e.Title}
		}
		out = append(out, bullet)
	}
	return out
}

func soFarEventsOf(bullets []companion.Bullet) []WatchSoFarEvent {
	var out []WatchSoFarEvent
	for _, b := range bullets {
		out = append(out, WatchSoFarEvent{Text: b.Text, Line: recapLineOf(b)})
	}
	return out
}

// recapLineOf is the subtitle line a bullet or event rests on, nil for a
// bullet that rests on a synopsis.
func recapLineOf(b companion.Bullet) *WatchRecapLine {
	if b.LineText == nil || b.StartMS == nil {
		return nil
	}
	return &WatchRecapLine{Text: *b.LineText, StartSeconds: dialogueSeconds(time.Duration(*b.StartMS) * time.Millisecond)}
}

func earlierItemOf(it companion.EarlierItem) WatchEarlierItem {
	out := WatchEarlierItem{
		Episode:  WatchRecapEpisode{ID: it.Episode.ContentID, Season: it.Episode.Season, Number: it.Episode.Number, Title: it.Episode.Title},
		Synopsis: it.Synopsis,
	}
	if it.Translation != nil {
		out.Translation = &WatchTranslation{State: string(it.Translation.State), Language: it.Translation.Language}
	}
	for _, ev := range it.Events {
		event := WatchEarlierEvent{Text: ev.Text}
		if ev.LineText != "" {
			event.Line = &WatchRecapLine{Text: ev.LineText, StartSeconds: dialogueSeconds(time.Duration(ev.StartMS) * time.Millisecond)}
		}
		out.Events = append(out.Events, event)
	}
	return out
}
