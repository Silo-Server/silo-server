package api

import (
	"context"
	"os"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// The sources part of the live core: where channels come from. It sets the
// source store, the two adapters, tuner discovery, the playlist parser, the
// feeder and the admin source service, and registers the scheduled refresh
// with the task manager when it starts.
func init() {
	registerLiveTVPart(liveTVPart{Name: "sources", Build: buildLiveTVSources, Start: startLiveTVSources, Close: closeLiveTVSources})
}

// The feeder marks an unplayable channel only under the address it opened,
// and clears a mark when a stream plays.
var _ ingest.VersionedLocators = (*sourcestore.Store)(nil)

type liveSourcesPart struct {
	tasks      *taskmanager.TaskManager
	task       *handlers.LiveSourceRefreshTask
	admin      *handlers.LiveSourceAdmin
	registered bool
}

// build makes the part. A server without a database has no sources and
// leaves the part out without a word: the routes answer "not available".
func buildLiveTVSources(deps Dependencies, core *liveTV) error {
	if deps.DB == nil || deps.SecretCipher == nil {
		return nil
	}
	store := sourcestore.New(deps.DB, deps.SecretCipher)
	tuner := ingest.NewTuner()
	core.Sources = store
	core.Adapters = ingest.Adapters{
		tv.SourceKindTuner:    tuner,
		tv.SourceKindPlaylist: ingest.NewPlaylist(os.Getenv(livetv.ImportDirEnv)),
	}
	core.Discoverer = ingest.NewDiscovery(tuner)
	// The feeder reads the store and the adapters from the core on each
	// dial, as every part reads its neighbors.
	// The store is also the record of channels the server cannot play.
	core.Playability = store
	feeder := ingest.NewFeeder(func() livetv.SourceStore { return core.Sources }, func() livetv.Adapters { return core.Adapters })
	feeder.Playability = func() livetv.Playability { return core.Playability }
	core.Feeder = feeder
	admin := handlers.NewLiveSourceAdmin(store, &core.Parts, core.Events)
	core.SourceAdmin = admin
	p := &core.sourcesPart
	p.tasks, p.task, p.admin = deps.TaskManager, handlers.NewLiveSourceRefreshTask(admin), admin
	return nil
}

// start registers the scheduled refresh, which also refreshes, at the
// server's start, every source whose channels lost their addresses in a
// restore.
func startLiveTVSources(_ context.Context, core *liveTV) error {
	p := &core.sourcesPart
	// Turning live channels on reads restored addresses back at once; the
	// task's own pass does it too, on or off.
	if p.admin != nil {
		core.OnLiveEnabled(p.admin.RefreshRestored)
	}
	if p.tasks != nil && p.task != nil {
		p.tasks.Register(p.task)
		p.registered = true
	}
	return nil
}

func closeLiveTVSources(_ context.Context, core *liveTV) error {
	p := &core.sourcesPart
	if p.registered {
		p.tasks.Unregister(handlers.LiveSourceRefreshTaskKey)
		p.registered = false
	}
	return nil
}
