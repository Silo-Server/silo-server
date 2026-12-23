package permissions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// ErrAlreadyAccepted reports suggestions that were accepted before.
var ErrAlreadyAccepted = errors.New("the suggested request permissions were already accepted")

// Declared is a permission that exists while a request system is in use.
type Declared struct {
	Key         string   `json:"key"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	MediaTypes  []string `json:"media_types"`
	// Suggested is the plugin's advice for the server's setting. It has no
	// effect until an administrator accepts it.
	Suggested Level `json:"suggested"`
}

// Shared reports whether every request system shares the permission's settings.
func (d Declared) Shared() bool { return shared(d.Key) }

func shared(permission string) bool {
	return permission == contract.PermissionRequest || strings.HasPrefix(permission, contract.PermissionRequest+".")
}

// knownTypes are the media types a request system can have requests, settings
// and usage of: movies and series, and what it ever named beside them.
func knownTypes(names map[string]string) []string {
	return append([]string{contract.MediaMovie, contract.MediaSeries}, slices.Sorted(maps.Keys(names))...)
}

// pluginOf is the plugin a permission's settings are stored under.
func pluginOf(pluginID, permission string) string {
	if shared(permission) {
		return ""
	}
	return pluginID
}

// Catalog is what one request system last declared, with Silo's own request
// and request.approve first.
type Catalog struct {
	requestsystem.Owner
	MediaTypes []string
	// MediaTypeNames is what it calls each type but movie and series, also one
	// it no longer takes.
	MediaTypeNames      map[string]string
	Permissions         []Declared
	SuggestionsAccepted bool
	Revision            int64
}

// Observe records what a request system declares. Call it with every Describe
// answer, before the plugin gets an action. It grants nothing: a permission
// without a setting is off. A permission or media type that is no longer
// declared can't be used and keeps its settings for when it comes back; a new
// name for the same key changes the text alone. Pass the transaction that saves
// the rest of the description.
//
// Silo's own keys mean what Silo says. A declaration of "request" or
// "request.approve" is ignored, and "request.4k" keeps Silo's wording, so a
// plugin can't pass off something else under it.
func Observe(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, description *pluginv1.DescribeRequestSystemResponse) error {
	if owner.PluginID == "" || owner.CapabilityID == "" {
		return errors.New("a request system needs its plugin and capability")
	}
	if err := contract.ValidateDescription(description); err != nil {
		return fmt.Errorf("the request system's description: %w", err)
	}
	declared := []Declared{}
	for _, permission := range description.GetPermissions() {
		one := Declared{Key: permission.GetKey(), Name: permission.GetName(), Description: permission.GetDescription(),
			MediaTypes: permission.GetMediaTypes(), Suggested: LevelOff}
		switch permission.GetSuggested() {
		case pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED:
			one.Suggested = LevelAllowed
		case pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL:
			one.Suggested = LevelApproval
		}
		switch one.Key {
		case contract.PermissionRequest, contract.PermissionApprove:
			continue
		case contract.Permission4K:
			one.Name, one.Description = "Request in 4K", "Ask for the 4K version of a title."
		}
		if len(one.MediaTypes) == 0 {
			one.MediaTypes = description.GetMediaTypes()
		}
		declared = append(declared, one)
	}
	encoded, _ := json.Marshal(declared) // Only strings, so it can't fail.
	names := map[string]string{}
	maps.Copy(names, description.GetMediaTypeNames())
	delete(names, contract.MediaMovie)
	delete(names, contract.MediaSeries)
	if _, err := tx.Exec(ctx, `
		INSERT INTO request_permission_systems AS sy (plugin_id, capability_id, media_types, permissions, media_type_names)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (plugin_id, capability_id) DO UPDATE
			SET media_types = EXCLUDED.media_types, permissions = EXCLUDED.permissions,
				media_type_names = sy.media_type_names || EXCLUDED.media_type_names, updated_at = now()
			WHERE (sy.media_types, sy.permissions, sy.media_type_names)
				IS DISTINCT FROM (EXCLUDED.media_types, EXCLUDED.permissions, sy.media_type_names || EXCLUDED.media_type_names)`,
		owner.PluginID, owner.CapabilityID, description.GetMediaTypes(), encoded, names); err != nil {
		return fmt.Errorf("recording declared request permissions: %w", err)
	}
	return nil
}

// Catalog returns what the request system last declared, or
// requests.ErrNotFound for one Silo has not heard from.
func (s *Store) Catalog(ctx context.Context, owner requestsystem.Owner) (*Catalog, error) {
	return readCatalog(ctx, s.pool, owner, "")
}

func readCatalog(ctx context.Context, db querier, owner requestsystem.Owner, lock string) (*Catalog, error) {
	out := &Catalog{Owner: owner}
	var declared []byte
	err := db.QueryRow(ctx, `
		SELECT media_types, media_type_names, permissions, suggestions_accepted_at IS NOT NULL, revision
		FROM request_permission_systems WHERE plugin_id = $1 AND capability_id = $2 `+lock,
		owner.PluginID, owner.CapabilityID).Scan(&out.MediaTypes, &out.MediaTypeNames, &declared, &out.SuggestionsAccepted, &out.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, requests.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading declared request permissions: %w", err)
	}
	if err := json.Unmarshal(declared, &out.Permissions); err != nil {
		return nil, fmt.Errorf("reading declared request permissions: %w", err)
	}
	out.Permissions = slices.Insert(out.Permissions, 0,
		Declared{Key: contract.PermissionRequest, Name: "Request titles",
			Description: "Set a media type here only if it differs from the general request settings. A type with its own limit counts separately.",
			MediaTypes:  out.MediaTypes, Suggested: LevelOff},
		Declared{Key: contract.PermissionApprove, Name: "Approve requests", Description: "Approve and decline other people’s requests.",
			MediaTypes: out.MediaTypes, Suggested: LevelOff})
	return out, nil
}

// AcceptSuggestions turns the plugin's suggestions into server settings,
// once, for the declaration with this revision (AnyRevision for whichever is
// current). A permission the server already has a setting for keeps it.
func (s *Store) AcceptSuggestions(ctx context.Context, owner requestsystem.Owner, revision int64) (*Catalog, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("accepting suggested request permissions: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	catalog, err := readCatalog(ctx, tx, owner, "FOR UPDATE")
	if err != nil {
		return nil, err
	}
	if revision != AnyRevision && revision != catalog.Revision {
		return nil, requests.ErrStaleRevision
	}
	if catalog.SuggestionsAccepted {
		return nil, ErrAlreadyAccepted
	}
	scope, _, _, err := lockScope(ctx, tx, Scope{})
	if err != nil {
		return nil, err
	}
	var settings []Setting
	for _, declared := range catalog.Permissions {
		for _, mediaType := range declared.MediaTypes {
			if declared.Suggested != LevelOff {
				settings = append(settings, Setting{Permission: declared.Key, MediaType: mediaType, Level: declared.Suggested, LimitMode: requests.LimitModeUnlimited})
			}
		}
	}
	if err := insertSettings(ctx, tx, scope, owner.PluginID, settings, `ON CONFLICT DO NOTHING`); err != nil {
		return nil, err
	}
	if _, err := touchScope(ctx, tx, scope); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE request_permission_systems SET suggestions_accepted_at = now()
		WHERE plugin_id = $1 AND capability_id = $2`, owner.PluginID, owner.CapabilityID); err != nil {
		return nil, fmt.Errorf("accepting suggested request permissions: %w", err)
	}
	if catalog, err = readCatalog(ctx, tx, owner, ""); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("accepting suggested request permissions: %w", err)
	}
	return catalog, nil
}
