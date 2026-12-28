package portal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/plugins"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/manual"
)

var (
	// ErrStaleSettings means the settings changed since they were read.
	ErrStaleSettings = errors.New("the request system settings changed")
	// ErrUnavailable means the chosen plugin is not installed, is turned off
	// or did not answer.
	ErrUnavailable = errors.New("the request system did not answer")
)

const notInstalled = "The request plugin is not installed or is turned off."

// Plugins finds installed request systems. *plugins.Service implements it.
type Plugins interface {
	ImportRequestConfig(ctx context.Context, target plugins.RequestSystem, entries map[string]map[string]any, check func(*pluginhost.RequestSystemClient) error, save func(pgx.Tx) error) error
	RequestSystems(ctx context.Context) ([]plugins.RequestSystem, error)
	RequestSystemClient(ctx context.Context, pluginID, capabilityID string) (*pluginhost.RequestSystemClient, error)
	SendSettings(ctx context.Context, installationID int) (bool, error)
}

// Declare records the permissions a plugin's description says exist, in the
// transaction that saves the description. It grants none.
type Declare func(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, description *pluginv1.DescribeRequestSystemResponse) error

// Settings are the administrator's choices.
type Settings struct {
	// Active identifies the selected plugin, including manual requests.
	Active     *requestsystem.Owner
	ShareEmail bool
	Revision   int64

	mediaTypes []string
	typeNames  map[string]string
	ready      bool
	problem    string
}

// Manager keeps which request system is active. It implements Systems.
type Manager struct {
	pool    *pgxpool.Pool
	plugins Plugins
	declare Declare
	source  *mediarequests.Repository
	local   *manual.Plugin

	// The installation Changed last gave its settings on this server, and when
	// those were saved.
	sentTo int
	sent   time.Time

	// The runner waits for a settings change or the next periodic check
	// before asking an unconfigured plugin again.
	unreadyAt time.Time
}

// NewManager builds the manager.
func NewManager(pool *pgxpool.Pool, installed Plugins, source *mediarequests.Repository, declare Declare, local *manual.Plugin) *Manager {
	return &Manager{pool: pool, plugins: installed, source: source, declare: declare, local: local}
}

const settingsColumns = `plugin_id, capability_id, share_requester_email, revision, media_types, ready, problem,
	coalesce((SELECT sy.media_type_names FROM request_permission_systems sy
		WHERE sy.plugin_id = request_system_settings.plugin_id AND sy.capability_id = request_system_settings.capability_id), '{}')`

func scanSettings(row pgx.Row) (*Settings, error) {
	out := Settings{Active: &requestsystem.Owner{}}
	if err := row.Scan(&out.Active.PluginID, &out.Active.CapabilityID, &out.ShareEmail, &out.Revision, &out.mediaTypes, &out.ready, &out.problem, &out.typeNames); err != nil {
		return nil, fmt.Errorf("reading request system settings: %w", err)
	}
	return &out, nil
}

// Settings returns the administrator's choices.
func (m *Manager) Settings(ctx context.Context) (*Settings, error) {
	return scanSettings(m.pool.QueryRow(ctx, `SELECT `+settingsColumns+` FROM request_system_settings WHERE id`))
}

// Active implements Systems. An active plugin that is gone or turned off
// still is the active system: its requests stay readable, and nothing new is
// taken until it is back.
func (m *Manager) Active(ctx context.Context) (*System, error) {
	settings, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	out := &System{Owner: *settings.Active, MediaTypes: settings.mediaTypes, MediaTypeNames: settings.typeNames, Ready: settings.ready, Problem: settings.problem}
	installed, err := m.find(ctx, out.Owner)
	if errors.Is(err, ErrUnavailable) {
		out.Ready, out.Problem = false, notInstalled
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.Name, out.ShareEmail = installed.DisplayName, settings.ShareEmail && installed.UsesRequesterEmail
	out.SupportsRules = installed.SupportsRules
	out.WholeSeriesOnly = installed.WholeSeriesOnly
	return out, nil
}

func manualSystem() plugins.RequestSystem {
	return plugins.RequestSystem{PluginID: manual.Owner.PluginID, CapabilityID: manual.Owner.CapabilityID, DisplayName: manual.Name}
}

func (m *Manager) find(ctx context.Context, owner requestsystem.Owner) (*plugins.RequestSystem, error) {
	if owner == manual.Owner {
		system := manualSystem()
		return &system, nil
	}
	installed, err := m.plugins.RequestSystems(ctx)
	if err != nil {
		return nil, err
	}
	for _, system := range installed {
		if system.PluginID == owner.PluginID && system.CapabilityID == owner.CapabilityID {
			return &system, nil
		}
	}
	return nil, ErrUnavailable
}

// Plugin implements Systems.
func (m *Manager) Plugin(ctx context.Context, owner requestsystem.Owner) (requestsystem.Plugin, error) {
	if owner == manual.Owner {
		return m.local, nil
	}
	client, err := m.client(ctx, owner)
	if err != nil {
		return nil, err
	}
	return client, nil
}

// Rules implements RuleSystems.
func (m *Manager) Rules(ctx context.Context, owner requestsystem.Owner) (RulePlugin, error) {
	client, err := m.client(ctx, owner)
	if err != nil {
		return nil, err
	}
	return client, nil
}

func (m *Manager) client(ctx context.Context, owner requestsystem.Owner) (*pluginhost.RequestSystemClient, error) {
	client, err := m.plugins.RequestSystemClient(ctx, owner.PluginID, owner.CapabilityID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return client, nil
}

func (m *Manager) describe(ctx context.Context, owner requestsystem.Owner) (*pluginv1.DescribeRequestSystemResponse, error) {
	if owner == manual.Owner {
		return manual.Description(), nil
	}
	client, err := m.client(ctx, owner)
	if err != nil {
		return nil, err
	}
	description, err := client.Describe(ctx)
	if err == nil {
		err = contract.ValidateDescription(description)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return description, nil
}

// Available is an installed request system an administrator can choose.
type Available struct {
	plugins.RequestSystem
	Active    bool
	CanImport bool
}

// Available lists the installed request systems.
func (m *Manager) Available(ctx context.Context) ([]Available, error) {
	settings, err := m.Settings(ctx)
	if err != nil {
		return nil, err
	}
	installed, err := m.plugins.RequestSystems(ctx)
	if err != nil {
		return nil, err
	}
	installed = append([]plugins.RequestSystem{manualSystem()}, installed...)
	out := make([]Available, len(installed))
	for i, system := range installed {
		out[i] = Available{RequestSystem: system, Active: *settings.Active == requestsystem.Owner{PluginID: system.PluginID, CapabilityID: system.CapabilityID}}
		if !out[i].Active && system.ImportFromRouter != "" {
			out[i].CanImport, err = m.canImport(ctx, system)
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// Update saves the administrator's choices when revision still is expected,
// or always for -1. A plugin has to answer before it can be made active. The
// requests of the system that was active stay where they are.
func (m *Manager) Update(ctx context.Context, active *requestsystem.Owner, shareEmail bool, expected int64) (*Settings, error) {
	// Older clients select manual requests with a null owner.
	if active == nil {
		active = &manual.Owner
	}
	return m.choose(ctx, *active, shareEmail && *active != manual.Owner, expected, false)
}

func (m *Manager) choose(ctx context.Context, active requestsystem.Owner, shareEmail bool, expected int64, automatic bool) (*Settings, error) {
	asked, err := m.now(ctx)
	if err != nil {
		return nil, err
	}
	description, err := m.describe(ctx, active)
	if err != nil {
		return nil, err
	}
	if automatic && !description.GetReady() {
		m.unreadyAt = asked
		return nil, nil
	}
	var out *Settings
	err = pgx.BeginFunc(ctx, m.pool, func(tx pgx.Tx) error {
		var err error
		out, err = m.saveChoice(ctx, tx, active, shareEmail, expected, automatic, asked, description)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// A first installation may activate itself only on an unused server.
// An explicit switch can pause an open queue, an automatic one must not.
const canAutoSelect = `NOT EXISTS (SELECT FROM request_integrations)
	AND NOT EXISTS (SELECT FROM request_system_records r
		WHERE r.plugin_id=request_system_settings.plugin_id AND r.capability_id=request_system_settings.capability_id
		AND r.phase IN ('waiting', 'working', 'attention'))`

// saveChoice keeps the selection and permission declarations in the same
// transaction as any settings imported with this choice.
func (m *Manager) saveChoice(ctx context.Context, tx pgx.Tx, active requestsystem.Owner, shareEmail bool, expected int64, automatic bool, asked time.Time, description *pluginv1.DescribeRequestSystemResponse) (*Settings, error) {
	out, err := scanSettings(tx.QueryRow(ctx, `
			UPDATE request_system_settings SET plugin_id = $1, capability_id = $2, share_requester_email = $3,
				media_types = $4, ready = $5, problem = $6, described_at = $8, revision = revision + 1, updated_at = now()
			WHERE id AND ($7::bigint = -1 OR revision = $7)
				AND (NOT $9 OR (`+canAutoSelect+`))
			RETURNING `+settingsColumns,
		active.PluginID, active.CapabilityID, shareEmail, mediaTypes(description), description.GetReady(), description.GetProblem(), expected, asked, automatic))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrStaleSettings
	}
	if err != nil {
		return out, err
	}
	return out, m.declare(ctx, tx, active, description)
}

func mediaTypes(description *pluginv1.DescribeRequestSystemResponse) []string {
	if types := description.GetMediaTypes(); types != nil {
		return types
	}
	return []string{}
}

// UseInstalled lets a single ready plugin take over from manual requests
// unless there are open requests, saved connections, or an explicit choice.
// Only the runner calls it.
func (m *Manager) UseInstalled(ctx context.Context) error {
	var untouched bool
	if err := m.pool.QueryRow(ctx, `
		SELECT plugin_id = $3 AND revision = 1
			AND `+canAutoSelect+`
			AND (now() >= $1::timestamptz + make_interval(secs => $2)
				OR EXISTS (
					SELECT FROM plugin_installations i
					LEFT JOIN plugin_runtime_configs c ON c.plugin_installation_id = i.id
					WHERE i.enabled AND greatest(i.updated_at, c.updated_at) > $1))
		FROM request_system_settings WHERE id`, m.unreadyAt, describeEvery.Seconds(), manual.Owner.PluginID).Scan(&untouched); err != nil {
		return fmt.Errorf("looking for a chosen request system: %w", err)
	}
	if !untouched {
		return nil
	}
	installed, err := m.plugins.RequestSystems(ctx)
	if err != nil || len(installed) != 1 {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	owner := requestsystem.Owner{PluginID: installed[0].PluginID, CapabilityID: installed[0].CapabilityID}
	// Recheck eligibility after the plugin answers.
	if _, err := m.choose(ctx, owner, false, 1, true); err != nil && !errors.Is(err, ErrStaleSettings) {
		return err
	}
	return nil
}

// refreshTimeout bounds a background description.
const refreshTimeout = 30 * time.Second

// Refresh asks the active plugin what it offers now, with its latest settings.
// One that does not answer keeps its last description: a restart must not turn
// requests off. Only the runner calls it.
func (m *Manager) Refresh(ctx context.Context) error {
	settings, err := m.Settings(ctx)
	if err != nil {
		return err
	}
	if *settings.Active == manual.Owner {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	asked, err := m.now(ctx)
	if err != nil {
		return err
	}
	if _, err := m.Changed(ctx); err != nil {
		return err
	}
	description, err := m.describe(ctx, *settings.Active)
	if err != nil {
		return err
	}
	// The administrator may have chosen another system meanwhile, and another
	// server may have asked later and got its answer sooner. The revision is
	// the administrator's, so a description does not change it.
	return pgx.BeginFunc(ctx, m.pool, func(tx pgx.Tx) error {
		saved, err := tx.Exec(ctx, `
			UPDATE request_system_settings SET media_types = $3, ready = $4, problem = $5, described_at = $6
			WHERE id AND plugin_id = $1 AND capability_id = $2 AND (described_at IS NULL OR described_at <= $6)`,
			settings.Active.PluginID, settings.Active.CapabilityID, mediaTypes(description), description.GetReady(), description.GetProblem(), asked)
		if err != nil {
			return fmt.Errorf("saving the request system's description: %w", err)
		}
		if saved.RowsAffected() == 0 {
			return nil
		}
		return m.declare(ctx, tx, *settings.Active, description)
	})
}

// now is the database's time. A description counts from when the plugin was
// asked, so a change of its settings meanwhile is still noticed.
func (m *Manager) now(ctx context.Context) (time.Time, error) {
	var at time.Time
	if err := m.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
		return at, fmt.Errorf("reading the time: %w", err)
	}
	return at, nil
}

// Changed reports whether the active plugin or its settings changed since it
// last said what it offers. A plugin running on this server first gets the
// settings that were saved on another one. Only the runner calls it.
func (m *Manager) Changed(ctx context.Context) (bool, error) {
	var installation int
	var saved *time.Time
	var changed bool
	err := m.pool.QueryRow(ctx, `
		SELECT i.id, max(c.updated_at), coalesce(greatest(i.updated_at, max(c.updated_at)) > s.described_at, false)
		FROM request_system_settings s
		JOIN plugin_installations i ON i.plugin_id = s.plugin_id AND i.enabled
		LEFT JOIN plugin_runtime_configs c ON c.plugin_installation_id = i.id
		WHERE s.id
		GROUP BY i.id, s.id ORDER BY i.id LIMIT 1`).Scan(&installation, &saved, &changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking for changed plugin settings: %w", err)
	}
	if saved == nil || (installation == m.sentTo && saved.Equal(m.sent)) {
		return changed, nil
	}
	sent, err := m.plugins.SendSettings(ctx, installation)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if sent {
		m.sentTo, m.sent = installation, *saved
	}
	return changed, nil
}
