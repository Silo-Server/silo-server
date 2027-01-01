package portal

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// Accounts reads people from PostgreSQL. It implements People.
type Accounts struct{ pool *pgxpool.Pool }

// NewAccounts builds the reader.
func NewAccounts(pool *pgxpool.Pool) *Accounts { return &Accounts{pool: pool} }

// Identity implements People.
func (a *Accounts) Identity(ctx context.Context, person requestsystem.Person) (*pluginv1.RequestViewer, error) {
	out := &pluginv1.RequestViewer{}
	var group *int64
	err := a.pool.QueryRow(ctx, `
		SELECT CASE WHEN p.is_primary OR p.name = '' THEN u.username ELSE p.name END, COALESCE(u.email, ''), p.is_primary,
			-- Admins belong to no group, whatever an old row says.
			CASE WHEN u.role <> 'admin' THEN u.access_group_id END
		FROM users u JOIN user_profiles p ON p.user_id = u.id
		WHERE u.id = $1 AND p.id = $2`, person.AccountID, person.ProfileID).
		Scan(&out.DisplayName, &out.Email, &out.PrimaryProfile, &group)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, requestsystem.ErrPersonNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading who is requesting: %w", err)
	}
	if group != nil {
		out.GroupIds = []string{strconv.FormatInt(*group, 10)}
	}
	return out, nil
}

// Names implements People. A profile other than the household's primary one is
// named with its account, since profile names repeat.
func (a *Accounts) Names(ctx context.Context, people []requestsystem.Person) (map[requestsystem.Person]string, error) {
	if len(people) == 0 {
		return nil, nil
	}
	accounts, profiles := make([]int, len(people)), make([]string, len(people))
	for i, person := range people {
		accounts[i], profiles[i] = person.AccountID, person.ProfileID
	}
	rows, err := a.pool.Query(ctx, `
		SELECT u.id, p.id, CASE WHEN p.is_primary OR p.name = '' THEN u.username ELSE p.name || ' (' || u.username || ')' END
		FROM (SELECT DISTINCT * FROM unnest($1::int[], $2::text[])) AS w(user_id, id)
		JOIN users u ON u.id = w.user_id
		JOIN user_profiles p ON p.user_id = w.user_id AND p.id = w.id`, accounts, profiles)
	if err != nil {
		return nil, fmt.Errorf("reading who requested: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		AccountID int
		ProfileID string
		Name      string
	}])
	if err != nil {
		return nil, fmt.Errorf("reading who requested: %w", err)
	}
	out := make(map[requestsystem.Person]string, len(found))
	for _, row := range found {
		out[requestsystem.Person{AccountID: row.AccountID, ProfileID: row.ProfileID}] = row.Name
	}
	return out, nil
}
