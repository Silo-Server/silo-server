package channellogo

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// A source or guide source that is off, as a fresh read finds it, is never
// reached: SourceRequests answers errSourceOff, whatever the candidate says.
func TestSourceRequestsReachOnlySourcesThatAreOn(t *testing.T) {
	ctx := context.Background()
	sources, guides := livetvfake.NewSourceStore(), livetvfake.NewGuideStore()
	name, on, off := "Made up", true, false
	source, err := sources.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name, Enabled: &off,
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://lists.example/list")}}}})
	if err != nil {
		t.Fatal(err)
	}
	guide, err := guides.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &off,
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("http://guide.example/guide")}}})
	if err != nil {
		t.Fatal(err)
	}
	requests := SourceRequests{Sources: func() livetv.SourceStore { return sources }, Guides: func() livetv.GuideStore { return guides }}
	logo := livetv.NewSecret("http://logos.example/a.png")
	playlist := Candidate{Address: logo, Origin: OriginPlaylist, SourceID: source.ID}
	icon := Candidate{Address: logo, Origin: OriginGuide, SourceID: guide.ID}
	for what, c := range map[string]Candidate{"a source": playlist, "a guide source": icon} {
		if _, err := requests.Request(ctx, c); !errors.Is(err, errSourceOff) {
			t.Errorf("%s that is off: %v, want errSourceOff", what, err)
		}
	}
	if _, err := sources.UpdateSource(ctx, source.ID, source.Revision, livetv.SourceEdit{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	if _, err := guides.UpdateGuideSource(ctx, guide.ID, guide.Revision, livetv.GuideSourceEdit{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]Candidate{"a source": playlist, "a guide source": icon} {
		if _, err := requests.Request(ctx, c); err != nil {
			t.Errorf("%s that is on: %v", what, err)
		}
	}
}

// A fetch of a candidate marked as a source that is off asks nothing of the
// source: not its request, not its address.
func TestAFetchForASourceThatIsOffAsksNothing(t *testing.T) {
	f := newFetcher()
	f.requests = func(context.Context, Candidate) (Request, error) {
		t.Fatal("the source of a candidate that is off was read for a request")
		return Request{}, nil
	}
	j := &job{digest: "d", candidate: Candidate{Address: livetv.NewSecret("http://logos.example/a.png"), Origin: OriginPlaylist,
		SourceID: "s", SourceOff: true}}
	if err := f.get(context.Background(), j); !errors.Is(err, errSourceOff) {
		t.Fatalf("%v, want errSourceOff", err)
	}
}

func TestQueuedArtworkCannotUseReplacementGuide(t *testing.T) {
	ctx := t.Context()
	guides := livetvfake.NewGuideStore()
	guide, err := guides.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new("Guide"), Enabled: new(true), Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("https://guide.example/guide")}}})
	if err != nil {
		t.Fatal(err)
	}
	requests := SourceRequests{Guides: func() livetv.GuideStore { return guides }}
	candidate := Candidate{Origin: OriginGuide, SourceID: guide.ID, Stamp: "1/0", Address: livetv.NewSecret("http://local.example:9191/logo")}
	if _, err := requests.Request(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	_, err = guides.UpdateGuideSource(ctx, guide.ID, guide.Revision, livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("http://local.example:9191/guide")}, AllowPrivate: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := requests.Request(ctx, candidate); !errors.Is(err, errSourceOff) {
		t.Fatalf("obsolete guide artwork accepted a replacement configuration: %v", err)
	}
}
