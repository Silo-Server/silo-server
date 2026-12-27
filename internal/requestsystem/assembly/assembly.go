// Package assembly puts one server's request system together. Its parts are
// needed at different points of the start: the plugin host first, then
// notifications, then the API.
package assembly

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/bridge"
	"github.com/Silo-Server/silo-server/internal/requestsystem/events"
	"github.com/Silo-Server/silo-server/internal/requestsystem/library"
	"github.com/Silo-Server/silo-server/internal/requestsystem/notices"
	"github.com/Silo-Server/silo-server/internal/requestsystem/permissions"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// errStarting reports a call a plugin made before the server was up.
var errStarting = errors.New("the server is still starting")

// Assembly holds the parts that outlive the start.
type Assembly struct {
	pool        *pgxpool.Pool
	records     *requestsystem.Store
	permissions *permissions.Store
	rules       *rules.Store
	outbox      *events.Outbox
	facts       atomic.Pointer[library.Facts]
	notifier    atomic.Pointer[notices.Notifier]
	ratings     atomic.Pointer[mediarequests.Service]
	source      *mediarequests.Repository
	manager     *portal.Manager
	runner      *portal.Runner
}

// New creates the storage. The plugin host needs it before anything else
// exists.
func New(pool *pgxpool.Pool, cipher *secret.Cipher) *Assembly {
	held := permissions.NewStore(pool)
	records := requestsystem.NewStore(pool, cipher, held)
	records.UseLibrary(library.Complete)
	return &Assembly{pool: pool, source: mediarequests.NewRepository(pool, cipher), records: records, permissions: held, rules: rules.NewStore(pool), outbox: events.NewOutbox(pool)}
}

// HostServices is what request plugins may call.
func (a *Assembly) HostServices() pluginhost.RequestServices {
	return pluginhost.RequestServices{RequestRecordStore: a.records, RequestLibrary: a, RequestNotifier: a}
}

// GetLibraryFacts implements pluginhost.RequestLibrary.
func (a *Assembly) GetLibraryFacts(ctx context.Context, owner requestsystem.Owner, req *pluginv1.GetLibraryFactsRequest) (*pluginv1.GetLibraryFactsResponse, error) {
	facts := a.facts.Load()
	if facts == nil {
		return nil, errStarting
	}
	return facts.GetLibraryFacts(ctx, owner, req)
}

// NotifyRequest implements pluginhost.RequestNotifier.
func (a *Assembly) NotifyRequest(ctx context.Context, owner requestsystem.Owner, req *pluginv1.NotifyRequestRequest) error {
	notifier := a.notifier.Load()
	if notifier == nil {
		return errStarting
	}
	return notifier.NotifyRequest(ctx, owner, req)
}

// UsePlugins connects the installed plugins.
func (a *Assembly) UsePlugins(installed portal.Plugins) {
	a.manager = portal.NewManager(a.pool, installed, a.source, permissions.Observe)
	a.runner = portal.NewRunner(a.manager, a.records, outbox{a.outbox}, library.NewWatcher(a.pool), library.SweepInterval)
}

// UseNotifications connects what tells people about requests, and who may see
// what in the library.
func (a *Assembly) UseNotifications(system *notifications.System, scopes library.Scopes) {
	a.facts.Store(library.NewFacts(a.pool, scopes))
	a.notifier.Store(notices.New(a.pool, system, scopes, a.permissions, a))
}

// WithinRatingLimit implements notices.Ratings with the built-in system's
// check, the one a request is made under.
func (a *Assembly) WithinRatingLimit(ctx context.Context, person requestsystem.Person, title *pluginv1.RequestTitle, rating string) (bool, error) {
	service := a.ratings.Load()
	if service == nil {
		return false, errStarting
	}
	viewer := mediarequests.Viewer{UserID: person.AccountID, ProfileID: person.ProfileID}
	if requestsystem.LooksUp(title.GetMediaType()) {
		tmdb, _ := strconv.Atoi(title.GetExternalIds()["tmdb"])
		return service.WithinRatingLimit(ctx, viewer, mediarequests.MediaType(title.GetMediaType()), tmdb)
	}
	within, err := service.WithinCeiling(ctx, viewer, rating)
	return err == nil && within[0], err
}

// grants adapts the permission store to the portal.
type grants struct{ store *permissions.Store }

func (g grants) Grants(ctx context.Context, owner requestsystem.Owner, person requestsystem.Person) (map[string][]*pluginv1.RequestGrant, error) {
	held, err := g.store.Effective(ctx, owner, person)
	if err != nil {
		return nil, err
	}
	out := map[string][]*pluginv1.RequestGrant{}
	for _, one := range held {
		if out[one.MediaType] == nil {
			out[one.MediaType] = permissions.ViewerGrants(held, one.MediaType)
		}
	}
	return out, nil
}

// outbox adapts the event outbox to the runner.
type outbox struct{ *events.Outbox }

func (o outbox) Deliver(ctx context.Context, owner requestsystem.Owner, open func(context.Context) (requestsystem.Plugin, error), timeout time.Duration) (int, error) {
	return o.Outbox.Deliver(ctx, owner, open, timeout)
}

// Front is what the API serves.
type Front struct {
	// Portal answers the /request-system operations.
	Portal *portal.Service
	// Requests answers the /requests operations for either system.
	Requests *bridge.Service
	// Rules is the administrator's side of the plugin's rules.
	Rules *portal.RuleAdmin
}

// Front connects the built-in request service and returns what the API
// serves. UsePlugins comes first.
func (a *Assembly) Front(builtIn *mediarequests.Service) Front {
	a.ratings.Store(builtIn)
	service := portal.New(a.manager, a.records, builtIn, grants{a.permissions}, portal.NewAccounts(a.pool), a.rules, a.runner.Wake)
	return Front{Portal: service, Requests: bridge.New(builtIn, service, records{a}), Rules: portal.NewRuleAdmin(a.manager, a.rules, builtIn)}
}

// records implements bridge.Records.
type records struct{ *Assembly }

func (r records) WatchlistRemoved(ctx context.Context, person requestsystem.Person, title *pluginv1.RequestTitle) error {
	if err := events.WatchlistRemoved(ctx, r.pool, person, title.GetMediaType(), title.GetExternalIds()); err != nil {
		return err
	}
	r.runner.Wake()
	return nil
}

func (r records) RequestsUsed(ctx context.Context, owner requestsystem.Owner, accountID, days int) (int, error) {
	return r.permissions.RequestsUsed(ctx, owner, accountID, days)
}

func (r records) AskedFor(ctx context.Context, person requestsystem.Person, keys []string) (map[string]bool, error) {
	return r.records.AskedFor(ctx, person, keys)
}

// Settings returns the administrator's side.
func (a *Assembly) Settings() *portal.Manager { return a.manager }

// Permissions returns the permission settings.
func (a *Assembly) Permissions() *permissions.Store { return a.permissions }

// Run gives the active plugin its work until ctx ends. UsePlugins comes first.
func (a *Assembly) Run(ctx context.Context) { a.runner.Run(ctx) }

// recentlyDelivered is how long after a request was fulfilled its notice may
// still be on its way.
const recentlyDelivered = 24 * time.Hour

// Waiters adds the people whose plugin request tells them about a title to
// those the built-in system tells, so a watchlist does not tell them again. A
// plugin that is turned off, removed or not set up tells nobody.
type Waiters struct{ *mediarequests.Repository }

// AwaitingFulfillment implements notifications.RequestWaiters.
func (w Waiters) AwaitingFulfillment(ctx context.Context, tx pgx.Tx, mediaType mediarequests.MediaType, tmdbIDs []int, profiles []mediarequests.Follower) (map[mediarequests.Follower]bool, error) {
	out, err := w.Repository.AwaitingFulfillment(ctx, tx, mediaType, tmdbIDs, profiles)
	if err != nil || len(tmdbIDs) == 0 || len(profiles) == 0 {
		return out, err
	}
	keys := make([]string, len(tmdbIDs))
	for i, id := range tmdbIDs {
		keys[i] = string(mediaType) + ":tmdb:" + strconv.Itoa(id)
	}
	accounts, ids := make([]int, len(profiles)), make([]string, len(profiles))
	for i, profile := range profiles {
		accounts[i], ids[i] = profile.UserID, profile.ProfileID
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT r.user_id, r.profile_id
		FROM request_system_records r
		JOIN unnest($2::int[], $3::text[]) AS p(user_id, profile_id) ON p.user_id = r.user_id AND p.profile_id = r.profile_id
		JOIN request_system_settings s ON s.plugin_id = r.plugin_id AND s.capability_id = r.capability_id AND s.ready
		WHERE r.title_keys && $1
		  AND EXISTS (SELECT 1 FROM plugin_installations i WHERE i.plugin_id = r.plugin_id AND i.enabled)
		  AND (r.phase IN ('waiting', 'working', 'attention') OR r.phase = 'done' AND r.updated_at > now() - make_interval(secs => $4))`,
		keys, accounts, ids, recentlyDelivered.Seconds())
	if err != nil {
		return nil, fmt.Errorf("reading who a request tells: %w", err)
	}
	waiting, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		UserID    int
		ProfileID string
	}])
	if err != nil {
		return nil, fmt.Errorf("reading who a request tells: %w", err)
	}
	if out == nil {
		out = make(map[mediarequests.Follower]bool, len(waiting))
	}
	for _, person := range waiting {
		out[mediarequests.Follower{UserID: person.UserID, ProfileID: person.ProfileID}] = true
	}
	return out, nil
}
