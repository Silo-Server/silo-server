package userdb

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// SQLiteProvider implements userstore.UserStoreProvider using the SQLite pool.
type SQLiteProvider struct {
	offlineClockFloor atomic.Pointer[time.Time]
	playbackClock     func(context.Context) (time.Time, error)
	pool              *UserDBPool
	cleanup           *partyCleanup
	profileDefaults   settingsresolve.ServerSettings
	books             BookMoves
}

func (p *SQLiteProvider) WithProfileDefaults(reader settingsresolve.ServerSettings) *SQLiteProvider {
	p.profileDefaults = reader
	return p
}

// NewSQLiteProvider wraps an existing UserDBPool as a UserStoreProvider.
func NewSQLiteProvider(pool *UserDBPool) *SQLiteProvider {
	return &SQLiteProvider{pool: pool}
}

// WithPlaybackClock orders explicit writes against timestamps from the attempt store.
func (p *SQLiteProvider) WithPlaybackClock(clock func(context.Context) (time.Time, error)) *SQLiteProvider {
	p.playbackClock = clock
	return p
}

// Compile-time interface check.
var _ userstore.UserStoreProvider = (*SQLiteProvider)(nil)

// ForUser returns a SQLiteUserStore for the given user.
func (p *SQLiteProvider) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	udb, err := p.pool.Get(ctx, userID)
	if err != nil {
		return nil, err
	}
	store := NewSQLiteUserStore(udb.DB).WithProfileDefaults(p.profileDefaults)
	store.userID = userID
	store.cleanup = p.cleanup
	store.books = p.books
	store.playbackClock = p.playbackClock
	store.offlineClockFloor = &p.offlineClockFloor
	return store, nil
}

// Close closes the underlying pool.
func (p *SQLiteProvider) Close() error {
	if p.cleanup != nil {
		p.cleanup.cancel()
		<-p.cleanup.stopped
	}
	return p.pool.Close()
}

// Pin marks a userID as having active playback (SQLite-specific).
func (p *SQLiteProvider) Pin(userID int) {
	p.pool.Pin(userID)
}

// Unpin removes the active-playback mark (SQLite-specific).
func (p *SQLiteProvider) Unpin(userID int) {
	p.pool.Unpin(userID)
}
