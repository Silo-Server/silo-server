package api

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
)

func TestLiveWorkerOnlyDoesNotRunOnAPI(t *testing.T) {
	cfg := &config.Config{}
	cfg.Playback.Routing.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
	core := &liveTV{}
	if err := buildLiveTVHLS(Dependencies{Config: cfg}, core); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := startLiveTVHLS(ctx, core); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		if err := closeLiveTVHLS(context.Background(), core); err != nil {
			t.Error(err)
		}
	}()
	ring := hub.NewRing()
	defer ring.Close()
	_, err := core.Packager.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest-worker-only", Plan: livetv.RenditionPlan{VideoCodec: "h264"}, Input: ring.Reader})
	if full, ok := errors.AsType[*livetv.LimitError](err); !ok || full.Scope != livetv.LimitConversions {
		t.Fatalf("worker required but unavailable: %v", err)
	}
}
