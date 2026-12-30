package backup

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
)

// personApp is a person's authenticator app and recovery codes.
type personApp struct {
	key   []byte
	codes []string
}

func (a personApp) code() string {
	mac := hmac.New(sha1.New, a.key)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(time.Now().Unix()/30)))
	sum := mac.Sum(nil)
	value := binary.BigEndian.Uint32(sum[sum[len(sum)-1]&0x0f:]) & 0x7fffffff
	return fmt.Sprintf("%06d", value%1_000_000)
}

func testCipher(t *testing.T, key string) *secret.Cipher {
	t.Helper()
	cipher, err := secret.New([]byte(key + "-0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return cipher
}

// clearTwoStep removes an account's factors, as every factor change does
// before it stores new ones, and leaves its two-step sign-in off.
func clearTwoStep(t *testing.T, pool *pgxpool.Pool, userID int) {
	t.Helper()
	dbExec(t, pool, `DELETE FROM auth_second_factors WHERE user_id = $1`, userID)
	dbExec(t, pool, `DELETE FROM auth_recovery_codes WHERE user_id = $1`, userID)
	dbExec(t, pool, `INSERT INTO auth_second_factor_accounts (user_id) VALUES ($1)
		ON CONFLICT (user_id) DO UPDATE SET enrolled = false, generation = auth_second_factor_accounts.generation + 1`, userID)
}

// setUpTwoStep gives an account a new authenticator app, sealed with cipher,
// and two recovery codes, in place of what it had.
func setUpTwoStep(t *testing.T, pool *pgxpool.Pool, cipher *secret.Cipher, userID int) personApp {
	t.Helper()
	clearTwoStep(t, pool, userID)
	app := personApp{key: make([]byte, 20)}
	_, _ = rand.Read(app.key)
	id := uuid.New()
	sealed, err := cipher.Encrypt(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(app.key), secret.RowAAD("auth_second_factors", "totp_secret", id.String()))
	if err != nil {
		t.Fatal(err)
	}
	dbExec(t, pool, `UPDATE auth_second_factor_accounts SET enrolled = true, recovery_codes_created_at = now() WHERE user_id = $1`, userID)
	dbExec(t, pool, `INSERT INTO auth_second_factors (id, user_id, kind, totp_secret, confirmed_at) VALUES ($1, $2, 'totp', $3, now())`, id, userID, sealed)
	for range 2 {
		raw := make([]byte, 10)
		_, _ = rand.Read(raw)
		code := base32.StdEncoding.EncodeToString(raw)
		hash := sha256.Sum256([]byte("silo recovery code v1\x00" + code))
		dbExec(t, pool, `INSERT INTO auth_recovery_codes (id, user_id, code_hash) VALUES ($1, $2, $3)`, uuid.New(), userID, hash[:])
		app.codes = append(app.codes, code)
	}
	return app
}

// signInServer is the sign-in of a server on pool whose key is cipher.
type signInServer struct {
	pool    *pgxpool.Pool
	svc     *auth.Service
	factors *auth.SecondFactors
}

func newSignInServer(pool *pgxpool.Pool, cipher *secret.Cipher) signInServer {
	users, sessions := auth.NewUserRepository(pool), auth.NewSessionRepository(pool)
	svc := auth.NewService(auth.NewLocalProvider(users, sessions), auth.NewJWTService("two-step-restore-test-jwt", time.Hour, 24*time.Hour), sessions, users, nil, nil, nil)
	factors := auth.NewSecondFactors(svc, cipher)
	svc.SetSecondFactors(factors)
	return signInServer{pool: pool, svc: svc, factors: factors}
}

// password signs in as createAccount's user and returns the challenge, or
// the error; both are empty when the password alone opened a session.
func (s signInServer) password(t *testing.T, username string) (string, error) {
	t.Helper()
	_, _, err := s.svc.LoginWithSecondFactor(t.Context(), "", username, "password-"+username, "browser", "")
	if required, ok := errors.AsType[*auth.SecondFactorRequiredError](err); ok {
		return required.Challenge, nil
	}
	return "", err
}

func (s signInServer) answer(t *testing.T, username string, method auth.SecondFactorMethod, code string) error {
	t.Helper()
	challenge, err := s.password(t, username)
	if err != nil || challenge == "" {
		t.Fatalf("%s: password sign-in = challenge %q, %v; want a challenge", username, challenge, err)
	}
	_, _, err = s.factors.CompleteSignIn(t.Context(), auth.SecondFactorSignIn{Challenge: challenge, Answer: auth.SecondFactorAnswer{Method: method, Code: code}})
	return err
}

func (s signInServer) wantAccepted(t *testing.T, username string, method auth.SecondFactorMethod, code string) {
	t.Helper()
	if err := s.answer(t, username, method, code); err != nil {
		t.Errorf("%s: %s = %v, want signed in", username, method, err)
	}
}

func (s signInServer) wantWrong(t *testing.T, username string, method auth.SecondFactorMethod, code string) {
	t.Helper()
	if err := s.answer(t, username, method, code); !errors.Is(err, auth.ErrSecondFactorCodeInvalid) {
		t.Errorf("%s: %s = %v, want %v", username, method, err, auth.ErrSecondFactorCodeInvalid)
	}
}

// wantClosed: the account is enrolled and has no factor to answer with.
func (s signInServer) wantClosed(t *testing.T, username string) {
	t.Helper()
	if challenge, err := s.password(t, username); challenge != "" || !errors.Is(err, auth.ErrSecondFactorUnsupported) {
		t.Errorf("%s: password sign-in = challenge %q, %v; want %v", username, challenge, err, auth.ErrSecondFactorUnsupported)
	}
}

// wantTrigger: the database itself refuses a session on a password alone for
// the enrolled account userID, and takes one that states another proof.
func wantTrigger(t *testing.T, pool *pgxpool.Pool, userID int) {
	t.Helper()
	insert := func(evidence *string) error {
		_, err := pool.Exec(t.Context(), `INSERT INTO auth_sessions (id, user_id, expires_at, sign_in_evidence)
			VALUES ($1, $2, now() + interval '1 hour', $3)`, uuid.NewString(), userID, evidence)
		return err
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](insert(nil))
	if !ok || pgErr.ConstraintName != "auth_sessions_second_factor_required" {
		t.Errorf("a session without a second factor = %v, want the trigger's refusal", pgErr)
	}
	key := "app_key"
	if err := insert(&key); err != nil {
		t.Errorf("a session opened by an app key = %v, want it stored", err)
	}
}

// TestRestoreKeepsLiveTwoStepDB: an account that is still on the live server
// comes back from an older backup with the live server's two-step sign-in,
// whatever changed since: turned on, turned off, another app, a recovery code
// used, and a role that differs, which drops its other credentials. It holds
// too for a backup of this server that cannot be verified, which carries no
// other credential.
func TestRestoreKeepsLiveTwoStepDB(t *testing.T) {
	t.Parallel()
	for _, verified := range []bool{true, false} {
		t.Run(fmt.Sprintf("verified=%v", verified), func(t *testing.T) {
			t.Parallel()
			server := newSameAccountServer(t, testTools(t))
			cipher := testCipher(t, "live")
			server.cipher = cipher
			ids, old := map[string]int{}, map[string]personApp{}
			server.with(t, func(pool *pgxpool.Pool) {
				for _, name := range []string{"enrolled", "demoted", "promoted", "off", "replaced", "used"} {
					ids[name] = createAccount(t, pool, name)
				}
				dbExec(t, pool, `UPDATE users SET role = 'admin' WHERE id = $1`, ids["demoted"])
				for _, name := range []string{"off", "replaced", "used"} {
					old[name] = setUpTwoStep(t, pool, cipher, ids[name])
				}
				if challenge, err := newSignInServer(pool, cipher).password(t, "used"); err != nil || challenge == "" {
					t.Fatalf("open challenge = %q, %v", challenge, err)
				}
				dbExec(t, pool, `INSERT INTO auth_second_factor_attempts (user_id, lane, window_started_at, failures) VALUES ($1, 'code', now(), 10)`, ids["used"])
			})
			src := server.backup(t)
			now := map[string]personApp{}
			server.with(t, func(pool *pgxpool.Pool) {
				for _, name := range []string{"enrolled", "demoted", "promoted", "replaced"} {
					now[name] = setUpTwoStep(t, pool, cipher, ids[name])
				}
				dbExec(t, pool, `UPDATE users SET role = CASE id WHEN $1 THEN 'user' ELSE 'admin' END WHERE id IN ($1, $2)`, ids["demoted"], ids["promoted"])
				clearTwoStep(t, pool, ids["off"])
				dbExec(t, pool, `DELETE FROM auth_second_factor_attempts`)
				newSignInServer(pool, cipher).wantAccepted(t, "used", auth.SecondFactorRecoveryCode, old["used"].codes[0])
			})
			validate := server.validate
			if !verified {
				validate.ManifestKey, validate.AcceptLostCredentials, validate.AcceptSuperuser = nil, true, true
			}
			out := server.restoreWith(t, src, validate)

			server.with(t, func(pool *pgxpool.Pool) {
				if n := countRows(t, pool, `SELECT (SELECT count(*) FROM auth_sign_in_challenges) + (SELECT count(*) FROM auth_second_factor_attempts)`); n != 0 {
					t.Errorf("the restore brought back %d challenges and attempt counts", n)
				}
				signIn := newSignInServer(pool, cipher)
				for _, name := range []string{"enrolled", "demoted", "promoted", "replaced"} {
					t.Run(name, func(t *testing.T) {
						signIn.wantAccepted(t, name, auth.SecondFactorTOTP, now[name].code())
						wantTrigger(t, pool, ids[name])
					})
				}
				t.Run("replaced app", func(t *testing.T) {
					signIn.wantWrong(t, "replaced", auth.SecondFactorTOTP, old["replaced"].code())
				})
				t.Run("off", func(t *testing.T) {
					if challenge, err := signIn.password(t, "off"); challenge != "" || err != nil {
						t.Errorf("password sign-in = challenge %q, %v; want signed in", challenge, err)
					}
					wantOutput(t, out, fmt.Sprintf("off (account %d)", ids["off"]))
				})
				t.Run("used code", func(t *testing.T) {
					signIn.wantWrong(t, "used", auth.SecondFactorRecoveryCode, old["used"].codes[0])
					signIn.wantAccepted(t, "used", auth.SecondFactorRecoveryCode, old["used"].codes[1])
				})
			})
		})
	}
}

// TestRestoreBringsBackTwoStepDB: an account the live server does not have
// gets the backup's two-step sign-in. One whose app this server cannot read,
// or that lost its factors, stays closed and is named. Another person who
// holds an account's id on the live server changes nothing for it.
func TestRestoreBringsBackTwoStepDB(t *testing.T) {
	t.Parallel()
	type backedUp struct {
		server sameAccountServer
		cipher *secret.Cipher
		src    *Source
		ids    map[string]int
		app    personApp
	}
	seed := func(t *testing.T) backedUp {
		t.Helper()
		b := backedUp{server: newSameAccountServer(t, testTools(t)), cipher: testCipher(t, "origin"), ids: map[string]int{}}
		b.server.cipher = b.cipher
		b.server.with(t, func(pool *pgxpool.Pool) {
			for _, name := range []string{"kept", "sealed", "lost"} {
				b.ids[name] = createAccount(t, pool, name)
			}
			b.app = setUpTwoStep(t, pool, b.cipher, b.ids["kept"])
			setUpTwoStep(t, pool, testCipher(t, "another"), b.ids["sealed"])
			setUpTwoStep(t, pool, b.cipher, b.ids["lost"])
			dbExec(t, pool, `DELETE FROM auth_second_factors WHERE user_id = $1`, b.ids["lost"])
			dbExec(t, pool, `DELETE FROM auth_recovery_codes WHERE user_id = $1`, b.ids["lost"])
		})
		b.src = b.server.backup(t)
		return b
	}
	check := func(t *testing.T, b backedUp, pool *pgxpool.Pool, cipher *secret.Cipher, out string, closed ...string) {
		t.Helper()
		signIn := newSignInServer(pool, cipher)
		if !slices.Contains(closed, "kept") {
			signIn.wantAccepted(t, "kept", auth.SecondFactorTOTP, b.app.code())
			signIn.wantAccepted(t, "kept", auth.SecondFactorRecoveryCode, b.app.codes[0])
		}
		var names []string
		for _, name := range closed {
			signIn.wantClosed(t, name)
			names = append(names, fmt.Sprintf("%s (account %d)", name, b.ids[name]))
		}
		wantOutput(t, out, strings.Join(names, ", "))
		for _, id := range b.ids {
			wantTrigger(t, pool, id)
		}
	}
	// onto is the deployment b was taken on, with another live database.
	onto := func(t *testing.T, b backedUp) (sameAccountServer, ValidateOptions) {
		t.Helper()
		fresh, freshURL := backuptest.Database(t)
		serverIDOf(t, fresh)
		fresh.Close()
		server := b.server
		server.url = freshURL
		validate := server.validate
		validate.AcceptLostCredentials = true
		return server, validate
	}

	t.Run("deleted since, one id held by another person", func(t *testing.T) {
		t.Parallel()
		b := seed(t)
		var other personApp
		b.server.with(t, func(pool *pgxpool.Pool) {
			dbExec(t, pool, `DELETE FROM users`)
			dbExec(t, pool, `SELECT setval(pg_get_serial_sequence('users', 'id'), $1, false)`, b.ids["kept"])
			if id := createAccount(t, pool, "other"); id != b.ids["kept"] {
				t.Fatalf("the other person has id %d, want %d", id, b.ids["kept"])
			}
			other = setUpTwoStep(t, pool, b.cipher, b.ids["kept"])
		})
		out := b.server.restore(t, b.src)
		b.server.with(t, func(pool *pgxpool.Pool) {
			check(t, b, pool, b.cipher, out, "sealed", "lost")
			newSignInServer(pool, b.cipher).wantWrong(t, "kept", auth.SecondFactorTOTP, other.code())
		})
	})
	t.Run("fresh server with the same key", func(t *testing.T) {
		t.Parallel()
		b := seed(t)
		server, validate := onto(t, b)
		out := server.restoreWith(t, b.src, validate)
		server.with(t, func(pool *pgxpool.Pool) { check(t, b, pool, b.cipher, out, "sealed", "lost") })
	})
	t.Run("fresh server with another key", func(t *testing.T) {
		t.Parallel()
		b := seed(t)
		server, validate := onto(t, b)
		server.cipher = testCipher(t, "new")
		out := server.restoreWith(t, b.src, validate)
		server.with(t, func(pool *pgxpool.Pool) { check(t, b, pool, server.cipher, out, "kept", "sealed", "lost") })
	})
	t.Run("separate database", func(t *testing.T) {
		t.Parallel()
		b := seed(t)
		var into string
		b.server.with(t, func(pool *pgxpool.Pool) {
			// This pool drops the database when the test ends.
			admin := openPool(t, b.server.url)
			into = createDatabase(t, admin, b.server.url)
		})
		var out bytes.Buffer
		if _, err := RestoreSeparate(t.Context(), b.src, PGLoader{Tools: b.server.tools}, SeparateOptions{
			Validate: b.server.validate, Cipher: b.cipher, Into: into, DatabaseOnly: true, LiveURL: b.server.url, Out: &out,
		}); err != nil {
			t.Fatalf("separate restore: %v\n%s", err, out.String())
		}
		check(t, b, openPool(t, into), b.cipher, out.String(), "sealed", "lost")
	})
}

// twoStepColumns describes the columns and constraints of the two-step
// tables a restore may create.
func twoStepColumns(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	out, err := collectStrings(t.Context(), pool, `
		SELECT attrelid::regclass || ' ' || attnum || ' ' || attname || ' ' || format_type(atttypid, atttypmod) || ' ' || attnotnull || ' ' ||
			coalesce(pg_get_expr(d.adbin, d.adrelid), '')
		FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE attnum > 0 AND attrelid IN ('auth_second_factor_accounts'::regclass, 'auth_second_factors'::regclass, 'auth_recovery_codes'::regclass)
		UNION ALL
		SELECT conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid IN ('auth_second_factor_accounts'::regclass, 'auth_second_factors'::regclass, 'auth_recovery_codes'::regclass)
		UNION ALL
		SELECT indexdef FROM pg_indexes WHERE tablename IN ('auth_second_factor_accounts', 'auth_second_factors', 'auth_recovery_codes')
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRestoreKeepsTwoStepOnOlderBackupDB: a backup taken before Silo had
// two-step sign-in does not turn it off for an account that uses it now. The
// restored database then migrates as any other, to the same tables.
func TestRestoreKeepsTwoStepOnOlderBackupDB(t *testing.T) {
	t.Parallel()
	server := newSameAccountServer(t, testTools(t))
	cipher := testCipher(t, "live")
	server.cipher = cipher
	var id int
	var want []string
	server.with(t, func(pool *pgxpool.Pool) {
		want = twoStepColumns(t, pool)
		id = createAccount(t, pool, "person")
		dbExec(t, pool, `DROP TRIGGER auth_sessions_require_second_factor ON auth_sessions`)
		dbExec(t, pool, `DROP FUNCTION auth_sessions_require_second_factor()`)
		dbExec(t, pool, `ALTER TABLE auth_sessions DROP COLUMN second_factor_at, DROP COLUMN sign_in_evidence`)
		dbExec(t, pool, `DROP TABLE auth_second_factor_attempts, auth_sign_in_challenges, auth_recovery_codes, auth_second_factors, auth_second_factor_accounts`)
		dbExec(t, pool, `DROP TABLE auth_app_sign_ins`)
		dbExec(t, pool, `ALTER TABLE oauth_completions DROP CONSTRAINT oauth_completions_proof_check, DROP COLUMN source_session_id,
			DROP COLUMN second_factor_at, DROP COLUMN second_factor_generation, DROP COLUMN password_mark, DROP COLUMN sign_in_evidence`)
		dbExec(t, pool, `DELETE FROM goose_db_version WHERE version_id = $1`, int64(20261230180138))
	})
	src := server.backup(t)
	server.migrate(t)
	var app personApp
	server.with(t, func(pool *pgxpool.Pool) { app = setUpTwoStep(t, pool, cipher, id) })
	server.restore(t, src)
	server.migrate(t)
	server.with(t, func(pool *pgxpool.Pool) {
		newSignInServer(pool, cipher).wantAccepted(t, "person", auth.SecondFactorTOTP, app.code())
		wantTrigger(t, pool, id)
		if got := twoStepColumns(t, pool); !slices.Equal(got, want) {
			t.Errorf("tables after the restore migrated:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
}

// TestUserRestoreTwoStepDB: an account a restore set brings back under a new
// id keeps its authenticator app and its unused recovery codes; one whose app
// this server cannot read stays closed, and its report item says so. An
// account that is still here keeps its own two-step sign-in.
func TestUserRestoreTwoStepDB(t *testing.T) {
	t.Parallel()
	f := newSelectiveFixture(t)
	ctx := t.Context()
	cipher := f.svc.opts.Cipher
	dbExec(t, f.pool, `INSERT INTO server_settings (key, value) VALUES ($1, $2)`, serveridentity.Key, f.serverID)
	ids, apps := map[string]int{}, map[string]personApp{}
	for _, name := range []string{"gone", "sealed", "here"} {
		ids[name] = createAccount(t, f.pool, name)
		testProfile(t, f.pool, ids[name], "p-"+name, name, true, "")
	}
	apps["gone"] = setUpTwoStep(t, f.pool, cipher, ids["gone"])
	setUpTwoStep(t, f.pool, testCipher(t, "another"), ids["sealed"])
	signIn := newSignInServer(f.pool, cipher)
	signIn.wantAccepted(t, "gone", auth.SecondFactorRecoveryCode, apps["gone"].codes[0])
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	dbExec(t, f.pool, `DELETE FROM users WHERE id = ANY($1)`, []int{ids["gone"], ids["sealed"]})
	apps["here"] = setUpTwoStep(t, f.pool, cipher, ids["here"])
	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var users []UserSelection
	for _, name := range []string{"gone", "sealed", "here"} {
		sel := UserSelection{Account: strconv.Itoa(ids[name]), Target: TargetNew, Profiles: []ProfileSelection{{Profile: "p-" + name, Target: TargetNew, DataTypes: allTypes()}}}
		if name == "here" {
			sel.Target, sel.Profiles[0].Target = sel.Account, "p-here"
		}
		users = append(users, sel)
	}
	report := f.restoreUsers(t, source.ID, preview.Digest, users)
	restored := map[string]ReportItem{}
	for _, name := range []string{"gone", "sealed"} {
		item := reportItem(t, report, SectionUsers, strconv.Itoa(ids[name]))
		if item.Outcome != OutcomeRestored || !item.Account.Created || item.Account.LocalID == ids[name] {
			t.Fatalf("%s = %+v %+v, want a new account", name, item, item.Account)
		}
		restored[name] = item
		wantTrigger(t, f.pool, item.Account.LocalID)
	}
	signIn.wantAccepted(t, "gone", auth.SecondFactorTOTP, apps["gone"].code())
	signIn.wantWrong(t, "gone", auth.SecondFactorRecoveryCode, apps["gone"].codes[0])
	signIn.wantAccepted(t, "gone", auth.SecondFactorRecoveryCode, apps["gone"].codes[1])
	signIn.wantClosed(t, "sealed")
	if notes := strings.Join(restored["sealed"].Notes, " "); !strings.Contains(notes, "two-step sign-in") {
		t.Errorf("the report of the closed account does not say why: %q", notes)
	}
	if len(restored["gone"].Notes) != 0 {
		t.Errorf("notes of the account that signs in = %q, want none", restored["gone"].Notes)
	}
	signIn.wantAccepted(t, "here", auth.SecondFactorTOTP, apps["here"].code())
}
