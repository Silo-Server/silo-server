package api

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// streamsPart is the part this file's sibling registers, found by name so
// the test wires the real one beside the fakes.
func streamsPart(t *testing.T) liveTVPart {
	t.Helper()
	for _, part := range liveTVParts {
		if part.Name == "streams" {
			return part
		}
	}
	t.Fatal("the streams part is not registered")
	return liveTVPart{}
}

func TestLiveStreamsPartListsWhatTheOtherPartsHold(t *testing.T) {
	streams := streamsPart(t)
	for _, first := range []bool{true, false} {
		var closed []string
		fakes := fakeLiveParts(&closed)
		parts := []liveTVPart{fakes["sources"], fakes["hub"], fakes["packager"], fakes["sessions"], fakes["delivery"]}
		if first {
			parts = append([]liveTVPart{streams}, parts...)
		} else {
			parts = append(parts, streams)
		}
		setLiveParts(t, parts...)
		ctx, cancel := context.WithCancel(t.Context())
		core := buildLiveTV(livetv.NewMemoryJobs(ctx), Dependencies{}, nil, nil, nil)
		done := startLiveTV(ctx, core)
		var v2 apiv2.Dependencies
		core.install(&v2)
		if v2.AdminTVStreams == nil {
			t.Fatalf("built first %v: the stream list is not installed", first)
		}

		viewer := livetv.Viewer{Scope: access.Scope{UserID: 1, ProfileID: "p"}, PlayerInstanceID: "tv"}
		session, err := core.Sessions.Start(ctx, livetv.StartRequest{Viewer: viewer, ChannelID: "a", AttemptID: "t1"})
		if err != nil {
			t.Fatal(err)
		}
		ingests, viewers, _, err := v2.AdminTVStreams.Streams(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(ingests) != 1 || ingests[0].ChannelID != "a" {
			t.Fatalf("built first %v: ingests %+v, want the one for channel a", first, ingests)
		}
		if len(viewers) != 1 || viewers[0].ID != session.ID {
			t.Fatalf("built first %v: viewers %+v, want the session that started", first, viewers)
		}
		cancel()
		<-done
	}
}

func TestLiveStreamsPartAloneIsNotAvailable(t *testing.T) {
	setLiveParts(t, streamsPart(t))
	core := buildLiveTV(livetv.NewMemoryJobs(t.Context()), Dependencies{}, nil, nil, nil)
	var v2 apiv2.Dependencies
	core.install(&v2)
	if v2.AdminTVStreams == nil {
		t.Fatal("the stream list is not installed")
	}
	if _, _, _, err := v2.AdminTVStreams.Streams(t.Context()); !errors.Is(err, livetv.ErrNotAvailable) {
		t.Fatalf("err %v, want ErrNotAvailable", err)
	}
}
