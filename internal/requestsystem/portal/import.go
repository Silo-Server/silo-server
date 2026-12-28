package portal

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/plugins"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
)

// ImportProblem is safe to show to the administrator. Never forward errors
// from a runtime that received credentials.
type ImportProblem struct{ Message string }

func (p *ImportProblem) Error() string { return p.Message }

var errCannotImport = &ImportProblem{"Could not import the saved settings. Enter the plugin settings manually."}

func (m *Manager) canImport(ctx context.Context, target plugins.RequestSystem) (bool, error) {
	var ok bool
	err := m.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM request_integrations WHERE enabled AND imported_config_id IS NULL
       AND installation_id=$1 AND plugin_id=$2 AND capability_id=$3)
       AND NOT EXISTS (SELECT FROM plugin_runtime_configs WHERE plugin_installation_id=$1)
       AND NOT EXISTS (SELECT FROM plugin_provision_ownership WHERE plugin_installation_id=$1 AND config_fields <> '{}'::jsonb)
       AND NOT EXISTS (SELECT FROM request_system_rules WHERE plugin_id=$2 AND capability_id=$4)`,
		target.InstallationID, target.PluginID, target.ImportFromRouter, target.CapabilityID).Scan(&ok)
	return ok, err
}

// ImportAndChoose checks the original connections in a temporary process.
// Nothing becomes active until settings, rules, permissions and selection
// commit together. Borrowers keep the original connection ID and follow the
// imported entry's key from then on.
func (m *Manager) ImportAndChoose(ctx context.Context, owner requestsystem.Owner, shareEmail bool, expected int64) (*Settings, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	target, err := m.find(ctx, owner)
	if err != nil {
		return nil, err
	}
	ok, err := m.canImport(ctx, *target)
	if err != nil {
		return nil, err
	}
	if !ok || target.ImportFromRouter == "" {
		return nil, &ImportProblem{"Import requires saved enabled connections from an earlier version of Silo for this plugin installation and no existing plugin settings or rules."}
	}
	source, err := m.source.RouterSettings(ctx, nil, target.InstallationID, target.PluginID, target.ImportFromRouter)
	if err != nil {
		return nil, err
	}
	request, err := importRequest(source)
	if err != nil {
		return nil, err
	}
	client, err := m.client(ctx, owner)
	if err != nil {
		return nil, err
	}
	plan, err := client.PlanImport(ctx, request)
	if err != nil {
		return nil, ErrUnavailable
	}
	entries, converted, err := importPlan(source, plan)
	if err != nil {
		return nil, err
	}
	if len(converted) > 0 && !target.SupportsRules {
		return nil, errCannotImport
	}
	var description *pluginv1.DescribeRequestSystemResponse
	check := func(staged *pluginhost.RequestSystemClient) error {
		desc, err := staged.Describe(ctx)
		if err != nil || contract.ValidateDescription(desc) != nil || !desc.GetReady() {
			return errCannotImport
		}
		description = desc
		system := &System{Owner: owner, MediaTypes: mediaTypes(desc)}
		ask := func(ctx context.Context, _ *System, req *pluginv1.RequestRuleFormRequest) (*pluginv1.RequestRuleFormResponse, error) {
			return askRuleForm(ctx, staged, req)
		}
		for i := range converted {
			if err := checkRule(ctx, system, &converted[i], nil, "", ask); err != nil {
				return &ImportProblem{fmt.Sprintf("Could not import the saved rule %q. Enter the plugin settings and rules manually.", converted[i].Name)}
			}
		}
		return nil
	}
	asked, err := m.now(ctx)
	if err != nil {
		return nil, err
	}
	var saved *Settings
	save := func(tx pgx.Tx) error {
		latest, err := m.source.RouterSettings(ctx, tx, target.InstallationID, target.PluginID, target.ImportFromRouter)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(latest, source) {
			return ErrStaleSettings
		}
		if err := linkImportedConnections(ctx, tx, source.Connections, plan); err != nil {
			return err
		}
		if err := rules.Import(ctx, tx, owner, converted); err != nil {
			return err
		}
		saved, err = m.saveChoice(ctx, tx, owner, shareEmail, expected, asked, description)
		return err
	}
	err = m.plugins.ImportRequestConfig(ctx, *target, entries, check, save)
	var validation *plugins.ConfigValidationError
	switch {
	case errors.As(err, &validation):
		return nil, &ImportProblem{validation.Message}
	case errors.Is(err, plugins.ErrImportConfigured), errors.Is(err, plugins.ErrInstallationChanged), errors.Is(err, rules.ErrStale):
		return nil, ErrStaleSettings
	case errors.Is(err, rules.ErrTooMany):
		return nil, &ImportProblem{err.Error()}
	case err != nil:
		return nil, err
	}
	return saved, nil
}

// The plugin's entries are already staged in tx. Bind to the row, since a
// later installation or a new server can reuse the same settings key.
func linkImportedConnections(ctx context.Context, tx pgx.Tx, source []mediarequests.Integration, plan *pluginv1.PlanRequestImportResponse) error {
	keys := make(map[string]string, len(source))
	for _, c := range plan.GetConnections() {
		keys[c.GetConnectionId()] = c.GetKey()
	}
	for _, c := range source {
		tag, err := tx.Exec(ctx, `UPDATE request_integrations i
 SET imported_config_id = cfg.id, api_key_ref = '', updated_at = now()
 FROM plugin_runtime_configs cfg
 WHERE i.id = $1 AND i.revision = $2 AND i.imported_config_id IS NULL
   AND cfg.plugin_installation_id = i.installation_id AND cfg.config_key = $3`, c.ID, c.Revision, keys[c.ID])
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrStaleSettings
		}
	}
	return nil
}

// Only send a router its own settings. The original address and key never
// make a round trip through either the planner or the browser.
func importRequest(source mediarequests.RouterSettings) (*pluginv1.PlanRequestImportRequest, error) {
	req := &pluginv1.PlanRequestImportRequest{Advanced: source.Advanced}
	if len(source.Connections) == 0 {
		return nil, errCannotImport
	}
	owns := map[string]bool{}
	for _, c := range source.Connections {
		owns[c.ID] = true
		values, err := structpb.NewStruct(c.PluginConfig)
		if err != nil {
			return nil, errCannotImport
		}
		req.Connections = append(req.Connections, &pluginv1.ImportConnection{Id: c.ID, Name: c.Name, Config: values, SupportedMediaTypes: c.SupportedMediaTypes})
	}
	destination := func(dest mediarequests.RouteDestination) (*pluginv1.ImportDestination, error) {
		if dest.IntegrationID == "" {
			return nil, nil
		}
		if !owns[dest.IntegrationID] {
			return nil, &ImportProblem{"A saved routing rule uses a disabled server or a different plugin and cannot be imported. Enter the plugin settings manually."}
		}
		values, err := structpb.NewStruct(dest.Overrides)
		if err != nil {
			return nil, errCannotImport
		}
		return &pluginv1.ImportDestination{ConnectionId: dest.IntegrationID, Overrides: values}, nil
	}
	for _, r := range source.Routes {
		hd, err := destination(r.HD)
		if err != nil {
			return nil, err
		}
		uhd, err := destination(r.UHD)
		if err != nil {
			return nil, err
		}
		req.Routes = append(req.Routes, &pluginv1.ImportRoute{Id: r.ID, MediaType: string(r.MediaType), Fallback: r.IsFallback, Hd: hd, Uhd: uhd, SkipUhd: r.SkipUHD})
	}
	return req, nil
}

// Bind every setting to one source. The plugin chooses its field values,
// never the conditions, names, enabled flags or order of the original rules.
func importPlan(source mediarequests.RouterSettings, plan *pluginv1.PlanRequestImportResponse) (map[string]map[string]any, []rules.Rule, error) {
	if problem := strings.TrimSpace(plan.GetProblem()); problem != "" {
		if utf8.RuneCountInString(problem) > contract.MaxTextRunes || strings.ContainsRune(problem, 0) {
			return nil, nil, errCannotImport
		}
		return nil, nil, &ImportProblem{problem}
	}
	if len(plan.GetConnections()) != len(source.Connections) {
		return nil, nil, errCannotImport
	}
	byID := map[string]mediarequests.Integration{}
	for _, c := range source.Connections {
		byID[c.ID] = c
	}
	entries := map[string]map[string]any{}
	for _, entry := range plan.GetConnections() {
		c, ok := byID[entry.GetConnectionId()]
		if !ok || entry.GetKey() == "" || entries[entry.GetKey()] != nil {
			return nil, nil, errCannotImport
		}
		delete(byID, c.ID)
		value := entry.GetValues().AsMap()
		value["url"], value["api_key"] = c.BaseURL, c.APIKeyRef
		entries[entry.GetKey()] = value
	}
	byRoute := map[string]map[string]any{}
	for _, r := range plan.GetRules() {
		if byRoute[r.GetRouteId()] != nil {
			return nil, nil, errCannotImport
		}
		byRoute[r.GetRouteId()] = r.GetValues().AsMap()
	}
	var converted []rules.Rule
	for _, r := range source.Routes {
		if r.IsFallback {
			continue
		}
		values := byRoute[r.ID]
		if len(values) == 0 || !slices.Contains([]string{"movie", "series"}, string(r.MediaType)) {
			return nil, nil, errCannotImport
		}
		converted = append(converted, rules.Rule{Name: r.Name, MediaType: string(r.MediaType), Enabled: r.Enabled, Conditions: r.Conditions, Values: values})
		delete(byRoute, r.ID)
	}
	if len(byRoute) > 0 {
		return nil, nil, errCannotImport
	}
	return entries, converted, nil
}
