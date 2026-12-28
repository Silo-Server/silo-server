package companion

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// unbuiltText is a store with no transcript and sources that count the files
// they are asked to look at: a look can stat a sidecar on slow storage.
type unbuiltText struct{ looked int }

func (*unbuiltText) Status(context.Context, []int, string) (map[int]dialogue.Row, time.Time, error) {
	return nil, time.Time{}, nil
}

func (u *unbuiltText) Current(_ context.Context, files []*models.MediaFile, _ string, _ map[int]dialogue.Source) (map[int]dialogue.Source, map[int]bool, error) {
	u.looked += len(files)
	out := map[int]dialogue.Source{}
	for _, f := range files {
		out[f.ID] = dialogue.Source{Chosen: &dialogue.SourceRef{Kind: dialogue.KindEmbedded}}
	}
	return out, nil, nil
}

// TestEarlierLooksAtThePageItShows: the player asks on every poll whether an
// earlier episode has something to show, so a long season must not have every
// file looked at to answer it.
func TestEarlierLooksAtThePageItShows(t *testing.T) {
	plan := RecapPlan{kind: KindPreviously, language: "en", library: 1}
	for n := 1; n <= 500; n++ {
		synopsis := fmt.Sprintf("Synopsis %d.", n)
		if n == 500 {
			synopsis = "" // nothing to show, so the page goes on to the one before
		}
		plan.sources = append(plan.sources, Source{
			Episode: catalog.RecapEpisode{ContentID: fmt.Sprintf("e%d", n), Season: 1, Number: n},
			File:    &models.MediaFile{ID: n}, Synopsis: synopsis,
		})
	}
	text := &unbuiltText{}
	svc := NewService(Config{Status: text, Sources: text, Consent: Consent{
		Enabled: func(context.Context) (bool, error) { return true, nil }, Libraries: &libraryFake{open: true},
	}})

	first, err := svc.Earlier(t.Context(), plan, nil, 3)
	if err != nil {
		t.Fatal(err)
	}
	next, err := svc.Earlier(t.Context(), plan, &Place{Season: 1, Number: 497}, 3)
	if err != nil {
		t.Fatal(err)
	}
	var shown []int
	for _, item := range append(first, next...) {
		shown = append(shown, item.Episode.Number)
	}
	if want := "[499 498 497 496 495 494]"; fmt.Sprint(shown) != want {
		t.Fatalf("two pages show episodes %v, want %s", shown, want)
	}
	if text.looked > 9 {
		t.Fatalf("two pages of 3 looked at %d files, want at most the 9 of the pages they read", text.looked)
	}
}
