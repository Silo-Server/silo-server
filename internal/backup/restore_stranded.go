package backup

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/demomode"
)

// strandedSentence follows the count of accounts a full restore leaves with
// no way to sign in, and heads their names; the remedy for the restored
// server's switches follows them (auth.WayInRemedy).
const strandedSentence = "have no way to sign in on the restored server:"

// strandedAccounts selects the enabled accounts the restored database
// leaves with no way in under its two switches: no provider identity it can
// sign in with, no password that signs in, and no key that does
// (auth.AccountHasNoWayInSQL, the rule the sign-in switch checks use), with
// $1 auth.local_password_login, $2 the installations whose identities can
// sign people in (auth.SignInProviderInstallations) and $3 the app key
// switch. $4 is the refresh lifetime in seconds. Keys revoked or omitted
// during restore count as gone. A database without the key tables
// (a backup from before them) uses the same rule without keys, and takes no
// $3 or $4. One older still, without the break-glass flag and the identities'
// refusal state (accountColumns false), is read with the rule as it stood
// then: no account break-glass and no provider refusal. The key tables came
// after those columns, and every build that creates them applies the
// earlier migration too, so a database with key tables has the columns.
func strandedAccounts(keyTables, accountColumns bool) string {
	noWayIn := auth.AccountHasNoWayInWithoutKeysSQL("$1", "$2", accountColumns)
	if keyTables {
		noWayIn = auth.AccountHasNoWayInSQL("$3", "$1", "$2", "$4")
	}
	breakGlass := "u.break_glass"
	if !accountColumns {
		breakGlass = "false"
	}
	return `SELECT format('%s (account %s)', coalesce(u.username::text, u.email::text, ''), u.id), ` + breakGlass + `
		FROM users u WHERE u.enabled AND ` + noWayIn + ` ORDER BY u.id`
}

// StrandedAccounts lists by name and id every enabled account the restored
// database leaves with no way to sign in (strandedAccounts), or none, and
// the remedy true for its switches: a password helps only while local
// passwords are on, or for a break-glass administrator.
func (l PGLoader) StrandedAccounts(ctx context.Context, dbURL string) ([]string, string, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	settings, err := settingRows(ctx, conn, []string{config.AuthAppKeySignInSettingKey, config.AuthLocalPasswordLoginSettingKey, config.AuthRefreshTokenExpirySettingKey, demomode.SettingKey})
	if err != nil {
		return nil, "", err
	}
	// As internal/auth reads them: a value that doesn't parse is the
	// default, on, and app keys are off in demo mode (auth.AppKeySwitchOn).
	local, err := strconv.ParseBool(strings.TrimSpace(settings[config.AuthLocalPasswordLoginSettingKey]))
	localOn := err != nil || local
	providers, err := auth.SignInProviderInstallations(ctx, conn)
	if err != nil {
		return nil, "", err
	}
	args := []any{localOn, providers}
	person, err := tableExists(ctx, conn, tableAuthPersonKeys)
	if err != nil {
		return nil, "", err
	}
	device, err := tableExists(ctx, conn, tableAuthDeviceKeys)
	if err != nil {
		return nil, "", err
	}
	if person && device {
		appKeysOn := auth.AppKeySwitchOn(strings.TrimSpace(settings[config.AuthAppKeySignInSettingKey]), settings[demomode.SettingKey])
		age := config.AuthRefreshTokenExpiry(settings[config.AuthRefreshTokenExpirySettingKey])
		args = append(args, appKeysOn, age.Seconds())
	}
	accountColumns, err := hasAccountColumns(ctx, conn)
	if err != nil {
		return nil, "", err
	}
	rows, err := conn.Query(ctx, strandedAccounts(person && device, accountColumns), args...)
	if err != nil {
		return nil, "", err
	}
	type stranded struct {
		Name       string
		BreakGlass bool
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[stranded])
	if err != nil {
		return nil, "", err
	}
	names := make([]string, 0, len(found))
	breakGlass := false
	for _, a := range found {
		names, breakGlass = append(names, a.Name), breakGlass || a.BreakGlass
	}
	return names, auth.WayInRemedy(localOn, breakGlass, len(providers) > 0), nil
}

// hasAccountColumns reports whether the restored database has every column
// the no-way-in rule reads that external sign-in accounts added: the
// break-glass flag and the identities' refusal state. They arrived in one
// migration, so a backup has all of them or none.
func hasAccountColumns(ctx context.Context, conn *pgx.Conn) (bool, error) {
	for table, columns := range map[string][]string{"users": {"break_glass"}, "plugin_auth_identities": {"last_check_status", "pending_refusal"}} {
		for _, column := range columns {
			present, err := columnExists(ctx, conn, "public."+table, column)
			if err != nil || !present {
				return false, err
			}
		}
	}
	return true, nil
}

// reportStranded prints how many accounts StrandedAccounts lists and the
// first maxListedAccounts of them (listNames), or nothing. It changes nothing and
// never fails the restore: an owner fixes each account after Silo starts.
func reportStranded(ctx context.Context, loader DatabaseLoader, dbURL string, out io.Writer) {
	stranded, remedy, err := loader.StrandedAccounts(ctx, dbURL)
	if err != nil {
		_, _ = fmt.Fprintf(out, "Could not list the accounts left with no way to sign in: %v\n", err)
		return
	}
	if len(stranded) > 0 {
		_, _ = fmt.Fprintf(out, "%d accounts %s %s. %s.\n", len(stranded), strandedSentence, listNames(stranded), remedy)
	}
}
