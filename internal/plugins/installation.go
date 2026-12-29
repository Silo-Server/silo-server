package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/secret"
)

var ErrInstallationNotFound = errors.New("plugin installation not found")
var ErrArchiveNotFound = errors.New("plugin archive not found")

// ErrArchiveUnreadable marks a stored plugin archive that won't open or
// extract, or doesn't match the installation row it was read for. That plugin
// can't load from it; other plugins are unaffected.
var ErrArchiveUnreadable = errors.New("stored plugin archive is unreadable")

var ErrInstallationDisabled = errors.New("plugin installation is disabled")

// ErrInstallationChanged refuses a write guarded on the installation's state
// (UpdateInstallationInput.IfVersion or IfInstallPath) after another install
// or update changed that state.
var ErrInstallationChanged = errors.New("plugin installation changed since it was read")

// ErrPluginAlreadyInstalled refuses a new installation of a plugin that
// another install created first; a plugin has at most one installation.
var ErrPluginAlreadyInstalled = errors.New("plugin is already installed")

// ErrNoUpdateAvailable refuses to apply a recorded update when the
// installation records none, records a version that isn't newer than the
// installed one, or has no repository left to install it from.
var ErrNoUpdateAvailable = errors.New("no update available for plugin")

// ErrBuiltinInstallationImmutable is returned when a caller tries to mutate
// the reserved builtin-host installation row (delete, update, config, ...).
var ErrBuiltinInstallationImmutable = errors.New("builtin installation cannot be modified")

// Installation kinds. A 'builtin' installation is the reserved row that
// anchors built-in host provider capabilities (silo.builtin); it has no
// archive, manifest, or binary and must never be launched, updated, or
// deleted. Generic reads must NOT filter builtins — the metadata chain's
// enabled-check depends on reading them.
const (
	KindPlugin  = "plugin"
	KindBuiltin = "builtin"
)

type Installation struct {
	ID                int
	RepositoryID      *int
	PluginID          string
	Version           string
	InstallPath       string
	Enabled           bool
	Kind              string  `json:"kind"`
	UpdatePolicy      string  `json:"update_policy"`
	AvailableVersion  *string `json:"available_version,omitempty"`
	CreatedAt         time.Time
	UpdatedAt         time.Time
	RuntimeGeneration int64 `json:"-"`
	// UpdateFailure is the last automatic update Silo refused to apply, or
	// nil. A changed installed version or a later pass that does not fail
	// clears it.
	UpdateFailure *UpdateFailure `json:"-"`
	// Signature is the release signature check of the installed package,
	// recorded when it was installed and never re-run.
	Signature Signature `json:"-"`
}

// UpdateFailure records an automatic update that was refused. Reason is
// written for the admin and carries no URL, checksum or credential.
type UpdateFailure struct {
	Version  string
	Reason   string
	FailedAt time.Time
}

// IsBuiltin reports whether this is the reserved builtin-host installation.
func (i *Installation) IsBuiltin() bool {
	return i != nil && i.Kind == KindBuiltin
}

type Capability struct {
	InstallationID int
	Type           string
	ID             string
	Metadata       map[string]any
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type InstallationArchive struct {
	InstallationID int
	ManifestJSON   []byte
	Checksum       string
	Bytes          []byte
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type CreateInstallationInput struct {
	// Automatic changes require authority that full restore can withhold.
	automatic    bool
	RepositoryID int
	PluginID     string
	Version      string
	InstallPath  string
	Enabled      bool
	UpdatePolicy string
	Capabilities []Capability
	// Signature is the package's release signature check. A zero value
	// records unknown.
	Signature Signature
	// Archive is the package stored in plugin_archives, written with the row.
	Archive ArchiveInput
}

type UpdateInstallationInput struct {
	// Automatic changes require authority that full restore can withhold.
	automatic        bool
	Version          *string
	InstallPath      *string
	Enabled          *bool
	UpdatePolicy     *string
	AvailableVersion *string
	Capabilities     []Capability
	// Restart durably requests a new process on every resident host.
	Restart bool
	// SetRepository records RepositoryID as where the installed package now
	// comes from. A nil RepositoryID clears it, as for an uploaded package.
	SetRepository bool
	RepositoryID  *int
	// UpdateFailure records a refused automatic update; ClearUpdateFailure
	// removes the record. Setting Version also removes it, since the record
	// is about updating from the version that was installed.
	UpdateFailure      *UpdateFailure
	ClearUpdateFailure bool
	// Signature, when set, replaces the recorded release signature check, as
	// when a new package replaces the installed one.
	Signature *Signature
	// Archive, when set, replaces the stored package in the same transaction
	// as the row, so the two never name different releases.
	Archive *ArchiveInput
	// IfVersion and IfInstallPath, when set, apply the update only while the
	// row still holds that version and install path; otherwise nothing is
	// written and Update returns ErrInstallationChanged. A replacement guards
	// on the install path it was prepared against, so one that finishes after
	// another install can't overwrite it, and an update check guards its
	// refusal record so it can't land on a newer version.
	IfVersion     *string
	IfInstallPath *string
	// Clearing an update notice guards the notice read from this release.
	ifAvailableVersion *string
}

// ArchiveInput is a package for the installation's plugin_archives row.
type ArchiveInput struct {
	ManifestJSON []byte
	Checksum     string
	Bytes        []byte
}

type InstallationStore struct {
	archiveCache *ArchiveCache
	pool         installationDB
	cipher       *secret.Cipher
}

// installationDB is a pool or a caller's transaction: Begin on a
// transaction opens a savepoint, so the store's own multi-statement writes
// stay atomic inside it.
type installationDB interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func NewInstallationStore(pool *pgxpool.Pool, ciphers ...*secret.Cipher) *InstallationStore {
	if pool == nil {
		return &InstallationStore{}
	}
	store := &InstallationStore{pool: pool}
	if len(ciphers) > 0 {
		store.cipher = ciphers[0]
	}
	return store
}

// WithTx returns a store whose reads and writes run in tx, so an
// installation commits or rolls back with the caller's other writes.
func (s *InstallationStore) WithTx(tx pgx.Tx) *InstallationStore {
	return &InstallationStore{pool: tx, cipher: s.cipher}
}

const installationColumns = `id, repository_id, plugin_id, version, install_path, enabled, kind, update_policy, available_version, created_at, updated_at, runtime_generation, update_failed_version, update_failure_reason, update_failed_at, signature_state, signature_source_repo, signature_verified_at`
const capabilityColumns = `plugin_installation_id, capability_type, capability_id, metadata, created_at, updated_at`
const archiveColumns = `plugin_installation_id, manifest_json, checksum, archive_bytes, created_at, updated_at`

func scanInstallation(row pgx.Row) (*Installation, error) {
	var installation Installation
	var repositoryID *int
	var failedVersion, failureReason *string
	var failedAt *time.Time
	var signatureState string
	if err := row.Scan(
		&installation.ID,
		&repositoryID,
		&installation.PluginID,
		&installation.Version,
		&installation.InstallPath,
		&installation.Enabled,
		&installation.Kind,
		&installation.UpdatePolicy,
		&installation.AvailableVersion,
		&installation.CreatedAt,
		&installation.UpdatedAt,
		&installation.RuntimeGeneration,
		&failedVersion,
		&failureReason,
		&failedAt,
		&signatureState,
		&installation.Signature.SourceRepo,
		&installation.Signature.VerifiedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInstallationNotFound
		}
		return nil, fmt.Errorf("scanning plugin installation: %w", err)
	}
	installation.RepositoryID = repositoryID
	installation.Signature.State = SignatureState(signatureState)
	if failedVersion != nil && failureReason != nil && failedAt != nil {
		installation.UpdateFailure = &UpdateFailure{Version: *failedVersion, Reason: *failureReason, FailedAt: *failedAt}
	}
	return &installation, nil
}

func scanCapabilities(rows pgx.Rows) ([]*Capability, error) {
	var capabilities []*Capability
	for rows.Next() {
		var capability Capability
		var metadataJSON []byte
		if err := rows.Scan(
			&capability.InstallationID,
			&capability.Type,
			&capability.ID,
			&metadataJSON,
			&capability.CreatedAt,
			&capability.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning plugin capability: %w", err)
		}
		capability.Metadata = map[string]any{}
		if len(metadataJSON) > 0 {
			if err := json.Unmarshal(metadataJSON, &capability.Metadata); err != nil {
				return nil, fmt.Errorf("unmarshaling plugin capability metadata: %w", err)
			}
		}
		capabilities = append(capabilities, &capability)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating plugin capabilities: %w", err)
	}
	return capabilities, nil
}

func scanArchive(row pgx.Row) (*InstallationArchive, error) {
	var archive InstallationArchive
	if err := row.Scan(
		&archive.InstallationID,
		&archive.ManifestJSON,
		&archive.Checksum,
		&archive.Bytes,
		&archive.CreatedAt,
		&archive.UpdatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrArchiveNotFound
		}
		return nil, fmt.Errorf("scanning plugin archive: %w", err)
	}
	return &archive, nil
}

// Create writes a new installation with its capabilities and stored package
// in one transaction. A plugin that already has an installation is
// ErrPluginAlreadyInstalled.
func (s *InstallationStore) Create(ctx context.Context, input CreateInstallationInput) (*Installation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create installation transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := admitPluginInstallationChange(ctx, tx, input.automatic); err != nil {
		return nil, err
	}

	updatePolicy := input.UpdatePolicy
	if updatePolicy == "" {
		updatePolicy = "auto"
	}
	signatureState := input.Signature.State
	if signatureState == "" {
		signatureState = SignatureStateUnknown
	}
	query := `INSERT INTO plugin_installations (repository_id, plugin_id, version, install_path, enabled, update_policy,
			signature_state, signature_source_repo, signature_verified_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING ` + installationColumns
	installation, err := scanInstallation(tx.QueryRow(
		ctx,
		query,
		nilIfZero(input.RepositoryID),
		input.PluginID,
		input.Version,
		input.InstallPath,
		input.Enabled,
		updatePolicy,
		string(signatureState),
		input.Signature.SourceRepo,
		input.Signature.VerifiedAt,
	))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "idx_plugin_installations_plugin_id" {
			return nil, ErrPluginAlreadyInstalled
		}
		return nil, fmt.Errorf("creating plugin installation: %w", err)
	}

	if err := s.replaceCapabilities(ctx, tx, installation.ID, input.Capabilities); err != nil {
		return nil, err
	}
	if err := saveArchive(ctx, tx, installation.ID, input.Archive.ManifestJSON, input.Archive.Checksum, input.Archive.Bytes); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create installation transaction: %w", err)
	}
	return installation, nil
}

func (s *InstallationStore) GetByID(ctx context.Context, id int) (*Installation, error) {
	query := `SELECT ` + installationColumns + ` FROM plugin_installations WHERE id = $1`
	return scanInstallation(s.pool.QueryRow(ctx, query, id))
}

func (s *InstallationStore) List(ctx context.Context) ([]*Installation, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+installationColumns+` FROM plugin_installations ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("listing plugin installations: %w", err)
	}
	defer rows.Close()

	var installations []*Installation
	for rows.Next() {
		installation, err := scanInstallation(rows)
		if err != nil {
			return nil, err
		}
		installations = append(installations, installation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating plugin installations: %w", err)
	}
	return installations, nil
}

func (s *InstallationStore) ListEnabled(ctx context.Context) ([]*Installation, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+installationColumns+` FROM plugin_installations WHERE enabled = true ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("listing enabled plugin installations: %w", err)
	}
	defer rows.Close()

	var installations []*Installation
	for rows.Next() {
		installation, err := scanInstallation(rows)
		if err != nil {
			return nil, err
		}
		installations = append(installations, installation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating enabled plugin installations: %w", err)
	}
	return installations, nil
}

func (s *InstallationStore) ListByPluginID(ctx context.Context, pluginID string) ([]*Installation, error) {
	rows, err := s.pool.Query(
		ctx,
		`SELECT `+installationColumns+` FROM plugin_installations WHERE plugin_id = $1 ORDER BY id ASC`,
		pluginID,
	)
	if err != nil {
		return nil, fmt.Errorf("listing plugin installations for plugin %q: %w", pluginID, err)
	}
	defer rows.Close()

	var installations []*Installation
	for rows.Next() {
		installation, err := scanInstallation(rows)
		if err != nil {
			return nil, err
		}
		installations = append(installations, installation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating plugin installations for plugin %q: %w", pluginID, err)
	}
	return installations, nil
}

func (s *InstallationStore) Update(ctx context.Context, id int, input UpdateInstallationInput) error {
	return s.update(ctx, id, input, false)
}

// updateProvisioned is reserved for the declaration writer, which checks
// package and binding eligibility for the entire declaration in its transaction.
func (s *InstallationStore) updateProvisioned(ctx context.Context, id int, input UpdateInstallationInput) error {
	return s.update(ctx, id, input, true)
}

func (s *InstallationStore) update(ctx context.Context, id int, input UpdateInstallationInput, provisioning bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin update installation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := admitPluginInstallationChange(ctx, tx, input.automatic); err != nil {
		return err
	}

	touchesBindings := input.Enabled != nil || input.Capabilities != nil
	if touchesBindings && !provisioning {
		if err := lockAuthBindings(ctx, tx); err != nil {
			return err
		}
	}
	if err := lockPluginInstallation(ctx, tx, id); err != nil {
		return err
	}
	installation, err := s.WithTx(tx).GetByID(ctx, id)
	if err != nil {
		return err
	}
	if installation.IsBuiltin() {
		return ErrBuiltinInstallationImmutable
	}
	if !input.matches(installation) {
		return ErrInstallationChanged
	}

	if !provisioning {
		if err := s.guardInstallationUpdate(ctx, tx, installation, input); err != nil {
			return err
		}
	}

	// Peers can miss both sides of a disable/enable cycle. Advance the runtime
	// even if the final enabled value matches what their last poll read.
	if input.Enabled != nil && *input.Enabled != installation.Enabled {
		input.Restart = true
	}
	setClauses, args := installationUpdateClauses(input)

	var guard signInGuard
	if touchesBindings && !provisioning {
		if guard, err = beginSignInGuard(ctx, tx); err != nil {
			return err
		}
	}

	// A guarded write always runs the row update, so the guard also holds
	// for an Archive or Capabilities write that changes no column.
	if len(setClauses) > 0 || input.IfVersion != nil || input.IfInstallPath != nil {
		if err := updateInstallationRow(ctx, tx, id, input, setClauses, args); err != nil {
			return err
		}
	}

	if a := input.Archive; a != nil {
		if err := saveArchive(ctx, tx, id, a.ManifestJSON, a.Checksum, a.Bytes); err != nil {
			return err
		}
	}

	if input.Capabilities != nil {
		if err := s.replaceCapabilities(ctx, tx, id, input.Capabilities); err != nil {
			return err
		}
	}

	if !provisioning && (input.Capabilities != nil || (input.Enabled != nil && *input.Enabled)) {
		if err := validateInstallationAuthBindings(ctx, tx, id); err != nil {
			return err
		}
	}
	if touchesBindings && !provisioning {
		if err := guard.finish(ctx, tx); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit update installation transaction: %w", err)
	}
	return nil
}

func (input UpdateInstallationInput) matches(installation *Installation) bool {
	return (input.IfVersion == nil || *input.IfVersion == installation.Version) &&
		(input.IfInstallPath == nil || *input.IfInstallPath == installation.InstallPath) &&
		(input.ifAvailableVersion == nil || (installation.AvailableVersion != nil && *input.ifAvailableVersion == *installation.AvailableVersion))
}

func installationUpdateClauses(input UpdateInstallationInput) ([]string, []any) {
	var setClauses []string
	var args []any
	argIndex := 1

	if input.Version != nil {
		setClauses = append(setClauses, fmt.Sprintf("version = $%d", argIndex))
		args = append(args, *input.Version)
		argIndex++
	}
	if input.InstallPath != nil {
		setClauses = append(setClauses, fmt.Sprintf("install_path = $%d", argIndex))
		args = append(args, *input.InstallPath)
		argIndex++
	}
	if input.Enabled != nil {
		setClauses = append(setClauses, fmt.Sprintf("enabled = $%d", argIndex))
		args = append(args, *input.Enabled)
		argIndex++
	}
	if input.UpdatePolicy != nil {
		setClauses = append(setClauses, fmt.Sprintf("update_policy = $%d", argIndex))
		args = append(args, *input.UpdatePolicy)
		argIndex++
	}
	if input.AvailableVersion != nil {
		setClauses = append(setClauses, fmt.Sprintf("available_version = $%d", argIndex))
		args = append(args, *input.AvailableVersion)
		argIndex++
	}
	if input.Restart {
		setClauses = append(setClauses, "runtime_generation = runtime_generation + 1")
	}
	if input.SetRepository {
		setClauses = append(setClauses, fmt.Sprintf("repository_id = $%d", argIndex))
		args = append(args, input.RepositoryID)
		argIndex++
	}
	if sig := input.Signature; sig != nil {
		state := sig.State
		if state == "" {
			state = SignatureStateUnknown
		}
		setClauses = append(setClauses, fmt.Sprintf("signature_state = $%d, signature_source_repo = $%d, signature_verified_at = $%d", argIndex, argIndex+1, argIndex+2))
		args = append(args, string(state), sig.SourceRepo, sig.VerifiedAt)
		argIndex += 3
	}
	switch {
	case input.UpdateFailure != nil:
		setClauses = append(setClauses, fmt.Sprintf("update_failed_version = $%d, update_failure_reason = $%d, update_failed_at = $%d", argIndex, argIndex+1, argIndex+2))
		args = append(args, input.UpdateFailure.Version, input.UpdateFailure.Reason, input.UpdateFailure.FailedAt)
		argIndex += 3
	case input.ClearUpdateFailure || input.Version != nil:
		setClauses = append(setClauses, "update_failed_version = NULL, update_failure_reason = NULL, update_failed_at = NULL")
	}

	return setClauses, args
}

// updateInstallationRow runs one installation row update with setClauses,
// whose placeholders take args, under input's IfVersion and IfInstallPath
// guards.
func updateInstallationRow(ctx context.Context, tx pgx.Tx, id int, input UpdateInstallationInput, setClauses []string, args []any) error {
	setClauses = append(setClauses, "updated_at = NOW()")
	args = append(args, id)
	where := fmt.Sprintf("id = $%d", len(args))
	guarded := false
	if input.IfVersion != nil {
		args = append(args, *input.IfVersion)
		where += fmt.Sprintf(" AND version = $%d", len(args))
		guarded = true
	}
	if input.IfInstallPath != nil {
		args = append(args, *input.IfInstallPath)
		where += fmt.Sprintf(" AND install_path = $%d", len(args))
		guarded = true
	}
	query := fmt.Sprintf("UPDATE plugin_installations SET %s WHERE %s", strings.Join(setClauses, ", "), where)
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		// A repository deleted after the caller resolved it, as while an
		// update downloaded its package, can't be set on the row.
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" &&
			pgErr.ConstraintName == "plugin_installations_repository_id_fkey" {
			return ErrRepositoryNotFound
		}
		return fmt.Errorf("updating plugin installation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if guarded {
			return ErrInstallationChanged
		}
		return ErrInstallationNotFound
	}
	return nil
}

// ListEnabledWithCapabilityTypes returns the enabled installations that
// declare at least one capability of the given types, in id order. One
// query replaces a ListEnabled + per-installation ListCapabilities fan-out
// for callers that only need membership, such as the resident supervisor.
func (s *InstallationStore) ListEnabledWithCapabilityTypes(ctx context.Context, capabilityTypes []string) ([]*Installation, error) {
	if len(capabilityTypes) == 0 {
		return nil, nil
	}
	query := `SELECT ` + installationColumns + ` FROM plugin_installations
		WHERE enabled = true
		  AND EXISTS (
			SELECT 1 FROM plugin_capabilities
			WHERE plugin_capabilities.plugin_installation_id = plugin_installations.id
			  AND plugin_capabilities.capability_type = ANY($1)
		  )
		ORDER BY id ASC`
	rows, err := s.pool.Query(ctx, query, capabilityTypes)
	if err != nil {
		return nil, fmt.Errorf("listing enabled plugin installations by capability type: %w", err)
	}
	defer rows.Close()

	var installations []*Installation
	for rows.Next() {
		installation, err := scanInstallation(rows)
		if err != nil {
			return nil, err
		}
		installations = append(installations, installation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating enabled plugin installations by capability type: %w", err)
	}
	return installations, nil
}

func (s *InstallationStore) ListCapabilities(ctx context.Context, installationID int) ([]*Capability, error) {
	query := `SELECT ` + capabilityColumns + ` FROM plugin_capabilities
		WHERE plugin_installation_id = $1
		ORDER BY capability_type ASC, capability_id ASC`
	rows, err := s.pool.Query(ctx, query, installationID)
	if err != nil {
		return nil, fmt.Errorf("listing plugin capabilities: %w", err)
	}
	defer rows.Close()
	return scanCapabilities(rows)
}

// ListCapabilitiesOfType lists one capability type across every installation
// that is not builtin, enabled or not. q may be a transaction, so a caller that
// holds one needs no second pool connection.
func ListCapabilitiesOfType(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, capabilityType string,
) ([]*Capability, error) {
	rows, err := q.Query(ctx, `SELECT c.plugin_installation_id, c.capability_type, c.capability_id, c.metadata, c.created_at, c.updated_at
		FROM plugin_capabilities c
		JOIN plugin_installations i ON i.id = c.plugin_installation_id
		WHERE c.capability_type = $1 AND i.kind <> $2
		ORDER BY c.plugin_installation_id ASC, c.capability_id ASC`, capabilityType, KindBuiltin)
	if err != nil {
		return nil, fmt.Errorf("listing plugin capabilities of type %s: %w", capabilityType, err)
	}
	defer rows.Close()
	return scanCapabilities(rows)
}

func (s *InstallationStore) SaveArchive(
	ctx context.Context,
	installationID int,
	manifestJSON []byte,
	checksum string,
	archiveBytes []byte,
) error {
	return saveArchive(ctx, s.pool, installationID, manifestJSON, checksum, archiveBytes)
}

func saveArchive(ctx context.Context, db installationDB, installationID int, manifestJSON []byte, checksum string, archiveBytes []byte) error {
	if len(manifestJSON) == 0 {
		return fmt.Errorf("saving plugin archive: manifest JSON is required")
	}
	if checksum == "" {
		return fmt.Errorf("saving plugin archive: checksum is required")
	}
	if len(archiveBytes) == 0 {
		return fmt.Errorf("saving plugin archive: archive bytes are required")
	}
	query := `INSERT INTO plugin_archives (plugin_installation_id, manifest_json, checksum, archive_bytes)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (plugin_installation_id) DO UPDATE SET
			manifest_json = EXCLUDED.manifest_json,
			checksum = EXCLUDED.checksum,
			archive_bytes = EXCLUDED.archive_bytes,
			updated_at = NOW()`
	tag, err := db.Exec(ctx, query, installationID, manifestJSON, checksum, archiveBytes)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return ErrInstallationNotFound
		}
		return fmt.Errorf("saving plugin archive: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrInstallationNotFound
	}
	return nil
}

func (s *InstallationStore) GetArchive(ctx context.Context, installationID int) (*InstallationArchive, error) {
	query := `SELECT ` + archiveColumns + ` FROM plugin_archives WHERE plugin_installation_id = $1`
	return scanArchive(s.pool.QueryRow(ctx, query, installationID))
}

// archiveForRelease pairs the archive with the installation snapshot even
// when a concurrent replacement uses the same manifest version.
func (s *InstallationStore) archiveForRelease(ctx context.Context, installation *Installation) (*InstallationArchive, error) {
	query := `SELECT ` + archiveColumns + ` FROM plugin_archives WHERE plugin_installation_id = $1
		AND EXISTS (SELECT 1 FROM plugin_installations WHERE id = $1 AND version = $2 AND install_path = $3)`
	archive, err := scanArchive(s.pool.QueryRow(ctx, query, installation.ID, installation.Version, installation.InstallPath))
	if errors.Is(err, ErrArchiveNotFound) {
		current, readErr := s.GetByID(ctx, installation.ID)
		if errors.Is(readErr, ErrInstallationNotFound) || readErr == nil &&
			(current.Version != installation.Version || current.InstallPath != installation.InstallPath) {
			return nil, ErrInstallationChanged
		}
	}
	return archive, err
}

// repairArchive persists a reconstructed legacy zip only while its original
// archive still exists. It may race a replacement or an uninstall.
func (s *InstallationStore) repairArchive(ctx context.Context, original *InstallationArchive, archive []byte) error {
	_, err := s.pool.Exec(ctx, `UPDATE plugin_archives SET archive_bytes = $2, updated_at = NOW()
		WHERE plugin_installation_id = $1 AND updated_at = $3 AND archive_bytes = $4`,
		original.InstallationID, archive, original.UpdatedAt, original.Bytes)
	return err
}

func (s *InstallationStore) Delete(ctx context.Context, id int) error {
	return s.DeleteThen(ctx, id, nil)
}

// DeleteThen deletes installation id like Delete, and runs afterCommit once
// the delete has committed and before the plugin's files are removed: the
// caller stops the plugin there, so a refused delete never stopped it and its
// files go only once it no longer runs.
//
// A store on a caller's transaction (WithTx) cannot take a callback: its
// delete only releases a savepoint, and the caller's transaction can still
// roll it back.
func (s *InstallationStore) DeleteThen(ctx context.Context, id int, afterCommit func()) error {
	if _, inTx := s.pool.(pgx.Tx); inTx && afterCommit != nil {
		return errDeleteThenInTx
	}
	installation, err := s.deleteWithIdentityRetry(ctx, id)
	if err != nil {
		return err
	}
	if afterCommit != nil {
		afterCommit()
	}

	if _, inTx := s.pool.(pgx.Tx); !inTx {
		if err := s.archiveCache.retire(installation, nil); err != nil {
			slog.WarnContext(ctx, "remove uninstalled plugin files", "component", "plugins", "installation_id", id, "error", err)
		}
	}

	return nil
}

// errDeleteThenInTx refuses DeleteThen with a callback on a store that runs
// in a caller's transaction, where nothing commits yet.
var errDeleteThenInTx = errors.New("plugins: DeleteThen with an after-commit callback needs a pool-backed store")

// ErrInstallationBusy answers an uninstall that found the plugin's sign-in
// identities held by another change on every bounded attempt, or its group
// rules turned on after the caller released them: nothing was changed, and
// repeating it in a moment succeeds.
var ErrInstallationBusy = errors.New("the plugin's sign-in identities are being changed; try again")

// sqlStateLockNotAvailable is Postgres's lock_not_available, what NOWAIT
// answers when a row is already locked.
const sqlStateLockNotAvailable = "55P03"

// errIdentitiesHeld is one attempt finding an identity row already locked.
var errIdentitiesHeld = errors.New("plugin identities are locked")

// Uninstall attempts and the pause between them. The pauses add about 150 ms
// in all. Each attempt still waits, with no timeout of its own, for the
// plugin-bindings lock, then the installation row, then the server-settings
// lock; the call ends when those are free or when ctx is canceled (for an
// admin request, when the client or a proxy in front of it disconnects).
const (
	deleteIdentityAttempts = 3
	deleteIdentityBackoff  = 50 * time.Millisecond
)

// deleteWithIdentityRetry runs the delete transaction, retrying a bounded
// number of times when the installation's identities are held. The delete
// holds the server-settings lock (signInGuard) and its cascade removes the
// installation's plugin_auth_identities rows; an unlink and an account delete
// lock an identity first and then wait for the settings lock. To add no lock
// cycle with them the delete never waits for an identity while it holds the
// settings lock: it takes them with NOWAIT, in id order, before the DELETE,
// and rolls the whole transaction back (releasing the settings lock) if one
// is held.
func (s *InstallationStore) deleteWithIdentityRetry(ctx context.Context, id int) (*Installation, error) {
	for attempt := 1; ; attempt++ {
		installation, err := s.deleteOnce(ctx, id)
		if !errors.Is(err, errIdentitiesHeld) {
			return installation, err
		}
		if attempt == deleteIdentityAttempts {
			return nil, ErrInstallationBusy
		}
		timer := time.NewTimer(time.Duration(attempt) * deleteIdentityBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *InstallationStore) deleteOnce(ctx context.Context, id int) (*Installation, error) {
	var installation *Installation
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockAuthBindings(ctx, tx); err != nil {
			return err
		}
		if err := lockPluginInstallation(ctx, tx, id); err != nil {
			return err
		}
		var err error
		installation, err = s.WithTx(tx).GetByID(ctx, id)
		if err != nil {
			return err
		}
		if installation.IsBuiltin() {
			return ErrBuiltinInstallationImmutable
		}
		ownership, err := LoadProvisionOwnership(ctx, tx, id)
		if err != nil {
			return err
		}
		if ownership.Managed {
			return &ManagedByEnvironmentError{Field: managedInstallationField}
		}
		// The caller released the provider's group rules first. A save
		// that turned them on since would leave its accounts in their tiers
		// once the cascade drops the mapping and identities. The save reads
		// the installation row FOR SHARE, so the lock above orders it
		// before or after this read.
		var rulesInUse bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM plugin_auth_group_mappings
			WHERE plugin_installation_id = $1 AND state IN ('on', 'releasing'))`, id).Scan(&rulesInUse); err != nil {
			return fmt.Errorf("reading the plugin's group rules: %w", err)
		}
		if rulesInUse {
			return ErrInstallationBusy
		}
		guard, err := beginSignInGuard(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT id FROM plugin_auth_identities WHERE plugin_installation_id = $1
			ORDER BY id FOR UPDATE NOWAIT`, id); err != nil {
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == sqlStateLockNotAvailable {
				return errIdentitiesHeld
			}
			return fmt.Errorf("locking plugin identities: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM plugin_installations WHERE id = $1`, id); err != nil {
			return fmt.Errorf("deleting plugin installation: %w", err)
		}
		return guard.finish(ctx, tx)
	})
	return installation, err
}

func (s *InstallationStore) replaceCapabilities(
	ctx context.Context,
	tx pgx.Tx,
	installationID int,
	capabilities []Capability,
) error {
	if _, err := tx.Exec(ctx, "DELETE FROM plugin_capabilities WHERE plugin_installation_id = $1", installationID); err != nil {
		return fmt.Errorf("deleting plugin capabilities: %w", err)
	}

	for _, capability := range capabilities {
		metadata := capability.Metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		metadataJSON, err := json.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("marshaling plugin capability metadata: %w", err)
		}
		_, err = tx.Exec(
			ctx,
			`INSERT INTO plugin_capabilities
				(plugin_installation_id, capability_type, capability_id, metadata)
			VALUES ($1, $2, $3, $4)`,
			installationID,
			capability.Type,
			capability.ID,
			metadataJSON,
		)
		if err != nil {
			return fmt.Errorf("inserting plugin capability: %w", err)
		}
	}
	return nil
}

func nilIfZero(value int) *int {
	if value == 0 {
		return nil
	}
	return &value
}
