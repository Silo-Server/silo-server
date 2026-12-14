package historyimport

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrMappingTargetBusy      = errors.New("history import destination is busy")
	ErrStaleRevision          = errors.New("history import editor revision changed")
	ErrInvalidInput           = errors.New("invalid history import input")
	ErrSourceInUse            = errors.New("history import source is still referenced")
	ErrCredentialScopeChanged = errors.New("replace or clear the saved credential when changing the source URL or system ID")
)

// Canonical source editors exclude timestamps and the secret. Token rotations
// still advance the revision so an old edit cannot silently undo credential work.
const sourceEditorColumns = `id,name,source_type,base_url,COALESCE(system_id,''),enabled,sort_order,
 (admin_token IS NOT NULL),created_at,updated_at,revision`

// The mapping revision tracks the target IDs independently of display names.
const mappingEditorColumns = `id,source_id,external_user_id,external_user_name,silo_user_id,silo_profile_id,
 last_imported_at,created_at,updated_at,revision`

func checkEditorRevision(actual, expected int64) error {
	if expected != -1 && actual != expected {
		return ErrStaleRevision
	}
	return nil
}
func validateServerURL(field, rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(rawURL, "#") {
		return fmt.Errorf("%w: %s must be an HTTP or HTTPS URL without credentials, a query, or a fragment", ErrInvalidInput, field)
	}
	return nil
}

func validateSource(source Source) error {
	if strings.TrimSpace(source.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalidInput)
	}
	if err := validateServerURL("base_url", source.BaseURL); err != nil {
		return err
	}
	switch source.SourceType {
	case SourceTypeEmby, SourceTypeJellyfin, SourceTypePlex:
		return nil
	default:
		return fmt.Errorf("%w: unsupported source_type", ErrInvalidInput)
	}
}

func (r *Repository) UpdateSourceConditional(ctx context.Context, id int, input UpdateSourceInput, expected int64) (*Source, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := scanSource(tx.QueryRow(ctx, "SELECT "+sourceEditorColumns+" FROM history_import_sources WHERE id=$1 FOR UPDATE", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSourceNotFound
	}
	if err != nil {
		return nil, err
	}
	if err = checkEditorRevision(current.Revision, expected); err != nil {
		return nil, err
	}
	next := *current
	if input.Name != nil {
		next.Name = strings.TrimSpace(*input.Name)
	}
	if input.BaseURL != nil {
		next.BaseURL = strings.TrimSpace(*input.BaseURL)
	}
	if input.SystemID != nil {
		next.SystemID = strings.TrimSpace(*input.SystemID)
	}
	if input.Enabled != nil {
		next.Enabled = *input.Enabled
	}
	if input.SortOrder != nil {
		next.SortOrder = *input.SortOrder
	}
	if err = validateSource(next); err != nil {
		return nil, err
	}
	if current.HasAdminToken && (current.BaseURL != next.BaseURL || current.SystemID != next.SystemID) && input.AdminToken == nil {
		return nil, ErrCredentialScopeChanged
	}
	var encrypted any
	if input.AdminToken != nil && strings.TrimSpace(*input.AdminToken) != "" {
		encrypted, err = r.encryptSourceAdminToken(id, strings.TrimSpace(*input.AdminToken))
		if err != nil {
			return nil, fmt.Errorf("encrypt source credential: %w", err)
		}
	}
	out, err := scanSource(tx.QueryRow(ctx, `UPDATE history_import_sources SET name=$2,base_url=$3,system_id=NULLIF($4,''),enabled=$5,sort_order=$6,
 admin_token=CASE WHEN $7 THEN $8::text ELSE admin_token END,updated_at=now() WHERE id=$1 RETURNING `+sourceEditorColumns, id, next.Name, next.BaseURL, next.SystemID, next.Enabled, next.SortOrder, input.AdminToken != nil, encrypted))
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}
func (r *Repository) SetSourceAdminTokenConditional(ctx context.Context, id int, token string, expected int64) (*Source, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%w: token is required", ErrInvalidInput)
	}
	return r.UpdateSourceConditional(ctx, id, UpdateSourceInput{AdminToken: &token}, expected)
}
func (r *Repository) ClearSourceAdminTokenConditional(ctx context.Context, id int, expected int64) (*Source, error) {
	return r.UpdateSourceConditional(ctx, id, UpdateSourceInput{AdminToken: new("")}, expected)
}
func (r *Repository) DeleteSourceConditional(ctx context.Context, id int, expected int64) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var revision int64
	err = tx.QueryRow(ctx, `SELECT revision FROM history_import_sources WHERE id=$1 FOR UPDATE`, id).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceNotFound
	}
	if err != nil {
		return err
	}
	if err = checkEditorRevision(revision, expected); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM history_import_sources WHERE id=$1`, id); err != nil {
		if pgerr, ok := errors.AsType[*pgconn.PgError](err); ok && (pgerr.Code == "23503" || pgerr.Code == "23001") {
			return ErrSourceInUse
		}
		return err
	}
	return tx.Commit(ctx)
}

// Deleting an account or profile locks the parent before cascading to
// mappings. Never wait on either parent while holding a mapping lock.
func lockMappingTarget(ctx context.Context, tx pgx.Tx, userID int, profileID string, mappingLocked bool) error {
	query := `SELECT u.id FROM users u JOIN user_profiles p ON p.user_id=u.id WHERE u.id=$1 AND p.id=$2 FOR KEY SHARE OF u,p`
	if mappingLocked {
		query += " NOWAIT"
	}
	var id int
	return mappingTargetLockError(tx.QueryRow(ctx, query, userID, profileID).Scan(&id))
}

func mappingTargetLockError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrProfileNotFound
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return ErrMappingTargetBusy
	}
	return err
}

// Read the labels after locking the mapping. A rename does not change its
// revision, so hold both labels through the write as well.
func checkMappingGuard(ctx context.Context, tx pgx.Tx, m *UserMapping, guard MappingGuard) error {
	if guard == nil {
		return ErrStaleRevision
	}
	if err := lockMappingLabels(ctx, tx, m); err != nil {
		return err
	}
	return guard(m)
}

func lockMappingLabels(ctx context.Context, tx pgx.Tx, m *UserMapping) error {
	err := tx.QueryRow(ctx, `SELECT COALESCE(u.username,''),p.name FROM users u
		JOIN user_profiles p ON p.user_id=u.id WHERE u.id=$1 AND p.id=$2
		FOR SHARE OF u,p NOWAIT`, m.SiloUserID, m.SiloProfileID).Scan(&m.SiloUsername, &m.SiloProfileName)
	return mappingTargetLockError(err)
}

func lockMappingSource(ctx context.Context, tx pgx.Tx, id int) error {
	var source int
	err := tx.QueryRow(ctx, `SELECT id FROM history_import_sources WHERE id=$1 FOR KEY SHARE`, id).Scan(&source)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceNotFound
	}
	return err
}
func mappingWriteError(err error) error {
	if pgerr, ok := errors.AsType[*pgconn.PgError](err); ok {
		if pgerr.Code == "23505" {
			return ErrMappingDuplicate
		}
		if pgerr.Code == "23503" {
			if strings.Contains(pgerr.ConstraintName, "source") {
				return ErrSourceNotFound
			}
			return ErrProfileNotFound
		}
	}
	return err
}

// Return the destination of this write even if another admin immediately edits it.
const writtenMappingQuery = mappingDisplayColumns + " FROM written m" + mappingDisplayJoins

func (r *Repository) createMappingChecked(ctx context.Context, in CreateMappingInput) (*UserMapping, error) {
	if strings.TrimSpace(in.ExternalUserID) == "" {
		return nil, fmt.Errorf("%w: external_user_id is required", ErrInvalidInput)
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = lockMappingSource(ctx, tx, in.SourceID); err != nil {
		return nil, err
	}
	if err = lockMappingTarget(ctx, tx, in.SiloUserID, in.SiloProfileID, false); err != nil {
		return nil, err
	}
	out, err := scanDisplayMapping(tx.QueryRow(ctx, `
		WITH written AS (
			INSERT INTO history_import_user_mappings(source_id, external_user_id, external_user_name, silo_user_id, silo_profile_id)
			VALUES ($1, $2, $3, $4, $5) RETURNING `+mappingEditorColumns+`
		)`+writtenMappingQuery, in.SourceID, in.ExternalUserID, in.ExternalUserName, in.SiloUserID, in.SiloProfileID))
	if err != nil {
		return nil, mappingWriteError(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// Lock source before mapping, matching queued-run dispatch. Source ID is immutable
// through mapping editors; recheck it after locking to fail closed on other writers.
func (r *Repository) lockMappingEditor(ctx context.Context, tx pgx.Tx, id int) (*UserMapping, error) {
	var sourceID int
	err := tx.QueryRow(ctx, `SELECT source_id FROM history_import_user_mappings WHERE id=$1`, id).Scan(&sourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMappingNotFound
	}
	if err != nil {
		return nil, err
	}
	if err = lockMappingSource(ctx, tx, sourceID); err != nil {
		return nil, err
	}
	current, err := scanMapping(tx.QueryRow(ctx, "SELECT "+mappingEditorColumns+" FROM history_import_user_mappings WHERE id=$1 FOR UPDATE", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMappingNotFound
	}
	if err != nil {
		return nil, err
	}
	if current.SourceID != sourceID {
		return nil, ErrStaleRevision
	}
	return current, nil
}
func (r *Repository) UpdateMappingConditional(ctx context.Context, id int, in UpdateMappingInput, guard MappingGuard) (*UserMapping, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := r.lockMappingEditor(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err = checkMappingGuard(ctx, tx, current, guard); err != nil {
		return nil, err
	}
	if in.SiloUserID != nil {
		current.SiloUserID = *in.SiloUserID
	}
	if in.SiloProfileID != nil {
		current.SiloProfileID = *in.SiloProfileID
	}
	// The mapping tag covers the old destination. Hold the replacement name
	// through commit too, so a concurrent rename cannot change the choice.
	if in.ExpectedProfileName != nil {
		err = lockMappingLabels(ctx, tx, current)
		if errors.Is(err, ErrProfileNotFound) || (err == nil && current.SiloProfileName != *in.ExpectedProfileName) {
			return nil, ErrStaleRevision
		}
	} else {
		err = lockMappingTarget(ctx, tx, current.SiloUserID, current.SiloProfileID, true)
	}
	if err != nil {
		return nil, err
	}
	out, err := scanDisplayMapping(tx.QueryRow(ctx, `
		WITH written AS (
			UPDATE history_import_user_mappings SET silo_user_id=$2, silo_profile_id=$3, updated_at=now()
			WHERE id=$1 RETURNING `+mappingEditorColumns+`
		)`+writtenMappingQuery, id, current.SiloUserID, current.SiloProfileID))
	if err != nil {
		return nil, mappingWriteError(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}
func (r *Repository) DeleteMappingConditional(ctx context.Context, id int, guard MappingGuard) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := r.lockMappingEditor(ctx, tx, id)
	if err != nil {
		return err
	}
	if err = checkMappingGuard(ctx, tx, current, guard); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM history_import_user_mappings WHERE id=$1`, id); err != nil {
		return mappingWriteError(err)
	}
	return tx.Commit(ctx)
}

func (s *Service) GetAdminSource(ctx context.Context, id int) (*Source, error) {
	return s.repo.GetSourceByID(ctx, id)
}
func (s *Service) UpdateSourceConditional(ctx context.Context, id int, in UpdateSourceInput, expected int64) (*Source, error) {
	return s.repo.UpdateSourceConditional(ctx, id, in, expected)
}
func (s *Service) DeleteSourceConditional(ctx context.Context, id int, expected int64) error {
	return s.repo.DeleteSourceConditional(ctx, id, expected)
}
func (s *Service) SetSourceAdminTokenConditional(ctx context.Context, id int, token string, expected int64) (*Source, error) {
	return s.repo.SetSourceAdminTokenConditional(ctx, id, token, expected)
}
func (s *Service) ClearSourceAdminTokenConditional(ctx context.Context, id int, expected int64) (*Source, error) {
	return s.repo.ClearSourceAdminTokenConditional(ctx, id, expected)
}
func (s *Service) UpdateMappingConditional(ctx context.Context, id int, in UpdateMappingInput, guard MappingGuard) (*UserMapping, error) {
	return s.repo.UpdateMappingConditional(ctx, id, in, guard)
}
func (s *Service) DeleteMappingConditional(ctx context.Context, id int, guard MappingGuard) error {
	return s.repo.DeleteMappingConditional(ctx, id, guard)
}
