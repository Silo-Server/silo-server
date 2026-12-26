package api

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livehistory"
)

// The history part of the live core: a history row for each live session
// once it ends, for the admin insights. The session store records every
// end, including refused starts.
//
// It closes after every other part (CloseLast), so the sessions the hub ends
// at shutdown are written.
func init() {
	registerLiveTVPart(liveTVPart{Name: "history", Build: buildLiveTVHistory, Start: startLiveTVHistory, Close: closeLiveTVHistory,
		CloseLast: true})
}

func buildLiveTVHistory(deps Dependencies, core *liveTV) error {
	if deps.DB == nil {
		return nil
	}
	recorder := livehistory.New(deps.DB, slog.Default())
	core.History, core.HistoryReader = recorder, recorder
	return nil
}

// historySetter is a session store that tells a history of every end.
type historySetter interface {
	SetHistory(livetv.LiveHistory)
}

func startLiveTVHistory(ctx context.Context, core *liveTV) error {
	recorder, _ := core.History.(*livehistory.Recorder)
	if recorder == nil {
		return nil
	}
	recorder.Start(ctx)
	if store, ok := core.SessionStore.(historySetter); ok {
		store.SetHistory(recorder)
	}
	return nil
}

func closeLiveTVHistory(ctx context.Context, core *liveTV) error {
	if recorder, ok := core.History.(*livehistory.Recorder); ok {
		return recorder.Close(ctx)
	}
	return nil
}
