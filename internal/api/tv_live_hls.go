package api

import (
	"context"
	"errors"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
	"github.com/Silo-Server/silo-server/internal/livetv/worker"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// The packaging part of the live core: the planner, the packager and the
// scratch its segments are written to, and the sweeper that holds the
// scratch under tv.scratch_max_bytes.
func init() {
	registerLiveTVPart(liveTVPart{Name: "hls", Build: buildLiveTVHLS, Start: startLiveTVHLS, Close: closeLiveTVHLS})
}

func buildLiveTVHLS(deps Dependencies, core *liveTV) error {
	playbackConfig := func() config.PlaybackConfig {
		if cfg := deps.CurrentConfig(); cfg != nil {
			return cfg.Playback
		}
		return config.PlaybackConfig{TranscodeDir: config.DefaultTranscodeDir}
	}
	ffmpegPath := func() string { return playback.ResolveFFmpegPath(playbackConfig().FFmpegPath) }
	transcodeDir := playbackConfig().TranscodeDir
	if transcodeDir == "" {
		transcodeDir = config.DefaultTranscodeDir
	}

	budget := liveScratchBudget(core)
	scratch := hls.NewScratch(hls.DefaultScratchRoot(transcodeDir), budget, nil)
	planner := hls.NewPlanner()
	packager := hls.NewPackager(hls.Config{
		FFmpegPath: ffmpegPath,
		Scratch:    scratch,
		Planner:    planner,
		Encoder: func(ctx context.Context) (hls.Encoder, func()) {
			cfg := playbackConfig()
			return hls.ResolveEncoder(ctx, cfg.HWAccel, cfg.HWDevice, ffmpegPath())
		},
		ToneMap: func(ctx context.Context, dynamicRange string) string {
			return hls.ResolveToneMap(ctx, dynamicRange, ffmpegPath())
		},
	})
	router := &worker.Router{Local: packager, Planner: planner, Scratch: scratch, Nodes: deps.NodePlanner, Keys: deps.NodeKeys, Playback: playbackConfig, Budget: budget}
	core.Planner, core.Packager, core.Scratch = planner, router, router
	return nil
}

// liveScratchBudget is tv.scratch_max_bytes as the hub part keeps it, or the
// default until the settings were read.
func liveScratchBudget(core *liveTV) func(context.Context) int64 {
	return func(ctx context.Context) int64 {
		if part := core.hubPart; part != nil {
			if s, known := part.settings.Current(ctx); known && s.ScratchMaxBytes > 0 {
				return s.ScratchMaxBytes
			}
		}
		return tv.DefaultSettings().ScratchMaxBytes
	}
}

// Each core has its own instance directory and sweeper. Cancellation stops
// the sweeper. Only the core closes the packager, after the hub has stopped.
func startLiveTVHLS(ctx context.Context, core *liveTV) error {
	packager, _ := core.Packager.(*worker.Router)
	if packager == nil || packager.Scratch == nil {
		return nil
	}
	scratch := packager.Scratch
	if err := scratch.WipeOrphans(); err != nil {
		return err
	}
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		scratch.RunSweeper(ctx, livetv.SegmentSeconds*time.Second)
	}()
	core.stopHLS = func(closing context.Context) error {
		err := packager.Local.Close(closing)
		select {
		case <-swept:
			return errors.Join(err, scratch.Close())
		case <-closing.Done():
			return errors.Join(err, closing.Err())
		}
	}
	return nil
}

func closeLiveTVHLS(ctx context.Context, core *liveTV) error {
	if core.stopHLS == nil {
		return nil
	}
	return core.stopHLS(ctx)
}
