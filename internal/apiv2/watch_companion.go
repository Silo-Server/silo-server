package apiv2

import (
	"context"
	"math"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

const (
	opGetWatchDialogueLines = "getWatchDialogueLines"
	locationQueryAt         = "query.at"
	locationQueryLanguage   = "query.language"
	// watchPlayheadMaxSeconds bounds a playhead well past any video and well
	// inside what a time.Duration holds.
	watchPlayheadMaxSeconds = 1_000_000
	watchCompanionDomain    = "Watch Companion"
)

// WatchCompanionService is the slice of *handlers.CatalogResourceHandler that
// the Watch Companion's reads use. It is nil while dialogue is off.
type WatchCompanionService interface {
	WatchDialogueLines(ctx context.Context, v handlers.ItemViewer, id string, fileID int, at time.Duration, language string) (companion.LinesResult, error)
}

// WatchCompanionCapability reports what the Watch Companion offers the viewer.
type WatchCompanionCapability struct {
	Capability
	JustSaid     bool   `json:"just_said" doc:"Whether the Just said read answers: the capability is available. It needs no AI provider"`
	Recaps       bool   `json:"recaps" doc:"Whether the viewer can ask for recaps: the capability is available, a text provider is set and working, and the session is not a granted app"`
	Ask          bool   `json:"ask" required:"false" doc:"Whether the viewer can ask a question about the story: the capability is available, a text provider is set and working, and the session is not a granted app"`
	TextProvider string `json:"text_provider" enum:"none,set,unknown" doc:"Whether the server has an AI text provider, for the disclosure of what recaps and questions send. none: the settings were read and name no usable text provider (none is selected, or the selected one lacks a model or endpoint), so no subtitle text is sent. set: a provider is selected, including a ChatGPT account that is usage-paused, needs sign-in or is plan-ineligible; recaps and questions send subtitle text to it once it works, and recaps and ask may be false meanwhile. unknown: the provider settings could not be read; show the disclosure that a provider may be set"`
}

// WatchCompanionCapabilityOutput is the getWatchCompanionCapability response.
type WatchCompanionCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         WatchCompanionCapability
}

// WatchDialogueLinesInput is the getWatchDialogueLines request.
type WatchDialogueLinesInput struct {
	ID       string  `path:"id" doc:"The movie or episode playing, or the series it belongs to" example:"episode:example-s03e15"`
	FileID   ID      `query:"file_id" required:"true" doc:"The file playing; it must be one the viewer may play under the item" example:"48213"`
	At       float64 `query:"at" required:"true" minimum:"0" maximum:"1000000" doc:"The playhead, in seconds from the start of the video" example:"1120.5"`
	Language string  `query:"language" doc:"BCP 47 tag of the active subtitle track's language. Without subtitles on the file in it that the server can read (or absent), the profile's subtitle language is read, then the file's recap language: English when the file has English subtitles the server can read, else the title's original language, else the one that translates best" example:"en"`
}

// WatchDialogueLine is one line just said.
type WatchDialogueLine struct {
	StartSeconds float64 `json:"start_seconds" doc:"When the line appears, in seconds from the start of the video; replay from one second before" example:"1119.8"`
	EndSeconds   float64 `json:"end_seconds" doc:"When the line goes away" example:"1122.1"`
	Text         string  `json:"text" doc:"The line as subtitles show it, markup removed" example:"So that's it, we're stranded?"`
}

// WatchDialogueLines is the getWatchDialogueLines response.
type WatchDialogueLines struct {
	State    string              `json:"state" enum:"ready,preparing,failed,no_subtitles" doc:"ready: lines holds what was just said, possibly none; preparing: the file's subtitles are being read, ask again soon; failed: the file's subtitles could not be read and the server tries again later; no_subtitles: the file has none in the language that the server can read"`
	Lines    []WatchDialogueLine `json:"lines" doc:"Up to three lines that ended in the 30 seconds before the playhead, oldest first, a repeated line once. Empty, never null"`
	Language string              `json:"language,omitempty" doc:"The subtitle language read, as a BCP 47 tag" example:"en"`
	Fallback bool                `json:"fallback" doc:"True when the language read is not the viewer's first choice: the profile's subtitle language answered because the file has no subtitles in the asked one that the server can read, or the file's recap language answered because it has none in either. language names the one read"`
}

// WatchDialogueLinesOutput is the getWatchDialogueLines response.
type WatchDialogueLinesOutput struct {
	Body WatchDialogueLines
}

func registerWatchCompanion(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/watch-companion", "getWatchCompanionCapability", "watch",
		"Whether this server offers the Watch Companion to the viewer, and which of its reads answer.")), grantedCapability), reg.getWatchCompanionCapability)
	lines := withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/watch/{id}/dialogue/lines", opGetWatchDialogueLines, "watch",
		"What was just said: the last lines of the playing file's transcript that ended in the 30 seconds before the playhead.")), grantedCatalogRead)
	lines.Errors = append(lines.Errors, http.StatusConflict)
	Register(reg, lines, reg.getWatchDialogueLines)
	registerWatchRecaps(reg, NewCursors(reg.deps.CursorSecret))
	registerWatchAsk(reg)
}

// watchCompanionState is the state of the Watch Companion on this server.
func (reg *Registry) watchCompanionState() string {
	switch {
	case reg.deps.WatchCompanionEnabled == nil || !reg.deps.WatchCompanionEnabled():
		return StateDisabled
	case reg.deps.WatchCompanion == nil:
		return StateNotConfigured
	default:
		return StateAvailable
	}
}

func (reg *Registry) getWatchCompanionCapability(ctx context.Context, _ *CapabilityInput) (*WatchCompanionCapabilityOutput, error) {
	state := reg.watchCompanionState()
	provider, recaps, ask := reg.watchTextProvider(ctx, state)
	return &WatchCompanionCapabilityOutput{Body: WatchCompanionCapability{
		Capability:   Capability{State: state},
		JustSaid:     state == StateAvailable,
		Recaps:       recaps,
		Ask:          ask,
		TextProvider: provider,
	}}, nil
}

func (reg *Registry) getWatchDialogueLines(ctx context.Context, in *WatchDialogueLinesInput) (*WatchDialogueLinesOutput, error) {
	if state := reg.watchCompanionState(); state != StateAvailable {
		return nil, CapabilityProblem(state, watchCompanionDomain)
	}
	if reg.deps.CatalogAccess == nil {
		return nil, unavailable("catalog")
	}
	fileID, p := in.FileID.positive(locationQueryFile)
	if p != nil {
		return nil, p
	}
	// The negated comparison also refuses NaN.
	if !(in.At >= 0 && in.At <= watchPlayheadMaxSeconds) {
		return nil, validationProblem(locationQueryAt, codeOutOfRange, "expected a playhead of 0 to 1000000 seconds")
	}
	var language string
	if in.Language != "" {
		var err error
		if language, err = subtitles.NormalizeLanguageCode(in.Language); err != nil {
			return nil, validationProblem(locationQueryLanguage, codeInvalid, "expected a BCP 47 language tag")
		}
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	at := time.Duration(math.Round(in.At * float64(time.Second)))
	res, err := reg.deps.WatchCompanion.WatchDialogueLines(ctx, viewer, in.ID, fileID, at, language)
	if err != nil {
		return nil, serviceProblem(err)
	}
	lines := make([]WatchDialogueLine, len(res.Lines))
	for i, l := range res.Lines {
		lines[i] = WatchDialogueLine{StartSeconds: dialogueSeconds(l.Start), EndSeconds: dialogueSeconds(l.End), Text: l.Text}
	}
	return &WatchDialogueLinesOutput{Body: WatchDialogueLines{
		State: string(res.Status), Lines: lines, Language: res.Language, Fallback: res.Fallback,
	}}, nil
}

// dialogueSeconds is d in seconds with millisecond precision.
func dialogueSeconds(d time.Duration) float64 { return float64(d.Milliseconds()) / 1000 }
