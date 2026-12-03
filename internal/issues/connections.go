package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/pluginsettings"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// TrackerClient is one plugin's issue_tracker.v1 client;
// *pluginhost.IssueTrackerClient implements it.
type TrackerClient interface {
	CreateIssue(context.Context, *pluginv1.CreateTrackerIssueRequest) (*pluginv1.CreateTrackerIssueResponse, error)
	FindIssue(context.Context, *pluginv1.FindTrackerIssueRequest) (*pluginv1.FindTrackerIssueResponse, error)
	GetIssues(context.Context, *pluginv1.GetTrackerIssuesRequest) (*pluginv1.GetTrackerIssuesResponse, error)
	SetIssueStatus(context.Context, *pluginv1.SetTrackerIssueStatusRequest) (*pluginv1.SetTrackerIssueStatusResponse, error)
	PostMessage(context.Context, *pluginv1.PostTrackerMessageRequest) (*pluginv1.PostTrackerMessageResponse, error)
	GetMessages(context.Context, *pluginv1.GetTrackerMessagesRequest) (*pluginv1.GetTrackerMessagesResponse, error)
	TestConnection(context.Context, *pluginv1.TestTrackerConnectionRequest) (*pluginv1.TestTrackerConnectionResponse, error)
	Validate(context.Context, *pluginv1.ValidateTrackerConnectionRequest) (*pluginv1.ValidateTrackerConnectionResponse, error)
}

// TrackerInfo is an issue_tracker.v1 capability an enabled plugin provides.
type TrackerInfo struct {
	PluginID         string
	CapabilityID     string
	DisplayName      string
	Description      string
	Descriptor       *pluginv1.IssueTrackerDescriptor
	ConnectionSchema *pluginv1.ConfigSchema
	// Fields splits the connection form's fields; secret ones are stored
	// encrypted with the rest and never returned.
	Fields pluginsettings.Fields
}

// TrackerPlugins finds tracker capabilities and their clients.
type TrackerPlugins interface {
	Trackers(ctx context.Context) ([]TrackerInfo, error)
	Tracker(ctx context.Context, pluginID, capabilityID string) (TrackerInfo, error)
	Client(ctx context.Context, pluginID, capabilityID string) (TrackerClient, error)
}

// BorrowedServer is a request server whose URL and key a connection uses.
// One turned off lends nothing.
type BorrowedServer struct {
	BaseURL  string
	APIKey   string
	PluginID string
	Enabled  bool
	// Revision changes with every save of the server, its key included.
	Revision int64
}

// RequestServers reads request servers' credentials.
type RequestServers interface {
	// RequestServer answers ErrNoRequestServer for an id that names none.
	RequestServer(ctx context.Context, id string) (BorrowedServer, error)
}

// ErrTrackerUnavailable means the connection's plugin is not installed or is
// turned off.
var ErrTrackerUnavailable = errors.New("issues: the tracker's plugin is not installed or is turned off")

// errUnreadableConnection means a connection's stored credentials can't be
// decrypted or decoded, such as after the server's secret key changed.
var errUnreadableConnection = errors.New("issues: unreadable tracker connection")

// ErrSecretsMoved means the connection now points somewhere other than the
// address its secret settings were saved for (a borrowed request server
// moved), so they aren't sent until entered again.
var ErrSecretsMoved = errors.New("issues: the tracker's address changed since its secret settings were saved; enter them again")

// ErrNoRequestServer is a borrowed request server id that names none.
var ErrNoRequestServer = errors.New("issues: request server not found")

// Connection is one issue tracker connection. The API key never leaves the
// server; APIKeySet says whether one is stored.
type Connection struct {
	ID           string
	Name         string
	PluginID     string
	CapabilityID string
	Enabled      bool
	BaseURL      string
	APIKeySet    bool
	// Config holds the stored settings the plugin's current form declares
	// and doesn't mark secret; SecretConfigSet names the secret ones that
	// hold a value. Both are empty while the plugin is unavailable, and in
	// the worker's own reads.
	Config               map[string]any
	SecretConfigSet      []string
	RequestIntegrationID string
	MatchByEmail         bool
	// RelayComments shares comments with the tracker; ShowTrackerMessages
	// shows reporters the tracker's messages written for them. Both need a
	// plugin that relays messages.
	RelayComments       bool
	ShowTrackerMessages bool
	// Categories and RelaysMessages are what the plugin last declared (nil
	// Categories: every category), kept so intake needs no plugin.
	Categories       []string
	RelaysMessages   bool
	Namespace        string
	Generation       int64
	Revision         int64
	LastCheckAt      *time.Time
	LastCheckOK      *bool
	LastCheckMessage string
	CreatedAt        time.Time
	UpdatedAt        time.Time

	apiKey   string
	settings pluginsettings.Settings
	// secretsURL is the address the secret settings were saved for.
	secretsURL string
}

// ConnectionInput creates or changes a connection. A nil field is unchanged
// on update. APIKey is write-only: nil keeps the stored key, "" clears it.
// Config merges over the stored settings (pluginsettings.Merge): a setting
// left out is unchanged, a non-secret one sent as null is removed, and a
// secret one sent blank keeps its stored value; ClearSecrets removes secret
// ones. RequestIntegrationID "" stops borrowing.
type ConnectionInput struct {
	Name                 *string
	PluginID             string
	CapabilityID         string
	Enabled              *bool
	BaseURL              *string
	APIKey               *string
	Config               map[string]any
	ClearSecrets         []string
	RequestIntegrationID *string
	MatchByEmail         *bool
	RelayComments        *bool
	ShowTrackerMessages  *bool
}

// ConnectionValidationError carries the plugin's field and form errors.
type ConnectionValidationError struct {
	FieldErrors map[string]string
	FormError   string
}

func (e *ConnectionValidationError) Error() string {
	if e.FormError != "" {
		return "issues: tracker refused the connection: " + e.FormError
	}
	return "issues: tracker refused the connection settings"
}

// ConnectionTestResult is a connection test's answer.
type ConnectionTestResult struct {
	OK      bool
	Message string
}

// Trackers manages tracker connections.
type Trackers struct {
	store    *Store
	cipher   *secret.Cipher
	plugins  TrackerPlugins
	borrowed RequestServers
}

// NewTrackers creates the connection manager. borrowed may be nil.
func NewTrackers(store *Store, cipher *secret.Cipher, plugins TrackerPlugins, borrowed RequestServers) *Trackers {
	return &Trackers{store: store, cipher: cipher, plugins: plugins, borrowed: borrowed}
}

func connectionKeyAAD(id string) string {
	return secret.RowAAD("issue_tracker_connections", "api_key_ciphertext", id)
}

func connectionConfigAAD(id string) string {
	return secret.RowAAD("issue_tracker_connections", "config_ciphertext", id)
}

const connectionColumns = `id, name, plugin_id, capability_id, enabled, base_url, api_key_ciphertext, config_ciphertext,
	secrets_url, COALESCE(request_integration_id, ''), match_by_email, tracker_namespace, generation, revision,
	last_check_at, last_check_ok, COALESCE(last_check_message, ''), created_at, updated_at,
	relay_comments, show_tracker_messages, tracker_categories, relays_messages`

func (t *Trackers) scanConnection(row pgx.Row) (Connection, error) {
	var c Connection
	var keyCiphertext, configCiphertext string
	if err := row.Scan(&c.ID, &c.Name, &c.PluginID, &c.CapabilityID, &c.Enabled, &c.BaseURL, &keyCiphertext, &configCiphertext,
		&c.secretsURL, &c.RequestIntegrationID, &c.MatchByEmail, &c.Namespace, &c.Generation, &c.Revision,
		&c.LastCheckAt, &c.LastCheckOK, &c.LastCheckMessage, &c.CreatedAt, &c.UpdatedAt,
		&c.RelayComments, &c.ShowTrackerMessages, &c.Categories, &c.RelaysMessages); err != nil {
		return Connection{}, err
	}
	c.Config, c.SecretConfigSet = map[string]any{}, []string{}
	if keyCiphertext != "" {
		c.APIKeySet = true
		if t.cipher != nil {
			key, err := t.cipher.Decrypt(keyCiphertext, connectionKeyAAD(c.ID))
			if err != nil {
				return Connection{}, fmt.Errorf("%w: connection %s key: %w", errUnreadableConnection, c.ID, err)
			}
			c.apiKey = key
		}
	}
	if configCiphertext != "" {
		if t.cipher == nil {
			return Connection{}, fmt.Errorf("%w: no cipher to read connection %s settings", errUnreadableConnection, c.ID)
		}
		plain, err := t.cipher.Decrypt(configCiphertext, connectionConfigAAD(c.ID))
		if err != nil {
			return Connection{}, fmt.Errorf("%w: connection %s settings: %w", errUnreadableConnection, c.ID, err)
		}
		if c.settings, err = pluginsettings.Decode([]byte(plain)); err != nil {
			return Connection{}, fmt.Errorf("%w: connection %s settings: %w", errUnreadableConnection, c.ID, err)
		}
	}
	return c, nil
}

// showSettings fills the settings an admin may read, by the plugin's current
// form; nil fields (the plugin is unavailable) show none.
func (c *Connection) showSettings(fields *pluginsettings.Fields) {
	if fields != nil {
		c.Config, c.SecretConfigSet = c.settings.Public(*fields)
	}
}

// AvailableTrackers lists the tracker capabilities enabled plugins provide.
func (t *Trackers) AvailableTrackers(ctx context.Context) ([]TrackerInfo, error) {
	if t.plugins == nil {
		return nil, nil
	}
	return t.plugins.Trackers(ctx)
}

// List returns every connection, by name, with the settings an admin may
// read.
func (t *Trackers) List(ctx context.Context) ([]Connection, error) {
	conns, err := t.list(ctx, nil)
	if err != nil {
		return nil, err
	}
	fields := map[[2]string]pluginsettings.Fields{}
	if t.plugins != nil {
		// A failed listing shows no settings; a save still merges over the
		// stored ones.
		trackers, _ := t.plugins.Trackers(ctx)
		for _, info := range trackers {
			fields[[2]string{info.PluginID, info.CapabilityID}] = info.Fields
		}
	}
	for i := range conns {
		if f, ok := fields[[2]string{conns[i].PluginID, conns[i].CapabilityID}]; ok {
			conns[i].showSettings(&f)
		}
	}
	return conns, nil
}

// list returns every connection, by name, without the settings view.
// A nil skip fails on a connection whose stored credentials can't be read;
// otherwise skip is told about it and the rest are listed.
func (t *Trackers) list(ctx context.Context, skip func(error)) ([]Connection, error) {
	rows, err := t.store.pool.Query(ctx, `SELECT `+connectionColumns+` FROM issue_tracker_connections ORDER BY name, id`)
	if err != nil {
		return nil, fmt.Errorf("issues: list connections: %w", err)
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		c, err := t.scanConnection(rows)
		if skip != nil && errors.Is(err, errUnreadableConnection) {
			skip(err)
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Get returns one connection with the settings an admin may read.
func (t *Trackers) Get(ctx context.Context, id string) (Connection, error) {
	c, err := t.get(ctx, id)
	if err != nil {
		return Connection{}, err
	}
	if info, err := t.tracker(ctx, c.PluginID, c.CapabilityID); err == nil {
		c.showSettings(&info.Fields)
	}
	return c, nil
}

func (t *Trackers) get(ctx context.Context, id string) (Connection, error) {
	c, err := t.scanConnection(t.store.pool.QueryRow(ctx, `SELECT `+connectionColumns+` FROM issue_tracker_connections WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Connection{}, ErrNotFound
	}
	if err != nil {
		return Connection{}, fmt.Errorf("issues: read connection: %w", err)
	}
	return c, nil
}

// tracker returns the capability a connection names, or
// ErrTrackerUnavailable.
func (t *Trackers) tracker(ctx context.Context, pluginID, capabilityID string) (TrackerInfo, error) {
	if t.plugins == nil {
		return TrackerInfo{}, ErrTrackerUnavailable
	}
	info, err := t.plugins.Tracker(ctx, pluginID, capabilityID)
	if err != nil {
		return TrackerInfo{}, ErrTrackerUnavailable
	}
	return info, nil
}

// address is where a connection points and the key it sends: its own URL and
// key, or the borrowed request server's.
func (t *Trackers) address(ctx context.Context, c Connection) (baseURL, apiKey string, err error) {
	if c.RequestIntegrationID == "" {
		return c.BaseURL, c.apiKey, nil
	}
	if t.borrowed == nil {
		return "", "", errors.New("issues: request servers are not available to borrow from")
	}
	if strings.ContainsRune(c.RequestIntegrationID, 0) {
		return "", "", invalid("request_integration_id", "invalid", "That request server doesn't exist.")
	}
	server, err := t.borrowed.RequestServer(ctx, c.RequestIntegrationID)
	if errors.Is(err, ErrNoRequestServer) {
		return "", "", invalid("request_integration_id", "invalid", "That request server doesn't exist.")
	}
	if err != nil {
		return "", "", fmt.Errorf("issues: read borrowed request server: %w", err)
	}
	if server.PluginID != c.PluginID {
		return "", "", invalid("request_integration_id", "invalid", "That request server belongs to another plugin.")
	}
	if !server.Enabled {
		return "", "", invalid("request_integration_id", "invalid", "That request server is turned off.")
	}
	return server.BaseURL, server.APIKey, nil
}

// credentialsMark names the credentials a connection uses now: its
// generation, which a save changing them bumps, and the revision of a request
// server it borrows them from. Read after the credentials themselves
// (effective), a change between the two reads gives a newer mark than the
// key the mask knows, which no issue holds yet, so its messages are held back
// rather than trusted. A server that can't be read now leaves the generation
// alone, which matches no mark that names a revision.
func (t *Trackers) credentialsMark(ctx context.Context, c Connection) string {
	mark := strconv.FormatInt(c.Generation, 10)
	if c.RequestIntegrationID == "" || t.borrowed == nil {
		return mark
	}
	server, err := t.borrowed.RequestServer(ctx, c.RequestIntegrationID)
	if err != nil {
		return mark
	}
	return mark + "/" + strconv.FormatInt(server.Revision, 10)
}

// effective is the connection as the plugin sees it. Its secret settings go
// only to the address they were saved for (ErrSecretsMoved): those saved as
// secret, and those the plugin's form marks secret now.
func (t *Trackers) effective(ctx context.Context, c Connection, info TrackerInfo) (*pluginv1.TrackerConnection, error) {
	baseURL, apiKey, err := t.address(ctx, c)
	if err != nil {
		return nil, err
	}
	if baseURL != c.secretsURL && c.holdsSecret(info.Fields) {
		return nil, ErrSecretsMoved
	}
	config, err := structpb.NewStruct(c.settings.Values)
	if err != nil {
		return nil, fmt.Errorf("issues: encode connection settings: %w", err)
	}
	return &pluginv1.TrackerConnection{Id: c.ID, BaseUrl: baseURL, ApiKey: apiKey, Config: config}, nil
}

// holdsSecret reports whether the connection stores a value that is secret,
// by the record of what was saved as secret or by the plugin's form now.
func (c *Connection) holdsSecret(fields pluginsettings.Fields) bool {
	for key := range c.settings.Values {
		if c.settings.IsSecret(fields, key) {
			return true
		}
	}
	return false
}

// redact masks a connection's secrets (its secret settings and the API key
// it sends) in text its plugin wrote, and makes the text storable.
func redact(text string, info TrackerInfo, c Connection, wire *pluginv1.TrackerConnection) string {
	return pluginsettings.RedactText(text, &info.Fields, c.settings, sentKey(wire))
}

// carriesSecret reports whether text, kept whole or not at all, carries one
// of the connection's secrets.
func carriesSecret(text string, info TrackerInfo, c Connection, wire *pluginv1.TrackerConnection) bool {
	return pluginsettings.ContainsSecret(text, &info.Fields, c.settings, sentKey(wire))
}

// sentKey is the API key a connection sends, as a secret setting.
func sentKey(wire *pluginv1.TrackerConnection) pluginsettings.Settings {
	return pluginsettings.Settings{Values: map[string]any{"api_key": wire.GetApiKey()}, WriteOnly: []string{"api_key"}}
}

// mergeSettings applies a write's settings over the stored ones.
func mergeSettings(info TrackerInfo, stored pluginsettings.Settings, in ConnectionInput) (pluginsettings.Settings, error) {
	merged, err := pluginsettings.Merge(info.Fields, stored, in.Config, in.ClearSecrets)
	if unknown, ok := errors.AsType[*pluginsettings.UnknownFieldsError](err); ok {
		fields := make(map[string]string, len(unknown.Fields))
		for _, key := range unknown.Fields {
			fields[key] = "This tracker has no such setting."
		}
		return pluginsettings.Settings{}, &ConnectionValidationError{FieldErrors: fields}
	}
	if errors.Is(err, pluginsettings.ErrNotSecret) {
		return pluginsettings.Settings{}, invalid("clear_secrets", "invalid", "Only a secret setting can be cleared.")
	}
	return merged, err
}

// validate asks the plugin to check the connection and returns its namespace.
func (t *Trackers) validate(ctx context.Context, c Connection, info TrackerInfo) (string, error) {
	if c.RequestIntegrationID == "" {
		if strings.TrimSpace(c.BaseURL) == "" && !info.Descriptor.GetBaseUrlOptional() {
			return "", invalid("base_url", "required", "Enter the tracker's address.")
		}
		if c.apiKey == "" && !info.Descriptor.GetApiKeyOptional() {
			return "", invalid("api_key", "required", "Enter the tracker's API key.")
		}
	}
	if c.MatchByEmail && !info.Descriptor.GetMatchesReportersByEmail() {
		return "", invalid("match_by_email", "invalid", "This tracker can't match reporters by email.")
	}
	if c.RelayComments && !info.Descriptor.GetRelaysMessages() {
		return "", invalid("relay_comments", "invalid", "This tracker can't take comments.")
	}
	if c.ShowTrackerMessages && !info.Descriptor.GetRelaysMessages() {
		return "", invalid("show_tracker_messages", "invalid", "This tracker has no messages to show.")
	}
	conn, err := t.effective(ctx, c, info)
	if err != nil {
		return "", err
	}
	client, err := t.plugins.Client(ctx, c.PluginID, c.CapabilityID)
	if err != nil {
		return "", ErrTrackerUnavailable
	}
	resp, err := client.Validate(ctx, &pluginv1.ValidateTrackerConnectionRequest{Connection: conn})
	if err != nil {
		// The plugin's error can quote what it was sent.
		return "", fmt.Errorf("issues: validate connection: %s", redact(err.Error(), info, c, conn))
	}
	if len(resp.GetFieldErrors()) > 0 || resp.GetFormError() != "" {
		refused := &ConnectionValidationError{FieldErrors: make(map[string]string, len(resp.GetFieldErrors()))}
		for key, message := range resp.GetFieldErrors() {
			refused.FieldErrors[key] = redact(message, info, c, conn)
		}
		if resp.GetFormError() != "" {
			refused.FormError = redact(resp.GetFormError(), info, c, conn)
		}
		return "", refused
	}
	namespace := strings.TrimSpace(resp.GetTrackerNamespace())
	if namespace == "" {
		return "", &ConnectionValidationError{FormError: "The tracker plugin didn't identify where its issues are kept."}
	}
	// The namespace is stored and compared whole, so like an issue id it
	// can't be masked: one that carries a credential isn't kept.
	if carriesSecret(namespace, info, c, conn) {
		return "", &ConnectionValidationError{FormError: "The tracker plugin identified where its issues are kept with one of the connection's credentials, so Silo didn't save it."}
	}
	return namespace, nil
}

// Create adds a connection after the plugin accepts it.
func (t *Trackers) Create(ctx context.Context, in ConnectionInput) (Connection, error) {
	if in.Name == nil || strings.TrimSpace(*in.Name) == "" {
		return Connection{}, invalid("name", "required", "Name the connection.")
	}
	info, err := t.tracker(ctx, in.PluginID, in.CapabilityID)
	if err != nil {
		return Connection{}, err
	}
	id, err := t.store.newID()
	if err != nil {
		return Connection{}, err
	}
	c := Connection{ID: id, Name: strings.TrimSpace(*in.Name), PluginID: in.PluginID, CapabilityID: in.CapabilityID,
		Enabled: true}
	applyConnectionInput(&c, in)
	if c.settings, err = mergeSettings(info, pluginsettings.Settings{}, in); err != nil {
		return Connection{}, err
	}
	if c.secretsURL, _, err = t.address(ctx, c); err != nil {
		return Connection{}, err
	}
	namespace, err := t.validate(ctx, c, info)
	if err != nil {
		return Connection{}, err
	}
	keyCiphertext, configCiphertext, err := t.encrypt(c)
	if err != nil {
		return Connection{}, err
	}
	categories, relays := declared(info)
	_, err = t.store.pool.Exec(ctx, `
		INSERT INTO issue_tracker_connections (id, name, plugin_id, capability_id, enabled, base_url, api_key_ciphertext,
			config_ciphertext, secrets_url, request_integration_id, match_by_email, tracker_namespace,
			relay_comments, show_tracker_messages, tracker_categories, relays_messages)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, ''), $11, $12, $13, $14, $15, $16)`,
		c.ID, c.Name, c.PluginID, c.CapabilityID, c.Enabled, strings.TrimSpace(c.BaseURL), keyCiphertext, configCiphertext,
		c.secretsURL, c.RequestIntegrationID, c.MatchByEmail, namespace, c.RelayComments, c.ShowTrackerMessages, categories, relays)
	if err != nil {
		return Connection{}, connectionWriteError(err)
	}
	return t.Get(ctx, c.ID)
}

func applyConnectionInput(c *Connection, in ConnectionInput) {
	if in.Name != nil {
		c.Name = strings.TrimSpace(*in.Name)
	}
	if in.Enabled != nil {
		c.Enabled = *in.Enabled
	}
	if in.BaseURL != nil {
		c.BaseURL = strings.TrimSpace(*in.BaseURL)
	}
	if in.APIKey != nil {
		c.apiKey = strings.TrimSpace(*in.APIKey)
	}
	if in.RequestIntegrationID != nil {
		c.RequestIntegrationID = strings.TrimSpace(*in.RequestIntegrationID)
	}
	if in.MatchByEmail != nil {
		c.MatchByEmail = *in.MatchByEmail
	}
	if in.RelayComments != nil {
		c.RelayComments = *in.RelayComments
	}
	if in.ShowTrackerMessages != nil {
		c.ShowTrackerMessages = *in.ShowTrackerMessages
	}
}

// RefreshDeclared brings each connection's copy of what its plugin declares
// (the categories it takes, whether it relays messages) up to date, for
// intake, which reads the copy without the plugin. The host runs it after
// every plugin install or update, so a plugin that starts taking a category
// gets the next report in it even while no issue work is due. A connection
// whose plugin is unavailable keeps its copy.
func (t *Trackers) RefreshDeclared(ctx context.Context) error {
	if t.plugins == nil {
		return nil
	}
	rows, err := t.store.pool.Query(ctx, `SELECT id, plugin_id, capability_id, tracker_categories, relays_messages
		FROM issue_tracker_connections`)
	if err != nil {
		return fmt.Errorf("issues: list connections: %w", err)
	}
	conns, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Connection, error) {
		var c Connection
		err := row.Scan(&c.ID, &c.PluginID, &c.CapabilityID, &c.Categories, &c.RelaysMessages)
		return c, err
	})
	if err != nil {
		return fmt.Errorf("issues: list connections: %w", err)
	}
	var errs []error
	for _, c := range conns {
		info, err := t.tracker(ctx, c.PluginID, c.CapabilityID)
		if err != nil {
			continue
		}
		errs = append(errs, t.saveDeclared(ctx, c, info))
	}
	return errors.Join(errs...)
}

// saveDeclared stores what info declares on connection c when it changed.
// It doesn't touch the revision: no administrator changed anything.
func (t *Trackers) saveDeclared(ctx context.Context, c Connection, info TrackerInfo) error {
	categories, relays := declared(info)
	if slices.Equal(categories, c.Categories) && relays == c.RelaysMessages {
		return nil
	}
	if _, err := t.store.pool.Exec(ctx, `UPDATE issue_tracker_connections SET tracker_categories = $2, relays_messages = $3
		WHERE id = $1`, c.ID, categories, relays); err != nil {
		return fmt.Errorf("issues: save declared tracker capabilities: %w", err)
	}
	return nil
}

// declared is what a tracker's plugin declares that intake and the worker
// read from the connection row: the categories it takes (nil for every one)
// and whether it relays messages.
func declared(info TrackerInfo) ([]string, bool) {
	var categories []string
	if c := info.Descriptor.GetCategories(); len(c) > 0 {
		categories = slices.Clone(c)
	}
	return categories, info.Descriptor.GetRelaysMessages()
}

// encrypt seals a connection's API key and settings, each bound to its row;
// an empty one is stored empty.
func (t *Trackers) encrypt(c Connection) (key, config string, err error) {
	if c.apiKey == "" && len(c.settings.Values) == 0 {
		return "", "", nil
	}
	if t.cipher == nil {
		return "", "", errors.New("issues: no cipher to store the connection's credentials")
	}
	if c.apiKey != "" {
		if key, err = t.cipher.Encrypt(c.apiKey, connectionKeyAAD(c.ID)); err != nil {
			return "", "", err
		}
	}
	if len(c.settings.Values) > 0 {
		raw, err := json.Marshal(c.settings)
		if err != nil {
			return "", "", invalid("config", "invalid", "The settings aren't valid JSON values.")
		}
		if config, err = t.cipher.Encrypt(string(raw), connectionConfigAAD(c.ID)); err != nil {
			return "", "", err
		}
	}
	return key, config, nil
}

func connectionWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return invalid("name", "duplicate", "Another connection has this name.")
	}
	return fmt.Errorf("issues: save connection: %w", err)
}

// Update changes a connection after guard approves its revision and the
// plugin accepts it. A change to where it points bumps its generation, which
// fences tracker work started before the change. Turning it off pauses it:
// the worker skips it and its writes are fenced, its issues keep their place,
// and new issues still queue for it when it is the active one, so turning it
// back on picks up where it stopped.
func (t *Trackers) Update(ctx context.Context, id string, in ConnectionInput, guard func(int64) error) (Connection, error) {
	current, err := t.get(ctx, id)
	if err != nil {
		return Connection{}, err
	}
	next := current
	applyConnectionInput(&next, in)
	if next.Name == "" {
		return Connection{}, invalid("name", "required", "Name the connection.")
	}
	// Renaming a connection or turning it off or on sends the plugin nothing,
	// so it works while the plugin is missing or refuses the settings.
	namespace := current.Namespace
	categories, relays := current.Categories, current.RelaysMessages
	if changesWhatPluginSees(current, next, in) {
		if namespace, err = t.checkWithPlugin(ctx, current, &next, in); err != nil {
			return Connection{}, err
		}
		if info, err := t.tracker(ctx, current.PluginID, current.CapabilityID); err == nil {
			categories, relays = declared(info)
		}
	}
	moved := next.BaseURL != current.BaseURL || next.apiKey != current.apiKey ||
		next.RequestIntegrationID != current.RequestIntegrationID ||
		!reflect.DeepEqual(next.settings.Values, current.settings.Values) || namespace != current.Namespace
	keyCiphertext, configCiphertext, err := t.encrypt(next)
	if err != nil {
		return Connection{}, err
	}
	tx, err := t.store.pool.Begin(ctx)
	if err != nil {
		return Connection{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockSettingsFirst(ctx, tx); err != nil {
		return Connection{}, err
	}
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM issue_tracker_connections WHERE id = $1 FOR UPDATE`, id).Scan(&revision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Connection{}, ErrNotFound
		}
		return Connection{}, err
	}
	if guard != nil {
		if err := guard(revision); err != nil {
			return Connection{}, err
		}
	}
	if revision != current.Revision {
		return Connection{}, ErrStale
	}
	if _, err := tx.Exec(ctx, `
		UPDATE issue_tracker_connections SET name = $2, enabled = $3, base_url = $4, api_key_ciphertext = $5,
			config_ciphertext = $6, request_integration_id = NULLIF($7, ''), match_by_email = $8, tracker_namespace = $9,
			generation = generation + CASE WHEN $10 THEN 1 ELSE 0 END, secrets_url = $11,
			relay_comments = $12, show_tracker_messages = $13, tracker_categories = $14, relays_messages = $15,
			revision = revision + 1, updated_at = now()
		WHERE id = $1`,
		id, next.Name, next.Enabled, next.BaseURL, keyCiphertext, configCiphertext, next.RequestIntegrationID, next.MatchByEmail,
		namespace, moved, next.secretsURL, next.RelayComments, next.ShowTrackerMessages, categories, relays); err != nil {
		return Connection{}, connectionWriteError(err)
	}
	// Comments queued while sharing was on stay in Silo once it is off.
	if current.RelayComments && !next.RelayComments {
		if err := cancelQueuedComments(ctx, tx, `issue_id IN (SELECT id FROM media_issues WHERE tracker_connection_id = $1)`, id); err != nil {
			return Connection{}, err
		}
	}
	// Changed plugin settings (a new library mapping, say) may let the
	// plugin take an issue it couldn't: each such open issue is tried again
	// now, rather than at its next daily retry.
	if !reflect.DeepEqual(next.settings.Values, current.settings.Values) {
		if _, err := tx.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now()
			WHERE tracker_connection_id = $1 AND tracker_state = 'unsupported' AND status = 'open'`, id); err != nil {
			return Connection{}, fmt.Errorf("issues: retry unsupported issues: %w", err)
		}
	}
	// Issues never filed anywhere follow a new namespace: each is tried on
	// the new tracker now, one the old tracker couldn't take and that ran
	// out of retries too.
	if namespace != current.Namespace {
		if _, err := tx.Exec(ctx, `UPDATE media_issues SET next_tracker_at = now()
			WHERE tracker_connection_id = $1 AND tracker_state IN ('pending', 'unsupported') AND NOT tracker_create_attempted`, id); err != nil {
			return Connection{}, fmt.Errorf("issues: schedule unfiled issues: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Connection{}, err
	}
	return t.Get(ctx, id)
}

// Delete removes a connection after guard approves its revision. Its issues
// stay in Silo, detached.
func (t *Trackers) Delete(ctx context.Context, id string, guard func(int64) error) error {
	tx, err := t.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockSettingsFirst(ctx, tx); err != nil {
		return err
	}
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM issue_tracker_connections WHERE id = $1 FOR UPDATE`, id).Scan(&revision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if guard != nil {
		if err := guard(revision); err != nil {
			return err
		}
	}
	if err := detachConnectionIssues(ctx, tx, id, "The tracker connection was deleted."); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM issue_tracker_connections WHERE id = $1`, id); err != nil {
		return fmt.Errorf("issues: delete connection: %w", err)
	}
	return tx.Commit(ctx)
}

// checkWithPlugin settles a write the plugin will see: it merges the
// settings into next, binds its secrets to the address it now points at,
// refuses secrets that would follow a change unasked, and has the plugin
// validate the result, returning its namespace.
func (t *Trackers) checkWithPlugin(ctx context.Context, current Connection, next *Connection, in ConnectionInput) (string, error) {
	info, err := t.tracker(ctx, current.PluginID, current.CapabilityID)
	if err != nil {
		return "", err
	}
	if next.settings, err = mergeSettings(info, current.settings, in); err != nil {
		return "", err
	}
	if next.secretsURL, _, err = t.address(ctx, *next); err != nil {
		return "", err
	}
	if err := secretsStayWithTheirSettings(current, *next, in); err != nil {
		return "", err
	}
	return t.validate(ctx, *next, info)
}

// changesWhatPluginSees reports whether a write changes what the plugin is
// sent: the address, a key, the settings or email matching.
func changesWhatPluginSees(current, next Connection, in ConnectionInput) bool {
	return in.Config != nil || len(in.ClearSecrets) > 0 || next.BaseURL != current.BaseURL ||
		next.apiKey != current.apiKey || next.RequestIntegrationID != current.RequestIntegrationID ||
		next.MatchByEmail != current.MatchByEmail ||
		(next.RelayComments && !current.RelayComments) || (next.ShowTrackerMessages && !current.ShowTrackerMessages)
}

// secretsStayWithTheirSettings refuses a save that would send a stored secret
// somewhere it wasn't saved for, as request servers and plugin settings do:
// a new base URL needs the API key entered again, and once the address (next
// .secretsURL, the borrowed server's included) or any other setting changes,
// every stored secret setting must be entered again, since a setting can name
// where the plugin connects.
func secretsStayWithTheirSettings(current, next Connection, in ConnectionInput) error {
	// Also while borrowing: the stored key stays beside the stored address,
	// and would go to the new one once borrowing stops.
	if in.APIKey == nil && current.apiKey != "" && next.BaseURL != current.BaseURL {
		return invalid("api_key", "required", "Enter the API key again for the new address.")
	}
	if next.secretsURL == current.secretsURL &&
		reflect.DeepEqual(publicValues(current.settings), publicValues(next.settings)) {
		return nil
	}
	missing := map[string]string{}
	for _, key := range next.settings.WriteOnly {
		if _, stored := current.settings.Values[key]; stored && !pluginsettings.Typed(in.Config, key) {
			missing[key] = "Enter this again: the tracker's address or settings changed."
		}
	}
	if len(missing) > 0 {
		return &ConnectionValidationError{FieldErrors: missing}
	}
	return nil
}

// publicValues is the settings without the ones saved as secret.
func publicValues(s pluginsettings.Settings) map[string]any {
	out := make(map[string]any, len(s.Values))
	for key, value := range s.Values {
		if !slices.Contains(s.WriteOnly, key) {
			out[key] = value
		}
	}
	return out
}

// lockSettingsFirst takes the settings row before a connection row, the
// order UpdateSettings uses, so a connection save and a settings save never
// wait on each other in a cycle.
func lockSettingsFirst(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM issue_settings WHERE id FOR UPDATE`); err != nil {
		return fmt.Errorf("issues: lock settings: %w", err)
	}
	return nil
}

// detachConnectionIssues stops mirroring a deleted connection's issues
// (issues no tracker holds drop the connection, so a reopen doesn't queue them
// for it) and stops new issues going to it.
func detachConnectionIssues(ctx context.Context, tx pgx.Tx, id, reason string) error {
	if _, err := tx.Exec(ctx, `UPDATE issue_settings SET active_tracker_connection_id = NULL,
		revision = revision + 1, updated_at = now() WHERE id AND active_tracker_connection_id = $1`, id); err != nil {
		return fmt.Errorf("issues: clear active connection: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE media_issues SET
			tracker_state = CASE WHEN external_id <> '' OR tracker_create_attempted THEN 'detached' ELSE 'none' END,
			tracker_connection_id = CASE WHEN external_id <> '' OR tracker_create_attempted THEN tracker_connection_id END,
			next_tracker_at = NULL, tracker_lease_until = NULL, tracker_lease_token = '', next_message_at = NULL,
			last_tracker_error = CASE WHEN tracker_state = 'none' THEN last_tracker_error ELSE $2 END, updated_at = now()
		WHERE tracker_connection_id = $1 AND tracker_state <> 'detached'`, id, reason); err != nil {
		return fmt.Errorf("issues: detach connection issues: %w", err)
	}
	return cancelQueuedComments(ctx, tx, `connection_id = $1`, id)
}

// execer runs a statement on the pool or in a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// cancelQueuedComments cancels the queued comments the condition selects
// (its placeholders start at $1): they stay in Silo.
func cancelQueuedComments(ctx context.Context, db execer, condition string, args ...any) error {
	if _, err := db.Exec(ctx, `UPDATE media_issue_tracker_outbox SET state = 'canceled', updated_at = now()
		WHERE state = 'pending' AND `+condition, args...); err != nil {
		return fmt.Errorf("issues: cancel queued comments: %w", err)
	}
	return nil
}

// test asks the plugin to test a connection.
func (t *Trackers) test(ctx context.Context, c Connection) ConnectionTestResult {
	info, err := t.tracker(ctx, c.PluginID, c.CapabilityID)
	if err != nil {
		return ConnectionTestResult{Message: err.Error()}
	}
	conn, err := t.effective(ctx, c, info)
	if err != nil {
		return ConnectionTestResult{Message: err.Error()}
	}
	client, err := t.plugins.Client(ctx, c.PluginID, c.CapabilityID)
	if err != nil {
		return ConnectionTestResult{Message: ErrTrackerUnavailable.Error()}
	}
	resp, err := client.TestConnection(ctx, &pluginv1.TestTrackerConnectionRequest{Connection: conn})
	if err != nil {
		return ConnectionTestResult{Message: "The tracker plugin didn't respond."}
	}
	return ConnectionTestResult{OK: resp.GetOk(), Message: redact(resp.GetMessage(), info, c, conn)}
}

// Test runs the plugin's connection test and records the result.
func (t *Trackers) Test(ctx context.Context, id string) (ConnectionTestResult, error) {
	c, err := t.get(ctx, id)
	if err != nil {
		return ConnectionTestResult{}, err
	}
	result := t.test(ctx, c)
	if _, err := t.store.pool.Exec(ctx, `UPDATE issue_tracker_connections SET last_check_at = now(), last_check_ok = $2,
		last_check_message = $3 WHERE id = $1`, id, result.OK, result.Message); err != nil {
		return ConnectionTestResult{}, err
	}
	return result, nil
}
