package handlers

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// awayWindow is how long a viewer has not watched a title they started before
// its page offers to catch them up.
const awayWindow = 72 * time.Hour

// SetWatchCompanion turns on the Watch Companion's reads with lines; the
// router sets it while dialogue is on.
func (h *CatalogResourceHandler) SetWatchCompanion(lines *companion.Lines) { h.companionLines = lines }

// WatchDialogueLines reads the lines of file fileID that ended in the 30
// seconds before at, in language, else in the profile's subtitle language.
// The read starts from the files the viewer may play under title id
// (dialogueTitle, which applies ratings, libraries and the quality ceiling),
// and a file outside them answers 404 before its transcript is read or queued.
// A full build queue, and a database failure that can pass by itself, answer
// 503 with Retry-After.
func (h *CatalogResourceHandler) WatchDialogueLines(ctx context.Context, v ItemViewer, id string, fileID int, at time.Duration, language string) (companion.LinesResult, error) {
	title, err := h.dialogueTitle(ctx, v, id)
	if err != nil {
		return companion.LinesResult{}, err
	}
	i := slices.IndexFunc(title.Files, func(f catalog.DialogueFile) bool { return f.File.ID == fileID })
	if i < 0 {
		return companion.LinesResult{}, apiError(http.StatusNotFound, "not_found", "File not found")
	}
	res, err := h.companionLines.Read(ctx, title.Files[i].File, language, h.profileSubtitleLanguage(ctx, v), at)
	switch {
	case err == nil:
		return res, nil
	case errors.Is(err, dialogue.ErrBusy):
		e := apiError(http.StatusServiceUnavailable, "dependency_unavailable", "Silo is busy reading subtitles; try again shortly.")
		e.RetryAfter = dialogueRetryAfter
		return companion.LinesResult{}, e
	case ctx.Err() != nil:
		return companion.LinesResult{}, ctx.Err()
	default:
		slog.ErrorContext(ctx, "watch companion read failed", "component", "dialogue", "step", "read lines", "file_id", fileID, "error", err)
		return companion.LinesResult{}, dialogueReadError(err, "Failed to read dialogue")
	}
}

// watchRecapRate bounds recap requests per account: the numbers of
// metadataAIOnViewRate, under a key of their own.
var watchRecapRate = ratelimit.Rate{
	RequestsPerSecond: 5,
	RequestsPerMinute: 30,
	Burst:             10,
}

func watchRecapLimiterKey(userID int) string { return "dialogue-recap:" + strconv.Itoa(userID) }

// watchAskRate bounds the questions per account that reach Ask's AI calls, and
// watchAskPollRate those answered "preparing", which reach none.
var (
	watchAskRate     = ratelimit.Rate{RequestsPerSecond: 2, RequestsPerMinute: 10, Burst: 3}
	watchAskPollRate = ratelimit.Rate{RequestsPerSecond: 5, RequestsPerMinute: 30, Burst: 10}
)

func watchAskLimiterKey(userID int) string     { return "dialogue-ask:" + strconv.Itoa(userID) }
func watchAskPollLimiterKey(userID int) string { return "dialogue-ask-poll:" + strconv.Itoa(userID) }

const (
	// askTimeout bounds one Ask, inside the server's write timeout.
	askTimeout = 60 * time.Second
	// askBehind is how far behind the last progress report a question's
	// playhead may be. It may not be ahead of it at all.
	askBehind = 30.0 // seconds
)

// askFailed is the message of an Ask's 500.
const askFailed = "Failed to answer the question"

// errAskDeadline is the cause of a context that askTimeout ended.
var errAskDeadline = errors.New("the question took too long to answer")

// bingeWindow is how recently the episode before the playing one must have
// been finished for the Watch Companion's start chip to stay hidden.
const bingeWindow = 12 * time.Hour

// PlaybackAttempts reads a playback attempt; playback.PlanStoreV3 is one.
type PlaybackAttempts interface {
	// GetAttemptByPlaybackAttemptID returns playback.ErrSessionNotFound for an
	// unknown or expired attempt. A caller never re-checks expiry against its
	// own clock.
	GetAttemptByPlaybackAttemptID(ctx context.Context, attemptID string) (*playback.AttemptRecordV3, error)
}

// WatchCompanionHandler serves the Watch Companion's recaps besides the reads
// of CatalogResourceHandler.
type WatchCompanionHandler struct {
	*CatalogResourceHandler
	// Recaps writes and reads recaps.
	Recaps *companion.Service
	// Lister lists the subtitle languages of files.
	Lister *dialogue.Lister
	// Attempts checks the playback attempt a request names.
	Attempts PlaybackAttempts
	// Limiter bounds each account's requests.
	Limiter ratelimit.RateLimiter
	// AskDeadline bounds one Ask, ending its context with cause; nil means
	// askTimeout.
	AskDeadline func(ctx context.Context, cause error) (context.Context, context.CancelFunc)
}

// WatchCompanionView is the getWatchCompanion read.
type WatchCompanionView struct {
	// Target is what Play starts, set only for a title page read: one that
	// names no file, or names one with title_page.
	Target *PlayTarget
	// ChipHidden is the binge rule: the viewer finished the episode before this
	// one a moment ago.
	ChipHidden bool
	// EarlierAvailable is whether an earlier episode beyond "Previously on"
	// has something to show.
	EarlierAvailable bool
	Previously       companion.Section
	LastSeason       companion.Section
	// SoFar is set when the read named a point.
	SoFar *companion.Section
}

// WatchEarlierView is one page of earlier episodes, newest first.
type WatchEarlierView struct {
	Items []companion.EarlierItem
	// Language is the recap language the page was planned in, which a cursor
	// is scoped to.
	Language string
	// Next is where the next page starts; nil on the last page.
	Next *companion.Place
}

// WatchRecapRequest is a request for a recap. A request with no AttemptID is
// the title page's: it names no position and the server takes the profile's
// resume point (At is not read). Its FileID, when set, is the version the page
// will play; unset, the server takes the version Play starts.
type WatchRecapRequest struct {
	FileID    int
	Kind      companion.Kind
	AttemptID string
	// At is the paused position of a KindSoFar request.
	At time.Duration
	// AppLanguage is the interface language the client reports, used only when
	// the profile has no app language of its own.
	AppLanguage string
	// EpisodeID is the episode a KindEpisode request opens.
	EpisodeID string
}

// KindEpisode asks for one episode "Previously on" covers in the viewer's app
// language. It names no stored recap: the episode's digest is translated.
const KindEpisode companion.Kind = "episode"

// WatchEarlierQuery is what a read of earlier episodes asks for besides the
// file. AppLanguage and Original apply only with Recapped.
type WatchEarlierQuery struct {
	// Limit is the page size.
	Limit int
	// Recapped lists the episodes "Previously on" covers and not the ones before.
	Recapped bool
	// AppLanguage is the interface language the client reports.
	AppLanguage string
	// Original asks for what happened as written, with no translation.
	Original bool
}

// WatchCompanionQuery is what a companion read asks for besides the file.
type WatchCompanionQuery struct {
	// TitlePage makes a read that names a file the title page's: the file is the
	// version the page will play, and the response holds the target and So far
	// at the profile's resume point (At is not read). A read that names no file
	// is always the title page's.
	TitlePage bool
	// OpenLastSeason asks for the bullets of the Last season section.
	OpenLastSeason bool
	// At is the paused position of the So far section, nil when none is asked.
	At *time.Duration
	// AppLanguage is the interface language the client reports, used only when
	// the profile has no app language of its own.
	AppLanguage string
	// Original asks for every recap as written, with no translation.
	Original bool
}

// WatchAskRequest is a question about the story up to a playhead.
type WatchAskRequest struct {
	FileID    int
	AttemptID string
	// At is the playhead in seconds, as the client sent it.
	At float64
	// Question is already trimmed and within its length bounds.
	Question string
}

// WatchAskView is the askWatchCompanion answer. While PlayingSubtitles is
// dialogue.FilePreparing nothing was asked and AskResult is zero.
type WatchAskView struct {
	PlayingSubtitles dialogue.FileStatus
	// Movie is set when the playing file is a movie, whose lines have no season
	// or episode.
	Movie bool
	companion.AskResult
}

// TextProvider reads the AI text provider once: whether one is selected, and
// whether recaps can be written with it now.
func (h *WatchCompanionHandler) TextProvider(ctx context.Context) companion.Provider {
	return h.Recaps.Provider(ctx)
}

// playing resolves the file the viewer is watching under title id. It is the
// access rule: a title or file the viewer may not play answers 404 before any
// store is read or anything is queued.
func (h *WatchCompanionHandler) playing(ctx context.Context, v ItemViewer, id string, fileID int) (catalog.DialogueTitle, catalog.DialogueFile, error) {
	title, err := h.dialogueTitle(ctx, v, id)
	if err != nil {
		return catalog.DialogueTitle{}, catalog.DialogueFile{}, err
	}
	file, ok := dialogueFileOf(title, fileID)
	if !ok {
		return catalog.DialogueTitle{}, catalog.DialogueFile{}, apiError(http.StatusNotFound, "not_found", "File not found")
	}
	return title, file, nil
}

// dialogueFileOf is the file of title with ID fileID, when the viewer may play
// it under the title.
func dialogueFileOf(title catalog.DialogueTitle, fileID int) (catalog.DialogueFile, bool) {
	i := slices.IndexFunc(title.Files, func(f catalog.DialogueFile) bool { return f.File.ID == fileID })
	if i < 0 {
		return catalog.DialogueFile{}, false
	}
	return title.Files[i], true
}

// planInput loads what a recap plan reads for the playing file: for an
// episode, its series' files the viewer may play, the episodes of its season
// and the one before, which files serve which episodes and the subtitle
// languages of the files. A "So far" plan reads the playing file alone, so a
// request for one (soFarOnly) skips the series.
func (h *WatchCompanionHandler) planInput(ctx context.Context, v ItemViewer, title catalog.DialogueTitle, playing catalog.DialogueFile, soFarOnly bool) (companion.PlanInput, error) {
	in := companion.PlanInput{Playing: playing, Access: v.Access}
	files := []*models.MediaFile{playing.File}
	if playing.EpisodeID != "" && !soFarOnly {
		seriesFiles, err := h.loadSeries(ctx, v, title, &in)
		if err != nil {
			return companion.PlanInput{}, err
		}
		files = append(files, seriesFiles...)
	}
	ids := make([]int, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	var err error
	if in.Serves, err = h.items.episodeRepo.ServedEpisodes(ctx, ids); err != nil {
		return companion.PlanInput{}, err
	}
	if in.Languages, err = h.Lister.Languages(ctx, files); err != nil {
		return companion.PlanInput{}, err
	}
	return in, nil
}

// appLanguage is the language the viewer's recaps are translated into: the
// profile's effective ui.app_language, else the one the client reported.
func (h *WatchCompanionHandler) appLanguage(ctx context.Context, v ItemViewer, reported string) string {
	if language := h.profileLanguage(ctx, v, settingskeys.UiAppLanguage); language != "" {
		return language
	}
	return reported
}

// loadSeries sets the files of the playing episode's series that the viewer
// may play and the episodes of its season and the one before in in, and returns
// those files.
func (h *WatchCompanionHandler) loadSeries(ctx context.Context, v ItemViewer, title catalog.DialogueTitle, in *companion.PlanInput) ([]*models.MediaFile, error) {
	episodes := h.items.episodeRepo
	episode, err := episodes.GetByID(ctx, in.Playing.EpisodeID)
	if err != nil {
		return nil, err
	}
	series, err := h.seriesOf(ctx, v, title, episode.SeriesID)
	if err != nil {
		return nil, err
	}
	in.Files = series.Files
	files := make([]*models.MediaFile, len(series.Files))
	for i, f := range series.Files {
		files[i] = f.File
	}
	in.Seasons, err = episodes.RecapSeasons(ctx, episode.SeriesID, in.Playing.Season)
	return files, err
}

// seriesOf is the series' files the viewer may play, which title already is
// when the playing title is the series itself. A series the viewer may not see
// leaves the plan nothing to read but the playing file.
func (h *WatchCompanionHandler) seriesOf(ctx context.Context, v ItemViewer, title catalog.DialogueTitle, seriesID string) (catalog.DialogueTitle, error) {
	if title.ItemType == itemTypeSeries {
		return title, nil
	}
	series, err := h.dialogueTitle(ctx, v, seriesID)
	if err != nil && !isNotFoundError(err) {
		return catalog.DialogueTitle{}, err
	}
	return series, nil
}

// isNotFoundError reports whether err is the 404 a title the viewer may not
// see answers.
func isNotFoundError(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	return ok && apiErr.Status == http.StatusNotFound
}

// WatchCompanion reads the viewer's companion for file fileID of title id:
// "Previously on" and "Last season" as stored for the viewer's own sources,
// whether the start chip stays hidden and whether earlier episodes have
// something to show. A season's bullets come only when openLastSeason is set,
// and the "So far" section only when the read names a point, at. A ready recap
// shows in the viewer's app language once its translation is stored, unless the
// read asks for the original. It queues, sends and claims nothing.
//
// A read with no file (fileID 0), or with q.TitlePage, is the title page's: the
// sections are those of the file Play starts for the viewer's profile, or of
// fileID when it names one of this title's versions, returned as Target, and the
// "So far" section is that file at the profile's resume point (q.At is not
// read), left out while the point is before the first two minutes.
func (h *WatchCompanionHandler) WatchCompanion(ctx context.Context, v ItemViewer, id string, fileID int, q WatchCompanionQuery) (WatchCompanionView, error) {
	titlePage := fileID == 0 || q.TitlePage
	var (
		title   catalog.DialogueTitle
		playing catalog.DialogueFile
		target  PlayTarget
		err     error
	)
	if titlePage {
		title, playing, target, err = h.titlePlaying(ctx, v, id, fileID)
	} else {
		title, playing, err = h.playing(ctx, v, id, fileID)
	}
	if err != nil {
		return WatchCompanionView{}, err
	}
	in, err := h.planInput(ctx, v, title, playing, false)
	if err != nil {
		return WatchCompanionView{}, h.failure(ctx, "load recap plan input", err)
	}
	in.AppLanguage, in.Original = h.appLanguage(ctx, v, q.AppLanguage), q.Original
	var view WatchCompanionView
	for _, k := range []struct {
		kind companion.Kind
		into *companion.Section
	}{{companion.KindPreviously, &view.Previously}, {companion.KindLastSeason, &view.LastSeason}} {
		in.Kind = k.kind
		plan, err := h.buildPlan(in)
		if err != nil {
			return WatchCompanionView{}, err
		}
		if *k.into, err = h.Recaps.Read(ctx, plan); err != nil {
			return WatchCompanionView{}, h.failure(ctx, "read recap", err)
		}
	}
	if !q.OpenLastSeason {
		view.LastSeason.Bullets = nil
	}
	at := q.At
	if titlePage {
		resume := target.Resume()
		at = &resume
		target.CatchUpSuggested = h.away(ctx, v, in, target, title.ItemType == itemTypeEpisode)
		view.Target = &target
	}
	if at != nil {
		sec, err := h.readSoFar(ctx, in, *at)
		switch {
		case err == nil:
			view.SoFar = &sec
		case titlePage && errors.Is(err, companion.ErrPointTooEarly):
			// The profile's own resume point is before the first two minutes: the
			// title page has nothing to recap there, which is no mistake of the client.
		default:
			return WatchCompanionView{}, err
		}
	}
	earlier, err := companion.BuildEarlier(in)
	if err != nil {
		return WatchCompanionView{}, h.eligibility(err)
	}
	items, err := h.Recaps.Earlier(ctx, earlier, nil, 1)
	if err != nil {
		return WatchCompanionView{}, h.failure(ctx, "read earlier episodes", err)
	}
	view.EarlierAvailable = len(items) > 0
	view.ChipHidden = h.bingeHidden(ctx, v, in)
	return view, nil
}

// readSoFar reads the "So far" section of the playing file at the position at.
func (h *WatchCompanionHandler) readSoFar(ctx context.Context, in companion.PlanInput, at time.Duration) (companion.Section, error) {
	in.Kind, in.At = companion.KindSoFar, at
	plan, err := h.buildPlan(in)
	if err != nil {
		return companion.Section{}, err
	}
	sec, err := h.Recaps.Read(ctx, plan)
	if err != nil {
		return companion.Section{}, h.failure(ctx, "read so far recap", err)
	}
	return sec, nil
}

// WatchCompanionEarlier lists up to q.Limit earlier episodes of the playing
// season beyond "Previously on", newest first, after the page that ended at
// the place cursor(language) names, once the plan has fixed the language. An
// episode shows the events of a stored digest whose fingerprint matches the
// file's current inputs, else its synopsis; nothing is queued or sent.
//
// With recapped it lists the episodes "Previously on" covers instead, so a
// page can open each into what happened in it.
func (h *WatchCompanionHandler) WatchCompanionEarlier(ctx context.Context, v ItemViewer, id string, fileID int, q WatchEarlierQuery, cursor func(language string) (*companion.Place, error)) (WatchEarlierView, error) {
	title, playing, err := h.playing(ctx, v, id, fileID)
	if err != nil {
		return WatchEarlierView{}, err
	}
	in, err := h.planInput(ctx, v, title, playing, false)
	if err != nil {
		return WatchEarlierView{}, h.failure(ctx, "load recap plan input", err)
	}
	build := companion.BuildEarlier
	if q.Recapped {
		in.Kind, build = companion.KindPreviously, companion.BuildPlan
		in.AppLanguage, in.Original = h.appLanguage(ctx, v, q.AppLanguage), q.Original
	}
	plan, err := build(in)
	if err != nil {
		return WatchEarlierView{}, h.eligibility(err)
	}
	before, err := cursor(plan.Language())
	if err != nil {
		return WatchEarlierView{}, err
	}
	items, err := h.Recaps.Earlier(ctx, plan, before, q.Limit+1)
	if err != nil {
		return WatchEarlierView{}, h.failure(ctx, "read earlier episodes", err)
	}
	view := WatchEarlierView{Items: items, Language: plan.Language()}
	if len(items) > q.Limit {
		view.Items = items[:q.Limit]
		last := view.Items[q.Limit-1].Episode
		view.Next = &companion.Place{Season: last.Season, Number: last.Number}
	}
	return view, nil
}

// RequestWatchRecap starts or reads the recap req names, for the viewer, in
// this order: the access rule (404), the account's limit (429), the library
// and provider (companion.ErrLibraryOff, companion.ErrNoProvider), the
// playback attempt (a validation failure), the plan, then the recap's node
// slot and claim. A stored match spends nothing, and a request counts against
// the limit either way.
//
// A request with no attempt is the title page's. It takes the version the
// request names when it is one of this title's the viewer may read (else 404),
// otherwise the one Play starts, and, for "So far", the profile's resume point,
// in place of the attempt binding; it reads no position from the request.
func (h *WatchCompanionHandler) RequestWatchRecap(ctx context.Context, v ItemViewer, id string, req WatchRecapRequest) (companion.Section, error) {
	titlePage := req.AttemptID == ""
	var (
		title   catalog.DialogueTitle
		playing catalog.DialogueFile
		target  PlayTarget
		err     error
	)
	if titlePage {
		title, playing, target, err = h.titlePlaying(ctx, v, id, req.FileID)
	} else {
		title, playing, err = h.playing(ctx, v, id, req.FileID)
	}
	if err != nil {
		return companion.Section{}, err
	}
	if err := h.charge(ctx, watchRecapLimiterKey(v.accountID(ctx)), watchRecapRate, "Too many recap requests; try again shortly."); err != nil {
		return companion.Section{}, err
	}
	if err := h.Recaps.Admit(ctx, playing.File.MediaFolderID); err != nil {
		if errors.Is(err, companion.ErrLibraryOff) || errors.Is(err, companion.ErrNoProvider) {
			return companion.Section{}, err
		}
		return companion.Section{}, h.failure(ctx, "admit recap", err)
	}
	if !titlePage {
		if err := h.bindAttempt(ctx, v, req); err != nil {
			return companion.Section{}, err
		}
	}
	in, err := h.planInput(ctx, v, title, playing, req.Kind == companion.KindSoFar)
	if err != nil {
		return companion.Section{}, h.failure(ctx, "load recap plan input", err)
	}
	in.Kind, in.At = req.Kind, req.At
	if req.Kind == KindEpisode {
		in.Kind = companion.KindPreviously
	}
	if titlePage {
		in.At = target.Resume()
	}
	in.AppLanguage = h.appLanguage(ctx, v, req.AppLanguage)
	plan, err := h.buildPlan(in)
	if err != nil {
		return companion.Section{}, err
	}
	var sec companion.Section
	if req.Kind == KindEpisode {
		sec, err = h.requestEpisode(ctx, plan, req.EpisodeID)
	} else {
		sec, err = h.Recaps.Request(ctx, plan)
	}
	switch {
	case err == nil:
		return sec, nil
	case errors.Is(err, companion.ErrLibraryOff), errors.Is(err, companion.ErrNoProvider):
		return companion.Section{}, err
	default:
		return companion.Section{}, h.failure(ctx, "request recap", err)
	}
}

// requestEpisode opens one episode of plan and answers it as a section: ready
// with its events, or not started when nothing is noted in it yet.
func (h *WatchCompanionHandler) requestEpisode(ctx context.Context, plan companion.RecapPlan, episode string) (companion.Section, error) {
	item, err := h.Recaps.RequestEpisode(ctx, plan, episode)
	if errors.Is(err, companion.ErrNoEpisode) {
		return companion.Section{}, fieldError("episode_id", "expected an episode that Previously on covers for this file")
	}
	if err != nil {
		return companion.Section{}, err
	}
	sec := companion.Section{State: companion.SectionNotStarted, Language: plan.Language(), Translation: item.Translation}
	if len(item.Events) > 0 {
		sec.State, sec.Bullets = companion.SectionReady, item.Bullets()
		sec.Episodes = map[string]catalog.RecapEpisode{item.Episode.ContentID: item.Episode}
	}
	return sec, nil
}

// charge takes one request from the allowance under key, answering 429 with
// refusal once it is spent.
func (h *WatchCompanionHandler) charge(ctx context.Context, key string, rate ratelimit.Rate, refusal string) error {
	res := h.Limiter.Allow(ctx, key, rate)
	if res.Allowed {
		return nil
	}
	e := apiError(http.StatusTooManyRequests, "rate_limited", refusal)
	e.RetryAfter = max(int(math.Ceil(res.RetryAfter.Seconds())), 1)
	return e
}

// attemptPosition is the last reported position of the playback attempt
// attemptID, when it is the viewer's own live attempt at file fileID: the same
// account and profile, neither stopped nor expired, playing this file, with an
// accepted progress sample. Expiry is the store's call (the shared store
// compares with the database's clock, since each node has its own), so an
// expired attempt is not found. ok is false for any attempt that fails; err is
// a failed read.
func (h *WatchCompanionHandler) attemptPosition(ctx context.Context, v ItemViewer, attemptID string, fileID int) (position float64, ok bool, err error) {
	rec, err := h.Attempts.GetAttemptByPlaybackAttemptID(ctx, attemptID)
	if errors.Is(err, playback.ErrSessionNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if rec.UserID != v.accountID(ctx) || rec.ProfileID != v.ProfileID ||
		rec.StoppedAt != nil || rec.EffectiveMediaFileID != fileID || rec.LastSample == nil {
		return 0, false, nil
	}
	return rec.LastSample.Position, true, nil
}

// attemptRefused is the one answer to a playback attempt that does not bind the
// request, so a caller learns nothing of another viewer's attempts.
func attemptRefused() error {
	return fieldError("playback_attempt_id", "expected a live playback attempt of this profile that is playing this file")
}

// bindAttempt checks the request's playback attempt (attemptPosition). A "So
// far" request must also name a position within companion.PointBinding of the
// attempt's last sample, so a point cannot be asked for where the viewer is
// not.
func (h *WatchCompanionHandler) bindAttempt(ctx context.Context, v ItemViewer, req WatchRecapRequest) error {
	position, ok, err := h.attemptPosition(ctx, v, req.AttemptID, req.FileID)
	if err != nil {
		return h.failure(ctx, "read playback attempt", err)
	}
	if !ok {
		return attemptRefused()
	}
	if req.Kind == companion.KindSoFar && math.Abs(req.At.Seconds()-position) > companion.PointBinding.Seconds() {
		return fieldError("at_seconds", "expected a position within 30 seconds of the playback attempt's last progress report")
	}
	return nil
}

// Ask answers a question about the story up to the viewer's playhead in file
// req.FileID of title id. Under one askTimeout it applies, in this order: the
// access rule (404), the library and provider (409), the playback attempt (a
// validation failure), then one read of the playing file's transcript. A
// transcript still being built is answered "preparing", charged to the poll
// allowance. Anything else takes one of the node's Ask places (503 when all are
// taken) and only then the paid allowance (429), before any other file is read.
func (h *WatchCompanionHandler) Ask(ctx context.Context, v ItemViewer, id string, req WatchAskRequest) (WatchAskView, error) {
	bound := h.AskDeadline
	if bound == nil {
		bound = func(ctx context.Context, cause error) (context.Context, context.CancelFunc) {
			return context.WithTimeoutCause(ctx, askTimeout, cause)
		}
	}
	ctx, cancel := bound(ctx, errAskDeadline)
	defer cancel()
	view, err := h.ask(ctx, v, id, req)
	if err != nil {
		return WatchAskView{}, askFailure(ctx, err)
	}
	return view, nil
}

func (h *WatchCompanionHandler) ask(ctx context.Context, v ItemViewer, id string, req WatchAskRequest) (WatchAskView, error) {
	title, playing, err := h.playing(ctx, v, id, req.FileID)
	if err != nil {
		return WatchAskView{}, err
	}
	if err := h.Recaps.Admit(ctx, playing.File.MediaFolderID); err != nil {
		if askNotAllowed(err) {
			return WatchAskView{}, err
		}
		return WatchAskView{}, askUnread(ctx, "admit", err)
	}
	position, ok, err := h.attemptPosition(ctx, v, req.AttemptID, req.FileID)
	if err != nil {
		return WatchAskView{}, askUnread(ctx, "read playback attempt", err)
	}
	if !ok || req.At > position || req.At < position-askBehind {
		return WatchAskView{}, attemptRefused()
	}
	languages, err := h.Lister.Languages(ctx, []*models.MediaFile{playing.File})
	if err != nil {
		return WatchAskView{}, askUnread(ctx, "list playing languages", err)
	}
	offered := languages[playing.File.ID]
	read, err := h.Recaps.AskPlaying(ctx, playing.File, offered)
	if err != nil {
		return WatchAskView{}, err
	}
	view := WatchAskView{PlayingSubtitles: read.Status, Movie: playing.EpisodeID == ""}
	if read.Status == dialogue.FilePreparing {
		if err := h.charge(ctx, watchAskPollLimiterKey(v.accountID(ctx)), watchAskPollRate, "Too many questions; try again shortly."); err != nil {
			return WatchAskView{}, err
		}
		return view, nil
	}
	release, err := h.Recaps.AdmitAsk()
	if err != nil {
		return WatchAskView{}, err
	}
	defer release()
	if err := h.charge(ctx, watchAskLimiterKey(v.accountID(ctx)), watchAskRate, "Too many questions; try again shortly."); err != nil {
		return WatchAskView{}, err
	}
	in, err := h.askInput(ctx, v, id, title, playing)
	if err != nil {
		return WatchAskView{}, askUnread(ctx, "load ask plan input", err)
	}
	// The plan reads in the language the playing file was just read in.
	in.Languages[playing.File.ID] = offered
	in.At = time.Duration(math.Round(req.At * float64(time.Second)))
	plan, err := companion.BuildAskPlan(in)
	if err != nil {
		return WatchAskView{}, h.eligibility(err)
	}
	view.AskResult, err = h.Recaps.Ask(ctx, plan, read, req.Question)
	if err != nil {
		return WatchAskView{}, err
	}
	return view, nil
}

// askInput loads what an Ask's plan chooses from: for an episode, its series'
// files the viewer may play and the episodes before it; for a movie, the
// movie's own files.
func (h *WatchCompanionHandler) askInput(ctx context.Context, v ItemViewer, id string, title catalog.DialogueTitle, playing catalog.DialogueFile) (companion.AskInput, error) {
	in := companion.AskInput{Playing: playing, Access: v.Access}
	episodes := h.items.episodeRepo
	if playing.EpisodeID == "" {
		in.Files, in.MovieID = title.Files, id
	} else if err := h.askSeries(ctx, v, title, playing, &in); err != nil {
		return companion.AskInput{}, err
	}
	files := []*models.MediaFile{playing.File}
	for _, f := range in.Files {
		files = append(files, f.File)
	}
	ids := make([]int, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	var err error
	if in.Serves, err = episodes.ServedEpisodes(ctx, ids); err != nil {
		return companion.AskInput{}, err
	}
	if in.Languages, err = h.Lister.Languages(ctx, files); err != nil {
		return companion.AskInput{}, err
	}
	return in, nil
}

// askSeries adds to in what an episode's plan chooses from: its series' files
// the viewer may play and the episodes before the playing one.
func (h *WatchCompanionHandler) askSeries(ctx context.Context, v ItemViewer, title catalog.DialogueTitle, playing catalog.DialogueFile, in *companion.AskInput) error {
	episodes := h.items.episodeRepo
	episode, err := episodes.GetByID(ctx, playing.EpisodeID)
	if err != nil {
		return err
	}
	series, err := h.seriesOf(ctx, v, title, episode.SeriesID)
	if err != nil {
		return err
	}
	in.Files = series.Files
	in.Earlier, err = episodes.EarlierSeriesEpisodes(ctx, episode.SeriesID, playing.Season, playing.Episode)
	return err
}

// askNotAllowed reports whether err says Ask is off here: the library, no
// provider, or a ChatGPT plan that cannot send now.
func askNotAllowed(err error) bool {
	for _, reason := range []error{companion.ErrLibraryOff, companion.ErrNoProvider,
		chatgpt.ErrUsageLimited, chatgpt.ErrSignInRequired, llm.ErrPlanIneligible} {
		if errors.Is(err, reason) {
			return true
		}
	}
	return false
}

// askUnread is a failed read of an Ask's own, answered as dialogueReadError
// answers. Like the Ask's other log lines, its line holds no error text.
func askUnread(ctx context.Context, step string, err error) error {
	if ctx.Err() == nil {
		slog.WarnContext(ctx, "dialogue ask could not read", "component", "dialogue", "step", step)
	}
	return dialogueReadError(err, askFailed)
}

// askFailure is the answer to an Ask that ended with err: a refusal or a failed
// read's answer as it is, a database error of the companion's as
// dialogueReadError answers it, a failure a later try may get past as 503 with
// Retry-After, else 500. ctx is the Ask's: once its deadline passed it answers
// 503, and once the client left ctx's error.
func askFailure(ctx context.Context, err error) error {
	switch {
	case errors.Is(context.Cause(ctx), errAskDeadline):
		return askLater()
	case ctx.Err() != nil:
		return ctx.Err()
	case askNotAllowed(err):
		return err
	}
	if _, ok := errors.AsType[*APIError](err); ok {
		return err
	}
	if _, ok := errors.AsType[*pgconn.PgError](err); ok {
		return dialogueReadError(err, askFailed)
	}
	for _, temporary := range []error{companion.ErrAskUnavailable, companion.ErrQueueFull,
		dialogue.ErrBusy, companion.ErrProviderChanged, companion.ErrSourceGone} {
		if errors.Is(err, temporary) {
			return askLater()
		}
	}
	return apiError(http.StatusInternalServerError, "internal_error", askFailed)
}

func askLater() error {
	e := apiError(http.StatusServiceUnavailable, "dependency_unavailable", "Silo cannot answer right now; try again shortly.")
	e.RetryAfter = dialogueRetryAfter
	return e
}

// buildPlan plans in, answering 404 for a playing file the viewer may not
// read.
func (h *WatchCompanionHandler) buildPlan(in companion.PlanInput) (companion.RecapPlan, error) {
	plan, err := companion.BuildPlan(in)
	if err != nil {
		return companion.RecapPlan{}, h.eligibility(err)
	}
	return plan, nil
}

func (h *WatchCompanionHandler) eligibility(err error) error {
	if errors.Is(err, companion.ErrNotEligible) {
		return apiError(http.StatusNotFound, "not_found", "File not found")
	}
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to plan the recap")
}

// bingeHidden is the binge rule: the viewer finished the episode shown just
// before this one, across a season boundary, less than bingeWindow ago by the
// database's clock. A profile whose watch state cannot be read is not binging.
func (h *WatchCompanionHandler) bingeHidden(ctx context.Context, v ItemViewer, in companion.PlanInput) bool {
	previous, ok := in.PreviousEpisode()
	if !ok {
		return false
	}
	store, profileID, ok := h.items.viewerUserStore(ctx, v)
	if !ok {
		return false
	}
	finished, err := finishedAt(ctx, store, profileID, previous.ContentID)
	var age time.Duration
	if err == nil && !finished.IsZero() {
		age, err = h.Recaps.Age(ctx, finished)
	}
	if err != nil {
		slog.WarnContext(ctx, "read watch state for the binge rule", "component", "dialogue", "error", err)
		return false
	}
	return !finished.IsZero() && age < bingeWindow
}

// away reports whether the viewer started the title target plays from and has
// not watched it for awayWindow by the database's clock. For an episode, any
// play in its season or the one before counts, so a viewer who jumps around is
// not away. On an episode's own page the viewer must also be at that episode
// (reached). A profile whose watch state cannot be read is not away.
func (h *WatchCompanionHandler) away(ctx context.Context, v ItemViewer, in companion.PlanInput, target PlayTarget, episodePage bool) bool {
	store, profileID, ok := h.items.viewerUserStore(ctx, v)
	if !ok {
		return false
	}
	ids := []string{target.ContentID}
	for _, e := range slices.Concat(in.Seasons.Current, in.Seasons.Previous) {
		ids = append(ids, e.ContentID)
	}
	rows, err := userstore.ListProgressWithCompletedHistory(ctx, store, profileID, ids)
	if err == nil && episodePage && !reached(rows, in, target) {
		return false
	}
	var last time.Time
	for _, row := range rows {
		if !row.Completed && row.PositionSeconds <= 0 {
			continue // marked unwatched
		}
		at := row.UpdatedAtTime
		// A finished play folded in from the history moves only UpdatedAt.
		if parsed, perr := time.Parse(time.RFC3339Nano, row.UpdatedAt); perr == nil && parsed.After(at) {
			at = parsed
		}
		if at.After(last) {
			last = at
		}
	}
	var age time.Duration
	if err == nil && !last.IsZero() {
		age, err = h.Recaps.Age(ctx, last)
	}
	if err != nil {
		slog.WarnContext(ctx, "read watch state for the catch up offer", "component", "dialogue", "error", err)
		return false
	}
	return !last.IsZero() && age >= awayWindow
}

// reached reports whether the viewer is at the episode target: they stopped in
// it, or finished the one shown just before it and not this one. The page of
// any other episode can be ahead of them, where its recap would tell what they
// have not seen.
func reached(rows map[string]userstore.WatchProgress, in companion.PlanInput, target PlayTarget) bool {
	own := rows[target.ContentID]
	if target.ResumeSeconds > 0 || !own.Completed && own.PositionSeconds > 0 {
		return true
	}
	previous, ok := in.PreviousEpisode()
	return ok && !own.Completed && rows[previous.ContentID].Completed
}

// finishedAt is when the profile last finished item: the zero time when it has
// not. The history says when, since a later partial rewatch moves the progress
// row's time and adds no completed play. A completion that left no history row
// has only the progress row's time.
func finishedAt(ctx context.Context, store userstore.UserStore, profileID, item string) (time.Time, error) {
	plays, err := store.ListCompletedHistoryItems(ctx, userstore.CompletedHistoryItemQuery{
		ProfileID:    profileID,
		MediaItemIDs: []string{item},
	})
	if err != nil {
		return time.Time{}, err
	}
	if len(plays) > 0 {
		return time.Parse(time.RFC3339Nano, plays[0].WatchedAt)
	}
	progress, err := store.ListProgressByMediaItems(ctx, profileID, []string{item})
	if err != nil {
		return time.Time{}, err
	}
	p, ok := progress[item]
	switch {
	case !ok || !p.Completed:
		return time.Time{}, nil
	case !p.UpdatedAtTime.IsZero():
		return p.UpdatedAtTime, nil
	}
	return time.Parse(time.RFC3339Nano, p.UpdatedAt)
}

// failure logs err and answers dialogueReadError, or the error a busy server
// and a stopped request answer. An error already answered passes through, as
// does a point before companion.MinSoFarPoint, for the v2 layer to place at
// the member that named it.
func (h *WatchCompanionHandler) failure(ctx context.Context, what string, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, companion.ErrPointTooEarly), errors.As(err, new(*APIError)):
		return err
	case errors.Is(err, dialogue.ErrBusy), errors.Is(err, companion.ErrQueueFull):
		e := apiError(http.StatusServiceUnavailable, "dependency_unavailable", "Silo is busy preparing recaps; try again shortly.")
		e.RetryAfter = dialogueRetryAfter
		return e
	}
	slog.ErrorContext(ctx, "watch companion failed", "component", "dialogue", "step", what, "error", err)
	return dialogueReadError(err, "Failed to read the recap")
}
