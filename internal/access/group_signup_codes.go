package access

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// GroupUsedBySignupCodesError reports a delete of an access group that signup
// codes assign.
type GroupUsedBySignupCodesError struct {
	// Codes names the newest codes by label, or by code when unlabelled, at
	// most maxNamedSignupCodes. It is empty when only the foreign key saw
	// them.
	Codes []string
	// Total counts every code that uses the group.
	Total int
}

const maxNamedSignupCodes = 5

func (e *GroupUsedBySignupCodesError) Error() string {
	return "access group is used by signup codes"
}

// refuseSignupCodeGroup refuses deleting group id while any signup code
// assigns it. Disabled and used-up codes count: they can be enabled or topped
// up again. It takes no lock on the codes; the foreign key refuses a code
// saved meanwhile (signupCodeGroupError).
func refuseSignupCodeGroup(ctx context.Context, tx pgx.Tx, id int64) error {
	rows, err := tx.Query(ctx, `SELECT COALESCE(NULLIF(btrim(label), ''), code), count(*) OVER ()::int
		FROM invite_codes WHERE access_group_id = $1 ORDER BY id DESC LIMIT $2`, id, maxNamedSignupCodes)
	if err != nil {
		return fmt.Errorf("checking signup codes: %w", err)
	}
	type namedCode struct {
		Name  string
		Total int
	}
	codes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[namedCode])
	if err != nil {
		return fmt.Errorf("checking signup codes: %w", err)
	}
	if len(codes) == 0 {
		return nil
	}
	used := &GroupUsedBySignupCodesError{Total: codes[0].Total}
	for _, c := range codes {
		used.Codes = append(used.Codes, c.Name)
	}
	return used
}

// signupCodeGroupError maps the invite_codes foreign key refusing a group
// delete to GroupUsedBySignupCodesError and returns any other error as it is.
// PostgreSQL 18 reports ON DELETE RESTRICT as 23001, earlier versions as 23503.
func signupCodeGroupError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && (pgErr.Code == "23001" || pgErr.Code == "23503") &&
		pgErr.ConstraintName == "invite_codes_access_group_id_fkey" {
		return &GroupUsedBySignupCodesError{}
	}
	return err
}
