package backup

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// Two-step sign-in (docs/architecture/backups.md, "Two-step sign-in"). An
// account that exists on the live server keeps the live server's state whole;
// any other account gets the backup's. Sign-in challenges and wrong-answer
// counts are left out of the backup (secretTables).

const (
	tableSecondFactorAccounts = "auth_second_factor_accounts"
	tableSecondFactors        = "auth_second_factors"
	tableRecoveryCodes        = "auth_recovery_codes"
)

// secondFactorTables hold two-step sign-in. where selects, over alias t, the
// rows a restore keeps: an app still waiting for its first code can only be
// confirmed by the login session that began it, which no restore keeps.
var secondFactorTables = []struct{ name, where string }{
	{tableSecondFactorAccounts, everyRow},
	{tableSecondFactors, `t.confirmed_at IS NOT NULL`},
	{tableRecoveryCodes, everyRow},
}

// SettledSecondFactors is what a restore did with two-step sign-in.
type SettledSecondFactors struct {
	// Live and Restored count the accounts that use it as the live server,
	// and as the backup, has it.
	Live, Restored int
	// Off names the accounts that use it in the backup and not on the live
	// server, which keeps it off.
	Off []string
	// Unreadable names the accounts restored with it on and without an
	// authenticator app: this server's key does not open the backup's, or
	// the backup has none. They need an unused recovery code or a reset.
	Unreadable []string
}

// liveSecondFactors is the live server's two-step sign-in: its accounts, and
// the rows of each secondFactorTables entry as JSON.
type liveSecondFactors struct {
	accounts liveAccounts
	rows     []string
}

// readLiveSecondFactors reads liveURL's state in one snapshot. A server
// without the tables, or without accounts, decides for no account.
func readLiveSecondFactors(ctx context.Context, liveURL string) (liveSecondFactors, error) {
	var live liveSecondFactors
	conn, err := pgx.Connect(ctx, liveURL)
	if err != nil {
		return live, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	err = pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		present, err := tableExists(ctx, tx, tableSecondFactorAccounts)
		if err != nil || !present {
			return err
		}
		if live.accounts, err = readLiveAccounts(ctx, tx); err != nil {
			return err
		}
		for _, t := range secondFactorTables {
			var rows string
			if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT coalesce(json_agg(t), '[]')::text FROM %s t WHERE %s`, t.name, t.where)).Scan(&rows); err != nil {
				return fmt.Errorf("%s: %w", t.name, err)
			}
			live.rows = append(live.rows, rows)
		}
		return nil
	})
	return live, err
}

// CarrySecondFactors settles two-step sign-in in the restored database
// dbURL. Unlike the credential carry it reads the live server (liveURL, ""
// for a separate restore) whichever deployment the backup names, and matches
// accounts by id and creation time alone (sameAccounts): a changed role, or a
// backup that cannot be verified, must not open an account on its password.
func (l PGLoader) CarrySecondFactors(ctx context.Context, dbURL, liveURL string, cipher *secret.Cipher) (SettledSecondFactors, error) {
	var out SettledSecondFactors
	var live liveSecondFactors
	if liveURL != "" {
		var err error
		if live, err = readLiveSecondFactors(ctx, liveURL); err != nil {
			return out, fmt.Errorf("reading the live server's two-step sign-in: %w", err)
		}
	}
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return out, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if err := sameAccounts(ctx, tx, live.accounts); err != nil {
			return err
		}
		present, err := prepareSecondFactorTables(ctx, tx, live)
		if err != nil || !present {
			return err
		}
		if err := carryLiveSecondFactors(ctx, tx, live, &out); err != nil {
			return err
		}
		return checkRestoredSecondFactors(ctx, tx, cipher, &out)
	})
	return out, err
}

// prepareSecondFactorTables reports whether the restored database has the
// tables. A backup from before them gets them here when an account it brings
// back uses two-step sign-in on the live server: without them that account
// would come back on its password alone. The migration, which runs when Silo
// starts, creates only what is missing.
func prepareSecondFactorTables(ctx context.Context, tx pgx.Tx, live liveSecondFactors) (bool, error) {
	present, err := tableExists(ctx, tx, tableSecondFactorAccounts)
	if err != nil || present || len(live.rows) == 0 {
		return present, err
	}
	var needed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM json_to_recordset($1::json) AS r(user_id bigint, enrolled boolean)
		WHERE r.enrolled AND `+sameAccount(columnUserID)+`)`, live.rows[0]).Scan(&needed); err != nil || !needed {
		return false, err
	}
	_, err = tx.Exec(ctx, secondFactorSchema)
	return err == nil, err
}

// secondFactorSchema creates the tables a restore carries. Keep it in sync
// with the add_second_factor_sign_in migration, which creates each only if it
// is missing (TestRestoreKeepsTwoStepOnOlderBackupDB compares them).
const secondFactorSchema = `
	CREATE TABLE public.auth_second_factor_accounts (
		user_id bigint PRIMARY KEY REFERENCES public.users(id) ON DELETE CASCADE,
		enrolled boolean NOT NULL DEFAULT false,
		generation bigint NOT NULL DEFAULT 1,
		recovery_codes_created_at timestamptz,
		updated_at timestamptz NOT NULL DEFAULT now()
	);
	CREATE TABLE public.auth_second_factors (
		id uuid PRIMARY KEY,
		user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
		kind text NOT NULL CONSTRAINT auth_second_factors_kind_check CHECK (kind IN ('totp')),
		totp_secret text,
		totp_last_step bigint NOT NULL DEFAULT 0,
		created_at timestamptz NOT NULL DEFAULT now(),
		confirmed_at timestamptz,
		last_used_at timestamptz,
		pending_session_id text,
		pending_generation bigint,
		pending_password_mark bytea,
		pending_expires_at timestamptz,
		CONSTRAINT auth_second_factors_totp_secret_check CHECK (kind <> 'totp' OR (totp_secret IS NOT NULL AND totp_secret LIKE 'enc:%')),
		CONSTRAINT auth_second_factors_pending_check CHECK (confirmed_at IS NOT NULL OR
			(pending_session_id IS NOT NULL AND pending_generation IS NOT NULL
				AND pending_password_mark IS NOT NULL AND pending_expires_at IS NOT NULL))
	);
	CREATE TABLE public.auth_recovery_codes (
		id uuid PRIMARY KEY,
		user_id bigint NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
		code_hash bytea NOT NULL,
		created_at timestamptz NOT NULL DEFAULT now(),
		used_at timestamptz,
		CONSTRAINT auth_recovery_codes_user_hash_key UNIQUE (user_id, code_hash)
	);`

// describeSecondFactorAccount names an account in the restore's output, over
// the users row u.
const describeSecondFactorAccount = `format('%s (account %s)', coalesce(u.username::text, u.email::text, ''), u.id)`

// carryLiveSecondFactors replaces the backup's rows of every account in
// same_accounts with the live server's, or with none where it has none.
func carryLiveSecondFactors(ctx context.Context, tx pgx.Tx, live liveSecondFactors, out *SettledSecondFactors) error {
	if len(live.rows) > 0 {
		var err error
		if out.Off, err = collectStrings(ctx, tx, `SELECT `+describeSecondFactorAccount+`
			FROM auth_second_factor_accounts a JOIN users u ON u.id = a.user_id JOIN same_accounts s ON s.id = a.user_id
			WHERE a.enrolled AND NOT EXISTS (SELECT 1 FROM json_to_recordset($1::json) AS r(user_id bigint, enrolled boolean)
				WHERE r.user_id = a.user_id AND r.enrolled) ORDER BY u.id`, live.rows[0]); err != nil {
			return err
		}
	}
	for i, t := range secondFactorTables {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s t WHERE NOT (%s) OR user_id IN (SELECT id FROM same_accounts)`, t.name, t.where)); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		if len(live.rows) == 0 {
			continue
		}
		columns, err := tableColumns(ctx, tx, t.name)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %[1]s (%[2]s) SELECT %[3]s FROM json_populate_recordset(NULL::%[1]s, $1::json) r WHERE %[4]s`,
			t.name, strings.Join(columns, ", "), prefixed("r.", columns), sameAccount(columnUserID)), live.rows[i]); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
	}
	return tx.QueryRow(ctx, `SELECT count(*) FROM auth_second_factor_accounts WHERE enrolled AND user_id IN (SELECT id FROM same_accounts)`).Scan(&out.Live)
}

// checkRestoredSecondFactors goes over the accounts that keep the backup's
// state. One whose authenticator app cipher cannot open loses the app, so no
// code is asked for that could never be checked. It stays enrolled and keeps
// its recovery codes, used ones as used, so its password alone opens nothing.
func checkRestoredSecondFactors(ctx context.Context, tx pgx.Tx, cipher *secret.Cipher, out *SettledSecondFactors) error {
	rows, err := tx.Query(ctx, `SELECT u.id, `+describeSecondFactorAccount+`, f.id, coalesce(f.totp_secret, '')
		FROM auth_second_factor_accounts a JOIN users u ON u.id = a.user_id
		LEFT JOIN auth_second_factors f ON f.user_id = a.user_id AND f.kind = 'totp' AND f.confirmed_at IS NOT NULL
		WHERE a.enrolled AND a.user_id NOT IN (SELECT id FROM same_accounts) ORDER BY u.id`)
	if err != nil {
		return err
	}
	type restored struct {
		UserID int64
		Name   string
		App    *uuid.UUID
		Secret string
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[restored])
	if err != nil {
		return err
	}
	var unreadable []int64
	for _, a := range accounts {
		if a.App != nil && auth.SecondFactorSecretReadable(cipher, *a.App, a.Secret) {
			out.Restored++
			continue
		}
		unreadable, out.Unreadable = append(unreadable, a.UserID), append(out.Unreadable, a.Name)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM auth_second_factors WHERE user_id = ANY($1)`, unreadable); err != nil {
		return fmt.Errorf("%s: %w", tableSecondFactors, err)
	}
	return nil
}

// carrySecondFactors runs CarrySecondFactors and prints what it did. A
// failure stops the restore: going on could leave an account open on its
// password alone.
func carrySecondFactors(ctx context.Context, loader DatabaseLoader, dbURL, liveURL string, cipher *secret.Cipher, out io.Writer) error {
	done, err := loader.CarrySecondFactors(ctx, dbURL, liveURL, cipher)
	if err != nil {
		return fmt.Errorf("restoring two-step sign-in: %w", err)
	}
	if done.Live+done.Restored > 0 {
		_, _ = fmt.Fprintf(out, "Two-step sign-in: kept as this server has it for %s, and as the backup has it for %s.\n",
			counted(done.Live, "account", "accounts"), counted(done.Restored, "account", "accounts"))
	}
	if len(done.Off) > 0 {
		_, _ = fmt.Fprintf(out, "Two-step sign-in stays off, as on this server, for %s that used it in the backup: %s.\n",
			counted(len(done.Off), "account", "accounts"), strings.Join(done.Off, ", "))
	}
	if len(done.Unreadable) > 0 {
		_, _ = fmt.Fprintf(out, "%s two-step sign-in, but the backup has no authenticator app for them that this SECRET_KEY can read. "+
			"They can sign in with their password and a recovery code they have not used, and then set up a new app. "+
			"Without such a code, an administrator has to reset their two-step sign-in, or you run `%s -user <name or email>`: %s.\n",
			counted(len(done.Unreadable), "account uses", "accounts use"), auth.SecondFactorResetCommand, strings.Join(done.Unreadable, ", "))
	}
	return nil
}

// ---- Restore set ----

// SecondFactorEntry is the two-step sign-in of an account that uses it.
type SecondFactorEntry struct {
	// App is the authenticator app, null when the server had lost it.
	App                    *AuthenticatorEntry `json:"app"`
	RecoveryCodes          []RecoveryCodeEntry `json:"recovery_codes"`
	RecoveryCodesCreatedAt *time.Time          `json:"recovery_codes_created_at"`
}

// AuthenticatorEntry is an authenticator app, its secret as stored:
// encrypted for the factor row ID names.
type AuthenticatorEntry struct {
	ID          string     `json:"id"`
	Secret      string     `json:"secret"`
	LastStep    int64      `json:"last_step"`
	CreatedAt   time.Time  `json:"created_at"`
	ConfirmedAt time.Time  `json:"confirmed_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
}

// RecoveryCodeEntry is a recovery code's hash.
type RecoveryCodeEntry struct {
	Hash      []byte     `json:"hash"`
	CreatedAt time.Time  `json:"created_at"`
	UsedAt    *time.Time `json:"used_at"`
}

// maxRecoveryCodes bounds an untrusted document's recovery codes; the server
// gives an account ten.
const maxRecoveryCodes = 100

// readBackupSecondFactors gives each of accounts that uses two-step sign-in
// its entry.
func readBackupSecondFactors(ctx context.Context, tx pgx.Tx, accounts []AccountEntry) error {
	present, err := tableExists(ctx, tx, tableSecondFactorAccounts)
	if err != nil || !present {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT a.user_id, a.recovery_codes_created_at,
			f.id::text, f.totp_secret, f.totp_last_step, f.created_at, f.confirmed_at, f.last_used_at
		FROM auth_second_factor_accounts a
		LEFT JOIN auth_second_factors f ON f.user_id = a.user_id AND f.kind = 'totp' AND f.confirmed_at IS NOT NULL
		WHERE a.enrolled`)
	if err != nil {
		return fmt.Errorf("reading two-step sign-in: %w", err)
	}
	defer rows.Close()
	entries := map[int]*SecondFactorEntry{}
	for rows.Next() {
		var (
			userID                 int
			entry                  = SecondFactorEntry{RecoveryCodes: []RecoveryCodeEntry{}}
			id, sealed             *string
			lastStep               *int64
			created, confirmed, at *time.Time
		)
		if err := rows.Scan(&userID, &entry.RecoveryCodesCreatedAt, &id, &sealed, &lastStep, &created, &confirmed, &at); err != nil {
			return err
		}
		if id != nil {
			entry.App = &AuthenticatorEntry{ID: *id, Secret: deref(sealed), LastStep: deref(lastStep), CreatedAt: deref(created), ConfirmedAt: deref(confirmed), LastUsedAt: at}
		}
		entries[userID] = &entry
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if rows, err = tx.Query(ctx, `SELECT user_id, code_hash, created_at, used_at FROM auth_recovery_codes ORDER BY user_id, id`); err != nil {
		return fmt.Errorf("reading recovery codes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var userID int
		var code RecoveryCodeEntry
		if err := rows.Scan(&userID, &code.Hash, &code.CreatedAt, &code.UsedAt); err != nil {
			return err
		}
		if entry := entries[userID]; entry != nil {
			entry.RecoveryCodes = append(entry.RecoveryCodes, code)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range accounts {
		accounts[i].SecondFactor = entries[accounts[i].ID]
	}
	return nil
}

// validate checks an untrusted entry.
func (e *SecondFactorEntry) validate() error {
	if e == nil {
		return nil
	}
	if e.App != nil {
		if _, err := uuid.Parse(e.App.ID); err != nil || !strings.HasPrefix(e.App.Secret, "enc:") || len(e.App.Secret) > maxAccountField || e.App.LastStep < 0 {
			return fmt.Errorf("its authenticator app is not valid")
		}
	}
	if len(e.RecoveryCodes) > maxRecoveryCodes {
		return fmt.Errorf("it lists too many recovery codes")
	}
	for i, code := range e.RecoveryCodes {
		if len(code.Hash) != sha256.Size || slices.ContainsFunc(e.RecoveryCodes[:i], func(c RecoveryCodeEntry) bool { return string(c.Hash) == string(code.Hash) }) {
			return fmt.Errorf("a recovery code is not valid or is listed twice")
		}
	}
	return nil
}

// restored is a validated entry as internal/auth restores it.
func (e *SecondFactorEntry) restored() auth.RestoredSecondFactors {
	out := auth.RestoredSecondFactors{CodesCreatedAt: e.RecoveryCodesCreatedAt}
	if a := e.App; a != nil {
		out.App = &auth.RestoredAuthenticator{ID: uuid.MustParse(a.ID), Secret: a.Secret, LastStep: a.LastStep,
			CreatedAt: a.CreatedAt, ConfirmedAt: a.ConfirmedAt, LastUsedAt: a.LastUsedAt}
	}
	for _, code := range e.RecoveryCodes {
		out.RecoveryCodes = append(out.RecoveryCodes, auth.RestoredRecoveryCode(code))
	}
	return out
}
