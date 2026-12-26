package tv

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var (
	ErrPersonalForbidden = errors.New("tv: personal channels unavailable")
	ErrPersonalCapacity  = errors.New("tv: personal channel capacity reached")
	ErrPersonalConflict  = errors.New("tv: request id already used")
	ErrPersonalBusy      = errors.New("tv: personal channel builder busy")
)

const (
	MaxPersonalChannels       = 50
	MaxPersonalBatch          = 50
	MaxPersonalServerChannels = 2000
	PersonalChannelPrefix     = "pc_"
	PersonalProgramPrefix     = "pp_"
)

type serverOnlyKey struct{}

// WithoutPersonalChannels limits delegated catalog readers to the server lineup,
// including when they address a channel or program by ID.
func WithoutPersonalChannels(ctx context.Context) context.Context {
	return context.WithValue(ctx, serverOnlyKey{}, true)
}

func serverOnly(ctx context.Context) bool {
	only, _ := ctx.Value(serverOnlyKey{}).(bool)
	return only
}

type PersonalService struct {
	repo       *Repository
	stores     userstore.UserStoreProvider
	resolve    func(context.Context, int, string) (access.Scope, error)
	events     *Events
	candidates *CatalogCandidates
	wake       chan struct{}
	previews   chan struct{}
}

type PersonalChannel struct {
	ID, Name, BuildState string
	Rule                 Rule
	Revision             int64
}
type PersonalDraft struct {
	RequestID, Name string
	Edit            RuleEdit
}
type PersonalPreview struct {
	Movies, Series int
	Slots          []Program
	RetainedID     string
	Seed           int64
}
type PersonalResult struct {
	RequestID, ExistingChannelID string
	Channel                      PersonalChannel
	Movies, Series               int
}
type PersonalOption struct {
	Kind, ID, Label, CollectionType string
	Value                           any
}
type PersonalOptionsQuery struct {
	Kind, Search, SeriesID string
	Offset, Limit          int
	// Collection options seek past the last returned source. Other
	// options use Offset because SQL can page all their visible rows.
	After userstore.CollectionSourcePosition
}

// NewPersonalService shares the viewer's policy resolver with background builds.
func NewPersonalService(pool *pgxpool.Pool, stores userstore.UserStoreProvider, resolve func(context.Context, int, string) (access.Scope, error), events *Events) *PersonalService {
	return &PersonalService{repo: NewRepository(pool), stores: stores, resolve: resolve, events: events,
		candidates: NewCatalogCandidates(catalog.NewBrowseRepository(pool), pool),
		wake:       make(chan struct{}, 1), previews: make(chan struct{}, 4)}
}

func personalPolicy(scope access.Scope) string {
	// Use the same normalized library, maturity and quality restrictions as
	// the projector. The live source switch does not affect library playback.
	return projectionDigest(scope, false)
}

func (r *Repository) personalViewer(ctx context.Context, scope access.Scope) (viewer, error) {
	v, ok, err := r.loadViewer(ctx, scope)
	if err != nil {
		return viewer{}, err
	}
	if !ok || !v.canCreate {
		return viewer{}, ErrPersonalForbidden
	}
	return v, nil
}

// Only this small part of a definition belongs in a profile's lineup.
type personalListing struct {
	ID       string
	Name     string
	Favorite bool
	Revision int64
}

func (c personalListing) channel() VisibleChannel {
	return VisibleChannel{Channel: Channel{ID: c.ID, Name: c.Name, Color: "purple", Enabled: true, Present: true, SourceID: ScheduledSourceID}, Personal: true, Listed: true, Favorite: c.Favorite}
}
