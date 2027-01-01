package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/imagesize"
)

const (
	opAskWatchCompanion = "askWatchCompanion"

	reasonRefusedAsk = "refused by decision: a question spends the server's AI budget"

	// A question's length bounds, in code points, once trimmed.
	watchQuestionMinRunes = 3
	watchQuestionMaxRunes = 300

	// watchAskRetrySeconds is when a "preparing" answer says to ask again.
	watchAskRetrySeconds = 3

	watchAskReady     = "ready"
	watchAskPreparing = "preparing"
)

var grantedRefusedAsk = grantedApp(decideRefused(reasonRefusedAsk))

// WatchAskRequestBody is the askWatchCompanion body.
type WatchAskRequestBody struct {
	FileID            ID      `json:"file_id" doc:"The file playing; it must be one the viewer may play under the item" example:"48213"`
	PlaybackAttemptID string  `json:"playback_attempt_id" minLength:"1" maxLength:"200" doc:"The viewer's live playback attempt at file_id"`
	AtSeconds         float64 `json:"at_seconds" minimum:"0" maximum:"1000000" doc:"The playhead the question is about, in seconds from the start of the video. It must not be ahead of the attempt's last progress report, nor more than 30 seconds behind it" example:"862.4"`
	Question          string  `json:"question" doc:"3 to 300 characters (Unicode code points), not counting spaces at either end; valid UTF-8" example:"Why did they leave the city?"`
}

// WatchAskInput is the askWatchCompanion request. RawBody is checked for
// UTF-8, which decoding Body would repair unseen.
type WatchAskInput struct {
	ID      string `path:"id" doc:"The movie or episode playing, or the series it belongs to" example:"episode:example-s03e15"`
	RawBody []byte
	Body    WatchAskRequestBody
}

// WatchAskSource is one line an answer cites.
type WatchAskSource struct {
	N            int     `json:"n" doc:"The pin number in answer" example:"1"`
	FileID       ID      `json:"file_id" doc:"The file the line is in" example:"48213"`
	ContentID    string  `json:"content_id" doc:"The episode the file plays, or the movie" example:"episode:example-s03e14"`
	Season       *int    `json:"season,omitempty" doc:"The episode's season; absent for a movie" example:"3"`
	Episode      *int    `json:"episode,omitempty" doc:"The episode's number; absent for a movie" example:"14"`
	Part         *int    `json:"part,omitempty" doc:"The part of a split movie the file plays; absent unless the movie is split" example:"1"`
	StartSeconds float64 `json:"start_seconds" doc:"When the line appears, in seconds from the start of the file" example:"1119.8"`
	Text         string  `json:"text" doc:"The line as it was offered to the AI provider, markup removed" example:"So that's it, we're stranded?"`
}

// WatchAskCoverage is how much of the story an answer was read from.
type WatchAskCoverage struct {
	EpisodesTotal    int    `json:"episodes_total" doc:"Earlier episodes in reach that have a file the viewer may play in this library; for a split movie its earlier parts; 0 for a movie in one file, and while state is preparing" example:"14"`
	EpisodesRead     int    `json:"episodes_read" doc:"Of those, how many had at least one line or stored summary offered to the AI provider for this question" example:"9"`
	Partial          bool   `json:"partial" doc:"Whether episodes_read is below episodes_total"`
	PlayingSubtitles string `json:"playing_subtitles" enum:"ready,preparing,none,failed" doc:"The playing file's subtitles. ready: read; preparing: being read; none: it has none the server can read; failed: they could not be read. With none or failed the answer comes from earlier episodes alone"`
}

// WatchAsk is the askWatchCompanion response.
type WatchAsk struct {
	State             string           `json:"state" enum:"ready,preparing" doc:"preparing: the playing file's subtitles are being read and nothing was sent to the AI provider, ask again in retry_after_seconds"`
	RetryAfterSeconds *int             `json:"retry_after_seconds" nullable:"true" doc:"Seconds before asking again while preparing, else null" example:"3"`
	Answer            *string          `json:"answer" nullable:"true" doc:"The answer in the question's language, citing sources as [1], [2] before closing punctuation; null when nothing could be read or the lines do not say"`
	Sources           []WatchAskSource `json:"sources" doc:"One entry per cited line, in the order first cited. Empty, never null"`
	Coverage          WatchAskCoverage `json:"coverage"`
}

// WatchAskOutput is the askWatchCompanion response.
type WatchAskOutput struct {
	Body WatchAsk
}

func registerWatchAsk(reg *Registry) {
	ask := humaOp(http.MethodPost, Prefix+"/watch/{id}/companion/ask", opAskWatchCompanion, "watch",
		"Ask a question about the story up to the playhead. Sends the question and subtitle text up to that point, of this file and the episodes or parts before it, to the server's AI provider. Neither the question nor the answer is stored.")
	ask.DefaultStatus = http.StatusOK
	ask.Errors = []int{http.StatusConflict, http.StatusTooManyRequests, http.StatusServiceUnavailable}
	operation := viewerOperation(ask)
	operation.RetrySafety = RetrySafetyNonRetryable
	Register(reg, withOrigins(operation, grantedRefusedAsk), reg.askWatchCompanion)
}

func (reg *Registry) askWatchCompanion(ctx context.Context, in *WatchAskInput) (*WatchAskOutput, error) {
	svc, p := reg.watchRecaps()
	if p != nil {
		return nil, p
	}
	fileID, p := in.Body.FileID.positive(locationBody + ".file_id")
	if p != nil {
		return nil, p
	}
	question := strings.TrimSpace(strings.Map(controlToSpace, in.Body.Question))
	if n := utf8.RuneCountInString(question); !utf8.Valid(in.RawBody) || n < watchQuestionMinRunes || n > watchQuestionMaxRunes {
		return nil, validationProblem(locationBody+".question", codeInvalid, "expected 3 to 300 characters of valid UTF-8, not counting spaces at either end")
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	view, err := svc.Ask(ctx, viewer, in.ID, handlers.WatchAskRequest{
		FileID: fileID, AttemptID: in.Body.PlaybackAttemptID, At: in.Body.AtSeconds, Question: question,
	})
	if err != nil {
		return nil, watchAskProblem(err)
	}
	return &WatchAskOutput{Body: watchAskOf(view)}, nil
}

// controlToSpace turns a control character, line breaks included, into a space,
// so that a question of nothing else is as empty as one of spaces.
func controlToSpace(r rune) rune {
	if unicode.IsControl(r) {
		return ' '
	}
	return r
}

// watchAskProblem is watchRecapProblem with Ask's own wording for a provider
// that cannot answer, which includes a ChatGPT plan that cannot send now.
func watchAskProblem(err error) *Problem {
	switch {
	case errors.Is(err, companion.ErrNoProvider), errors.Is(err, chatgpt.ErrUsageLimited),
		errors.Is(err, chatgpt.ErrSignInRequired), errors.Is(err, llm.ErrPlanIneligible):
		return NewProblem(TypeCapabilityNotConfigured, "No AI provider can answer questions now.")
	}
	return watchRecapProblem(err)
}

func watchAskOf(view handlers.WatchAskView) WatchAsk {
	out := WatchAsk{
		State:   watchAskReady,
		Sources: make([]WatchAskSource, len(view.Sources)),
		Coverage: WatchAskCoverage{
			EpisodesTotal: view.EpisodesTotal, EpisodesRead: view.EpisodesRead,
			Partial:          view.EpisodesRead < view.EpisodesTotal,
			PlayingSubtitles: string(view.PlayingSubtitles),
		},
	}
	switch view.PlayingSubtitles {
	case dialogue.FileNoSubtitles:
		out.Coverage.PlayingSubtitles = "none"
	case dialogue.FilePreparing:
		retry := watchAskRetrySeconds
		out.State, out.RetryAfterSeconds = watchAskPreparing, &retry
	}
	if view.Text != "" {
		out.Answer = &view.Text
	}
	for i, s := range view.Sources {
		source := WatchAskSource{
			N: s.N, FileID: IDFromInt(int64(s.FileID)), ContentID: s.ContentID,
			StartSeconds: dialogueSeconds(s.Start), Text: s.Text,
		}
		if !view.Movie {
			source.Season, source.Episode = &s.Season, &s.Episode
		}
		if s.Part > 0 {
			source.Part = &s.Part
		}
		out.Sources[i] = source
	}
	return out
}
