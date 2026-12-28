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
	// Labels names the newest labelled codes, at most maxNamedSignupCodes.
	// Never the codes themselves: whoever has a code can sign up, so a label
	// that contains its own code is left out too.
	Labels []string
	// Total counts every code that uses the group, labelled or not. It is zero
	// when only the foreign key saw them.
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
	var used GroupUsedBySignupCodesError
	if err := tx.QueryRow(ctx, `SELECT count(*)::int,
			COALESCE((array_agg(btrim(label) ORDER BY id DESC)
				FILTER (WHERE btrim(label) <> '' AND strpos(upper(label), upper(code)) = 0))[1:$2::int], '{}')
		FROM invite_codes WHERE access_group_id = $1`, id, maxNamedSignupCodes).Scan(&used.Total, &used.Labels); err != nil {
		return fmt.Errorf("checking signup codes: %w", err)
	}
	if used.Total == 0 {
		return nil
	}
	return &used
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
