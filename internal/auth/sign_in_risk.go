package auth

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// The facts below are written as SQL over users u, so one query can judge
// every account. They mirror the Go checks named beside each; a change to
// one of those changes its fragment too. A full restore lists the accounts
// it leaves with no way in with AccountHasNoWayInSQL, so the restore and
// the settings checks agree.

// usableIdentitySQL is an identity of the account at one of providers (a
// SQL int[] expression, the installations signInProviders answers) that its
// provider has not refused (identityRefusedSQL, which lockOAuthIdentity
// applies): a provider the person can sign in with from an ordinary device.
func usableIdentitySQL(providers string) string {
	return usableIdentityInSQL(providers, true)
}

// usableIdentityInSQL is usableIdentitySQL, or (refusals false) any
// identity at providers, refused or not: linkedIdentitySQL, and the rule for
// a database from before the identities' refusal state.
func usableIdentityInSQL(providers string, refusals bool) string {
	notRefused := ""
	if refusals {
		notRefused = ` AND NOT ` + identityRefusedSQL("i")
	}
	return `EXISTS (SELECT 1 FROM plugin_auth_identities i
	WHERE i.user_id = u.id AND i.plugin_installation_id = ANY(` + providers + `)` + notRefused + `)`
}

// linkedIdentitySQL is an identity of the account at one of providers,
// whether or not its provider refused the person. Where it stands in for
// usableIdentitySQL a check names more accounts, never fewer: the warned
// local-passwords-off accounts (main's list, which a server without keys
// must still match) and the accounts a public URL change takes a provider
// from.
func linkedIdentitySQL(providers string) string {
	return usableIdentityInSQL(providers, false)
}

// SignInProviderInstallations is signInProviders with the public URL db
// stores (server.public_url), for a database that is not this server's
// own yet, such as a restored one.
func SignInProviderInstallations(ctx context.Context, db dbQuerier) ([]int, error) {
	publicURL, err := readServerSetting(ctx, db, config.ServerPublicURLSettingKey)
	if err != nil {
		return nil, err
	}
	return signInProviders(ctx, db, publicURL)
}

// passwordWorksSQL is a password that signs in now, as localPasswordPolicy
// decides: a usable one, on a break-glass account, or with the server
// allowing local passwords (localOn, a boolean SQL expression) and no
// network identity provider refusing the account (networkRefusedSQL).
func passwordWorksSQL(localOn string) string {
	return passwordWorksInSQL(localOn, true)
}

// passwordWorksInSQL is passwordWorksSQL for a database that has the
// break-glass flag and the identities' refusal state, or (accountColumns
// false) one from before them, such as an older restored backup: there no
// account is break-glass and no provider has refused one, so reading both
// as false is the rule as it stood then.
func passwordWorksInSQL(localOn string, accountColumns bool) string {
	breakGlass, refused := "u.break_glass", networkRefusedSQL("u.id")
	if !accountColumns {
		breakGlass, refused = "false", "false"
	}
	return `(` + passwordSignsInSQL("u") + ` AND (` + breakGlass + ` OR (` + localOn + ` AND NOT ` + refused + `)))`
}

// Settings changes protect even keys temporarily blocked by a refusal or
// an expired provider vouch. Restore reports what works with the recorded
// provider state instead (restoredKeyIdentitySQL).
func keyWorksSQL(localOn string) string {
	return keyPathsSQL(localOn+" OR u.break_glass", "u.role <> 'admin'", "true")
}

// keyPathsSQL counts active devices and person keys that can introduce a
// device without approval. The caller supplies conditions on the account u
// for local and person keys, and on identity i for provider-bound keys.
func keyPathsSQL(localAllowed, personAllowed, providerAllowed string) string {
	return `((` + localAllowed + `) AND (
		EXISTS (SELECT 1 FROM auth_device_keys k WHERE k.user_id = u.id AND k.revoked_at IS NULL
			AND k.status = 'active' AND NOT k.provider_bound)
		OR (` + personAllowed + ` AND EXISTS (SELECT 1 FROM auth_person_keys k WHERE k.user_id = u.id
			AND k.revoked_at IS NULL AND NOT k.provider_bound)))
	OR EXISTS (SELECT 1 FROM plugin_auth_identities i
		JOIN plugin_installations p ON p.id = i.plugin_installation_id AND p.enabled
		WHERE i.user_id = u.id AND (` + providerAllowed + `) AND (
			EXISTS (SELECT 1 FROM auth_device_keys k WHERE k.user_id = u.id AND k.identity_id = i.id
				AND k.revoked_at IS NULL AND k.status = 'active' AND k.provider_bound)
			OR (` + personAllowed + ` AND EXISTS (SELECT 1 FROM auth_person_keys k WHERE k.user_id = u.id
				AND k.identity_id = i.id AND k.revoked_at IS NULL AND k.provider_bound)))))`
}

// restoredKeyIdentitySQL applies lockKeyIdentity's recorded refusals,
// including primaryAuthorityOf for a network identity. Only providers that
// cannot re-check have an absolute age limit (verdictFor, notLoadedStatus).
// A restore cannot ask a live provider for a new answer.
func restoredKeyIdentitySQL(ageSeconds string) string {
	network := plugins.AuthBindingIsNetworkSQL("b.plugin_installation_id", "b.capability_id")
	return `NOT ` + identityRefusedSQL("i") + `
		AND NOT (EXISTS (SELECT 1 FROM plugin_auth_bindings b
			WHERE b.plugin_installation_id = i.plugin_installation_id AND ` + network + `)
			AND EXISTS (SELECT 1 FROM plugin_auth_identities other
				JOIN plugin_installations pi ON pi.id = other.plugin_installation_id AND pi.enabled
				JOIN plugin_auth_bindings b ON b.plugin_installation_id = pi.id
				WHERE other.user_id = u.id AND pi.id <> i.plugin_installation_id
					AND ` + primarySignInBindingSQL("b") + ` AND ` + identityRefusedSQL("other") + `))
		AND (COALESCE(i.last_authenticated_at, i.linked_at) > NOW() - make_interval(secs => ` + ageSeconds + `)
			OR (i.last_check_status <> 'unsupported' AND EXISTS (SELECT 1 FROM plugin_auth_bindings b
				WHERE b.plugin_installation_id = i.plugin_installation_id AND b.enabled)))`
}

// AccountHasNoWayInSQL is the condition on an account u (the users row) that
// it has no way to sign in under the two switches: appKeysOn and localOn
// are boolean SQL expressions (placeholders or literals) for the app key
// switch and auth.local_password_login, and providers an int[] expression
// for SignInProviderInstallations. ageSeconds is the refresh lifetime in
// seconds. The caller checks whether the account is enabled.
func AccountHasNoWayInSQL(appKeysOn, localOn, providers, ageSeconds string) string {
	localAllowed := `u.break_glass OR (` + localOn + ` AND NOT ` + networkRefusedSQL("u.id") + `)`
	keys := keyPathsSQL(localAllowed, "u.role <> 'admin'", restoredKeyIdentitySQL(ageSeconds))
	return `(NOT ` + usableIdentitySQL(providers) + ` AND NOT ` + passwordWorksSQL(localOn) +
		` AND NOT (` + appKeysOn + ` AND ` + keys + `))`
}

// AccountHasNoWayInWithoutKeysSQL is AccountHasNoWayInSQL for a database
// with no app key tables (a backup from before them), where no key is a way
// in. accountColumns is false for a database older still, from before the
// break-glass flag and the identities' refusal state (passwordWorksInSQL,
// usableIdentityInSQL): there no provider has refused an identity.
func AccountHasNoWayInWithoutKeysSQL(localOn, providers string, accountColumns bool) string {
	return `(NOT ` + usableIdentityInSQL(providers, accountColumns) + ` AND NOT ` + passwordWorksInSQL(localOn, accountColumns) + `)`
}

// SignInChange names a server-wide sign-in switch going off.
type SignInChange string

// The two changes AccountsAtRisk judges.
const (
	// ChangeAppKeysOff is the app key switch going off.
	ChangeAppKeysOff SignInChange = "app_keys_off"
	// ChangeLocalPasswordsOff is auth.local_password_login going off.
	ChangeLocalPasswordsOff SignInChange = "local_passwords_off"
	// changePublicURL is server.public_url changing, which only a settings
	// write judges (CheckPublicURLChange).
	changePublicURL SignInChange = "public_url"
)

// AccountAtRisk is an enabled account that a switch change leaves with no
// way in, or with keys as its only way in.
type AccountAtRisk struct {
	ID         int
	Username   string
	Role       string
	IsOwner    bool
	BreakGlass bool
	// HasPassword is a usable local password (models.User.HasLocalPassword),
	// whatever the server's local password setting.
	HasPassword bool
	// SignInLinkExpiresAt is when the account's live, unused sign-in link
	// expires (liveSignInLinkSQL), or nil for none. Only the app keys list
	// fills it: such an account does not block turning app keys off.
	SignInLinkExpiresAt *time.Time
}

// accountsAtRiskSQL lists the accounts at risk for each change, judged on
// the settings the change leaves: $1 is the installations whose identities
// can sign people in under them (signInProviders), and the app keys query's
// $2 is auth.local_password_login.
//
//   - App keys off: an account whose keys sign in now (keyWorksSQL under $2)
//     and that has no password that signs in and no provider identity. With
//     the switch off its keys are no way in, so it has none. The list does
//     not depend on the switch: while it is already off it names the
//     accounts that still have no way in. An account with a live sign-in
//     link is listed with the link's expiry (liveSignInLinkSQL) and does
//     not block the change.
//   - Local passwords off: an account that afterwards has no password that
//     signs in and no provider identity, and either holds working keys and
//     no usable password (afterwards a key that is not provider-bound works
//     only for a break-glass account, so it has keys as its only way in, or
//     none), or keeps a key that still works then (a provider-bound key, or
//     a break-glass account's), which would be its only way in. An account
//     with a password and only local keys is left with no way in, as an
//     account with only a password always has been, and is not listed.
var accountsAtRiskSQL = map[SignInChange]string{
	ChangeAppKeysOff: `NOT ` + passwordWorksSQL("$2") + ` AND NOT ` + usableIdentitySQL("$1") + ` AND ` + keyWorksSQL("$2"),
}

// liveSignInLinkSQL is when the account u's live, unused sign-in link
// expires, or NULL for none: a link not yet redeemed and not past its
// expiry, judged with clock_timestamp() when the statement reads it, so a
// settings write judges the links as they stand in its own transaction.
// Only a link the account can redeem under the settings the change leaves
// counts: a link follows password sign-in's rule (signInLinkPolicy), so
// unless the account is break-glass it needs local passwords on (localOn, a
// boolean SQL expression) and no network provider refusing the account. The
// redeem hands out a set-password token, so the person can give themselves
// a password while app keys are off.
func liveSignInLinkSQL(localOn string) string {
	return `(SELECT max(l.expires_at) FROM auth_sign_in_links l
		WHERE l.user_id = u.id AND l.redeemed_at IS NULL AND l.expires_at > clock_timestamp()
			AND (u.break_glass OR (` + localOn + ` AND NOT ` + networkRefusedSQL("u.id") + `)))`
}

// localPasswordsOffBlocksSQL is the local-passwords-off condition above on
// an account u, with providers the int[] expression for signInProviders:
// the write is refused while any enabled account meets it.
func localPasswordsOffBlocksSQL(providers string) string {
	return `(NOT ` + passwordWorksSQL("false") + ` AND NOT ` + usableIdentitySQL(providers) +
		` AND ((NOT (` + passwordSignsInSQL("u") + `) AND ` + keyWorksSQL("true") + `) OR ` + keyWorksSQL("false") + `))`
}

// Reasons an account blocks turning local passwords off
// (LocalPasswordOffAccount.Reason, group LocalPasswordOffBlocking).
const (
	// LocalPasswordOffReasonKeysOnly: a key keeps signing it in afterwards
	// (one bound to a provider identity, or a break-glass account's), and it
	// would be its only way in.
	LocalPasswordOffReasonKeysOnly = "keys_only"
	// LocalPasswordOffReasonNoWayIn: it has no password that signs in, and
	// its keys need local passwords, so it would have no way in at all.
	LocalPasswordOffReasonNoWayIn = "no_way_in"
)

// localPasswordOffAffectedSQL is the one answer to who turning local
// password sign-in off affects, and how; emailMatch is a boolean SQL
// expression for auth.email_auto_match and providers the int[] expression
// for signInProviders. Each enabled account it selects is either:
//
//   - blocking (reason keys_only or no_way_in): it meets
//     localPasswordsOffBlocksSQL, so the write is refused naming it
//     (last_sign_in_method); or
//   - warned: its password signs in today (passwordSignsInSQL), it is not
//     break-glass and it has no identity at a provider that can sign people
//     in (linkedIdentitySQL: an identity its provider refused still keeps
//     it off this list, as on main), so it loses password sign-in and the
//     write is allowed. Its reason
//     says whether email auto-match can link it at its first provider sign-in
//     (emailMatchCandidateSQL): email_match, email_match_off, no_email,
//     second_factor (an ordinary account the matching leaves out, which
//     here is one with two-step sign-in) or administrator.
//
// The refusal (refuseAccountsAtRisk) and listAdminLocalPasswordOffAccounts
// both read it, so the page and the refusal never disagree. On a server with
// no key rows keyWorksSQL is false for every account, nobody blocks, and the
// warned accounts are exactly the accounts with a password that signs in,
// not break-glass and with no such identity.
func localPasswordOffAffectedSQL(emailMatch, providers string) string {
	blocks := localPasswordsOffBlocksSQL(providers)
	return `SELECT u.id, COALESCE(u.username::text, '') AS username, COALESCE(u.email, '')::text AS email,
			COALESCE(u.role, '') AS role, COALESCE(u.is_owner, false) AS is_owner, u.break_glass,
			(` + passwordSignsInSQL("u") + `) AS has_password,
			CASE
				WHEN ` + blocks + ` THEN
					CASE WHEN ` + keyWorksSQL("false") + ` THEN 'keys_only' ELSE 'no_way_in' END
				WHEN ` + emailMatchCandidateSQL("u") + ` AND btrim(COALESCE(u.email, '')) <> '' THEN
					CASE WHEN ` + emailMatch + ` THEN 'email_match' ELSE 'email_match_off' END
				WHEN ` + emailMatchCandidateSQL("u") + ` THEN 'no_email'
				WHEN u.role = 'user' AND NOT u.is_owner THEN 'second_factor'
				ELSE 'administrator'
			END AS reason
		FROM users u
		WHERE u.enabled AND ((` + passwordSignsInSQL("u") + ` AND NOT u.break_glass AND NOT ` + linkedIdentitySQL(providers) + `)
			OR ` + blocks + `)`
}

// localPasswordsOffBlockers lists the accounts that block turning local
// passwords off, from localPasswordOffAffectedSQL, in username order.
func localPasswordsOffBlockers(ctx context.Context, db dbQuerier, providers []int) ([]AccountAtRisk, error) {
	rows, err := db.Query(ctx, `WITH affected AS (`+localPasswordOffAffectedSQL("false", "$1")+`)
		SELECT id, CASE WHEN username <> '' THEN username ELSE email END, role, is_owner, break_glass, has_password
		FROM affected WHERE reason IN ('keys_only', 'no_way_in')
		ORDER BY lower(CASE WHEN username <> '' THEN username ELSE email END), id`, providers)
	if err != nil {
		return nil, fmt.Errorf("listing accounts at risk: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AccountAtRisk, error) {
		var a AccountAtRisk
		err := row.Scan(&a.ID, &a.Username, &a.Role, &a.IsOwner, &a.BreakGlass, &a.HasPassword)
		return a, err
	})
}

// AccountsAtRisk lists the enabled accounts change would leave with no way
// in, or with keys as their only way in, in username order. db is the pool
// or the settings write's transaction.
func AccountsAtRisk(ctx context.Context, db dbQuerier, change SignInChange) ([]AccountAtRisk, error) {
	settings, err := storedSignInSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	accounts, _, err := accountsAtRisk(ctx, db, change, settings)
	return accounts, err
}

// SignInSettings are the two settings the "no way in" checks read:
// auth.local_password_login, and server.public_url, which an OAuth provider
// needs. A settings write passes the values it leaves; a read takes the
// stored ones.
type SignInSettings struct {
	localOn   bool
	publicURL string
}

// SignInSettingsOf is SignInSettings for effective setting values (a
// settings write's before or after).
func SignInSettingsOf(local, publicURL string) SignInSettings {
	return SignInSettings{localOn: settingBool(local, true), publicURL: publicURL}
}

// storedSignInSettings reads both settings in one statement, so a read never
// mixes a value from before a settings write with one from after it.
func storedSignInSettings(ctx context.Context, db dbQuerier) (SignInSettings, error) {
	var local, publicURL string
	if err := db.QueryRow(ctx, `SELECT
			COALESCE((SELECT value FROM server_settings WHERE key = $1), ''),
			COALESCE((SELECT value FROM server_settings WHERE key = $2), '')`,
		config.AuthLocalPasswordLoginSettingKey, config.ServerPublicURLSettingKey).Scan(&local, &publicURL); err != nil {
		return SignInSettings{}, fmt.Errorf("reading the sign-in settings: %w", err)
	}
	return SignInSettings{localOn: settingBool(local, true), publicURL: strings.TrimSpace(publicURL)}, nil
}

// accountsAtRisk is AccountsAtRisk under settings, and reports whether any
// provider can sign people in under them (for the remedy).
func accountsAtRisk(ctx context.Context, db dbQuerier, change SignInChange, settings SignInSettings) ([]AccountAtRisk, bool, error) {
	providers, err := signInProviders(ctx, db, settings.publicURL)
	if err != nil {
		return nil, false, err
	}
	if change == ChangeLocalPasswordsOff {
		accounts, err := localPasswordsOffBlockers(ctx, db, providers)
		return accounts, len(providers) > 0, err
	}
	where, ok := accountsAtRiskSQL[change]
	if !ok {
		return nil, false, fmt.Errorf("unknown sign-in change %q", change)
	}
	args, link := []any{providers}, noSignInLinkSQL
	if change == ChangeAppKeysOff {
		args, link = append(args, settings.localOn), liveSignInLinkSQL("$2")
	}
	accounts, err := listAccountsAtRisk(ctx, db, where, link, args...)
	return accounts, len(providers) > 0, err
}

// noSignInLinkSQL is the sign-in link column of a list whose accounts a
// link does not spare.
const noSignInLinkSQL = `NULL::timestamptz`

// listAccountsAtRisk lists the enabled accounts where selects, in username
// order, with link (liveSignInLinkSQL or noSignInLinkSQL) as their
// SignInLinkExpiresAt.
func listAccountsAtRisk(ctx context.Context, db dbQuerier, where, link string, args ...any) ([]AccountAtRisk, error) {
	rows, err := db.Query(ctx, `SELECT u.id, COALESCE(u.username::text, u.email::text, ''), u.role, u.is_owner,
			u.break_glass, `+passwordSignsInSQL("u")+`, `+link+`
		FROM users u
		WHERE u.enabled AND `+where+`
		ORDER BY lower(COALESCE(u.username::text, u.email::text, '')), u.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing accounts at risk: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AccountAtRisk, error) {
		var a AccountAtRisk
		err := row.Scan(&a.ID, &a.Username, &a.Role, &a.IsOwner, &a.BreakGlass, &a.HasPassword, &a.SignInLinkExpiresAt)
		return a, err
	})
}

// AccountsAtRiskError refuses a switch change while Accounts would be left
// with no way in, or with keys as their only way in. It is
// ErrLastSignInMethod to errors.Is: the change would take away an account's
// last way to sign in.
type AccountsAtRiskError struct {
	Change   SignInChange
	Accounts []AccountAtRisk
	// LocalOn is auth.local_password_login as the change leaves it, and
	// ProviderAvailable whether any provider can sign people in then: they
	// decide the remedy the detail offers.
	LocalOn           bool
	ProviderAvailable bool
}

func (e *AccountsAtRiskError) Error() string { return e.Detail() }

// Unwrap makes the refusal ErrLastSignInMethod.
func (e *AccountsAtRiskError) Unwrap() error { return ErrLastSignInMethod }

// accountsNamed is how many accounts a refusal names before it counts the
// rest.
const accountsNamed = 10

// Detail is the refusal's sentence, which names the accounts (at most
// accountsNamed, then how many more) and the one remedy that works for the
// change.
func (e *AccountsAtRiskError) Detail() string {
	names := make([]string, 0, min(len(e.Accounts), accountsNamed))
	for _, a := range e.Accounts[:min(len(e.Accounts), accountsNamed)] {
		names = append(names, a.Username)
	}
	list := strings.Join(names, ", ")
	if more := len(e.Accounts) - len(names); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	breakGlass := slices.ContainsFunc(e.Accounts, func(a AccountAtRisk) bool { return a.BreakGlass })
	switch e.Change {
	case ChangeLocalPasswordsOff:
		return countAccounts(len(e.Accounts), "would", "would") + " have only Silo app keys, or no way at all, to sign in: " + list +
			". " + WayInRemedy(false, breakGlass, e.ProviderAvailable) + ", then turn local passwords off."
	case changePublicURL:
		return countAccounts(len(e.Accounts), "would", "would") + " be left with no sign-in provider they can use, and no way in but app keys, or none: " + list +
			". " + WayInRemedy(e.LocalOn, breakGlass, e.ProviderAvailable) + ", then change the address."
	}
	return countAccounts(len(e.Accounts), "signs", "sign") + " in only with Silo app keys: " + list +
		". " + WayInRemedy(e.LocalOn, breakGlass, e.ProviderAvailable) + ", then turn app keys off."
}

// countAccounts is "1 account <one>" or "N accounts <many>".
func countAccounts(n int, one, many string) string {
	if n == 1 {
		return "1 account " + one
	}
	return fmt.Sprintf("%d accounts %s", n, many)
}

// WayInRemedy is the sentence that tells an administrator how to give the
// named accounts a way in, true for the settings: a password signs in while
// local passwords are on, and otherwise only a break-glass administrator
// (offered when breakGlass says one is named); linking a provider account
// helps only while a provider can sign people in (providerAvailable), and
// otherwise one has to be set up first (an OAuth provider needs the server's
// public address).
func WayInRemedy(localOn, breakGlass, providerAvailable bool) string {
	provider := "link a sign-in provider account for each"
	if !providerAvailable {
		provider = "set up a sign-in provider people can use (an OAuth provider needs the server's public address) and link an account for each"
	}
	switch {
	case localOn:
		return "Give each a password, or " + provider
	case breakGlass:
		return strings.ToUpper(provider[:1]) + provider[1:] + ", or give a break-glass administrator a password"
	}
	return strings.ToUpper(provider[:1]) + provider[1:]
}

// refuseAccountsAtRisk lists the accounts change leaves at risk and refuses
// with *AccountsAtRiskError while any of them blocks it. For app keys off an
// account with a live, unused sign-in link it can redeem does not block
// (SignInLinkExpiresAt, read in the write's transaction under the settings
// lock): the link's set-password token gives the person a password.
func refuseAccountsAtRisk(ctx context.Context, db dbQuerier, change SignInChange, settings SignInSettings) error {
	accounts, providers, err := accountsAtRisk(ctx, db, change, settings)
	if err != nil {
		return err
	}
	blocking := accounts[:0]
	for _, a := range accounts {
		if change == ChangeLocalPasswordsOff || a.SignInLinkExpiresAt == nil {
			blocking = append(blocking, a)
		}
	}
	if len(blocking) > 0 {
		return &AccountsAtRiskError{Change: change, Accounts: blocking, LocalOn: settings.localOn, ProviderAvailable: providers}
	}
	return nil
}

// CheckAppKeysOff refuses turning the app key switch off while an account
// would be left with no way in (AccountsAtRisk, ChangeAppKeysOff), judged
// with auth.local_password_login as the same write leaves it (localAfter,
// the effective value). The settings write calls it in its transaction,
// under the settings lock, before it ends the key sessions.
func CheckAppKeysOff(ctx context.Context, tx pgx.Tx, after SignInSettings) error {
	return refuseAccountsAtRisk(ctx, tx, ChangeAppKeysOff, after)
}

// CheckPublicURLChange refuses changing server.public_url while an account
// would lose the only provider it can sign in with and have no password that
// signs in: an OAuth provider signs nobody in without a public URL. Whether
// its keys still sign it in (app keys on) or not (off), it would be left
// with keys as its only way in or with none. Only accounts the change takes
// a provider from are judged: an identity, refused or not, at a provider
// that signed people in before the write and does not after it. An account
// whose identities are all at providers the change keeps loses nothing and
// is not judged, refused or not. A judged account is spared by an identity
// at a provider it keeps only while that provider does not refuse it.
// Before and after are the settings around the write.
func CheckPublicURLChange(ctx context.Context, tx pgx.Tx, before, after SignInSettings) error {
	if normalizeHostBaseURL(before.publicURL) == normalizeHostBaseURL(after.publicURL) {
		return nil
	}
	had, err := signInProviders(ctx, tx, before.publicURL)
	if err != nil {
		return err
	}
	has, err := signInProviders(ctx, tx, after.publicURL)
	if err != nil {
		return err
	}
	lost := slices.DeleteFunc(had, func(id int) bool { return slices.Contains(has, id) })
	if len(lost) == 0 {
		return nil
	}
	accounts, err := listAccountsAtRisk(ctx, tx, linkedIdentitySQL("$1")+` AND NOT `+usableIdentitySQL("$2")+
		` AND NOT `+passwordWorksSQL("$3"), noSignInLinkSQL, lost, has, after.localOn)
	if err != nil || len(accounts) == 0 {
		return err
	}
	return &AccountsAtRiskError{Change: changePublicURL, Accounts: accounts, LocalOn: after.localOn, ProviderAvailable: len(has) > 0}
}

// ErrKeysOnlyWayIn refuses an administrator change that would make app keys
// an account's only way in while local password sign-in is off: making a
// break-glass admin of an account with keys and no usable password or
// provider identity (its keys start to work, its missing password still
// doesn't matter), or taking the password sign-in of such a break-glass
// admin away.
var ErrKeysOnlyWayIn = fmt.Errorf("%w: local password sign-in is off, and the change would leave the account with app keys as its only way in", ErrLastSignInMethod)

// keysOnlyCandidate is an account whose keys would work while local
// passwords are off and that has no password to sign in with instead.
func keysOnlyCandidate(u *models.User) bool {
	return u.BreakGlass && u.Role == models.RoleAdmin && u.Enabled && !u.HasLocalPassword()
}

// EnsureKeysNotOnlyWayInAfterAdminChange refuses, with ErrKeysOnlyWayIn, an
// administrator change to current that would leave it with app keys as its
// only way in while local password sign-in is off (keysOnlyCandidate, and
// no provider identity it can sign in with). An account already in that
// state is not refused an unrelated edit. It runs in the account mutation's
// transaction, after the account row lock, and takes the settings lock, as
// EnsureBreakGlassAfterAdminChange does.
func EnsureKeysNotOnlyWayInAfterAdminChange(ctx context.Context, tx pgx.Tx, current *models.User, input *models.UpdateUserInput) error {
	if current == nil || input == nil || keysOnlyCandidate(current) {
		return nil
	}
	after := *current
	if input.BreakGlass != nil {
		after.BreakGlass = *input.BreakGlass
	}
	if input.Role != nil {
		after.Role = *input.Role
		if after.Role != models.RoleAdmin {
			after.BreakGlass = false
		}
	}
	if input.Enabled != nil {
		after.Enabled = *input.Enabled
	}
	if input.LocalPasswordLoginEnabled != nil {
		after.LocalPasswordLoginEnabled = *input.LocalPasswordLoginEnabled
	}
	if input.Password != nil && *input.Password != "" {
		after.PasswordHash = "set"
	}
	if !keysOnlyCandidate(&after) || tx == nil {
		// No transaction is a store that can't be read (a test fake); the
		// account mutation always passes its own.
		return nil
	}
	if err := lockServerSettings(ctx, tx); err != nil {
		return err
	}
	allowed, err := localPasswordLoginAllowed(ctx, tx)
	if err != nil || allowed {
		return err
	}
	// keysOnlyCandidate guarantees a break-glass admin after the edit.
	// Local keys work, but person keys need approval to add a device.
	keys := keyPathsSQL("true", "false", "true")
	providers, err := SignInProviderInstallations(ctx, tx)
	if err != nil {
		return err
	}
	var keysOnly bool
	if err := tx.QueryRow(ctx, `SELECT NOT `+usableIdentitySQL("$2")+` AND `+keys+`
		FROM users u WHERE u.id = $1`, current.ID, providers).Scan(&keysOnly); err != nil {
		return fmt.Errorf("checking the account's other ways in: %w", err)
	}
	if keysOnly {
		return ErrKeysOnlyWayIn
	}
	return nil
}
