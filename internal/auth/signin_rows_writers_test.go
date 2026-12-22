package auth

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// How a writer of an account's sign-in rows stays out of a deadlock with a
// plugin uninstall, which deletes identities and then clears the requests and
// sessions that named them (see "Lock order with a plugin uninstall" in
// docs/architecture/external-sign-in.md).
const (
	// Locks the account row, then the account's identities, before it writes
	// requests or sessions.
	identitiesFirst = "account row, then identities, then requests and sessions"
	// One statement on at most one row of one table.
	oneRow = "one row"
	// Writes only sessions that carry no identity, which an uninstall never
	// locks.
	noIdentityRows = "rows that carry no identity"
	// Skips rows another transaction holds; never waits.
	neverWaits = "never waits"
	// Deletes an account created in the same request, before it has any
	// identity, request or session.
	newAccount = "account with no sign-in rows yet"
	// No caller.
	unused = "no caller"
	// Works across accounts: the settings lock, then the sessions in id
	// order. It takes no installation row under the settings lock, and an
	// uninstall takes the settings lock before it touches an identity or a
	// session, so the two serialize on the settings lock. The caller takes
	// every installation row (share, in id order) before the settings lock
	// anyway, so every path keeps one order: installation rows, then the
	// settings lock.
	installationsFirst = "every installation (share), settings lock, then sessions in id order"
)

// The one order between plugin installation rows and the server settings
// lock: installation rows first. A plugin write that guards sign-in
// (plugins.signInGuard) takes its installation row and then the settings
// lock, so a transaction that held the settings lock while it waited for an
// installation row could close a cycle with it. Each function that locks or
// writes installation rows is listed in installationRowLockers with the rule
// that keeps it on that order.
const (
	// Takes the rows before its transaction takes the settings lock, or in
	// a transaction that never takes it.
	beforeSettings = "installation rows before the settings lock, or no settings lock"
	// Writes a row its transaction already locked (lockPluginInstallation)
	// before the settings lock; it never waits for it again.
	alreadyHeld = "a row its transaction locked before the settings lock"
	// Writes a restored database that no server is connected to yet.
	restoredDatabase = "a restored database no server uses yet"
)

// installationRowLockers is every function outside tests holding SQL that
// locks or writes plugin_installations rows, keyed by file and function,
// with the rule that keeps it from taking one after the settings lock. As
// with signInRowWriters, the test checks the list is complete; whoever adds
// or changes a function reads and checks the rule. The key-share lock a
// foreign key takes on the row (an identity or binding insert) conflicts
// here only with a delete, and is not listed.
var installationRowLockers = map[string]string{
	// Group mapping takes the access group lock, but no settings lock.
	"internal/auth/group_mapping_admin.go:SaveGroupMapping": beforeSettings,
	// Provider selection uses FOR SHARE NOWAIT, outside the settings write path.
	"internal/metadata/identify_choice.go:SeriesProviderExclusiveTx": beforeSettings,
	"internal/metadata/identify_choice.go:defaultSeriesProvidersTx":  beforeSettings,
	// CreateRequest takes installation rows in ID order with FOR SHARE NOWAIT
	// and never takes the server settings lock.
	"internal/requests/repository.go:lockSeasonOrderSources": beforeSettings,
	// Every row, share: the switch-off write (LockSwitchWrite), a restore
	// that could turn the switch off (LockPluginInstallationsShared) and a
	// renewal that ends a key session (endKeySessionIfSwitchOff), each
	// before the settings lock. The sweep itself takes none
	// (endKeySessionsTx).
	"internal/auth/app_key_switch.go:lockInstallationsShared": beforeSettings,
	// One row, share: a provider sign-in, a pre-approved device sign-in's
	// collection, and a provider-bound key path (lockChain, before the
	// settings lock); the first two take no settings lock.
	"internal/auth/service.go:lockOAuthIdentity": beforeSettings,
	// One row, no key update: plugin writes, before the bindings guard's
	// settings lock (plugins.signInGuard).
	"internal/plugins/provision_ownership.go:lockPluginInstallation": beforeSettings,
	"internal/plugins/installation.go:updateInstallationRow":         alreadyHeld,
	// Its delete makes the row lock FOR UPDATE, which also waits for the
	// key-share lock an identity insert takes through its foreign key; no
	// transaction that inserts an identity takes the settings lock.
	"internal/plugins/installation.go:deleteOnce": alreadyHeld,
	"internal/plugins/restore.go:putConfigInTx":   alreadyHeld,
	// Provisioning and a runtime configuration write take no settings lock.
	"internal/plugins/provision_apply.go:lockTargetsAndReleaseOwnership": beforeSettings,
	"internal/plugins/provision_apply.go:advanceProvisionRuntime":        beforeSettings,
	"internal/plugins/provision_apply.go:applyValues":                    beforeSettings,
	"internal/plugins/runtime_config.go:compareAndSwapGlobalConfig":      beforeSettings,
	// A key-share lock through a JOIN, in one statement of its own.
	"internal/plugins/event_delivery_store.go:Enqueue": beforeSettings,
	// Key share, in id order, under the request routing lock: its callers
	// (the reinstall rebind and a request server delete) take no settings
	// lock.
	"internal/requests/router_rebind.go:rebindOrphanedIntegrations": beforeSettings,
	"internal/backup/plugin_releases.go:CarryPluginReleases":        restoredDatabase,
	"internal/backup/plugin_releases.go:copyPluginRelease":          restoredDatabase,
	"internal/backup/plugin_releases.go:DisablePlugins":             restoredDatabase,
}

// installationRowLock matches SQL that locks plugin_installations rows
// (FOR SHARE, FOR KEY SHARE, FOR UPDATE, FOR NO KEY UPDATE), from its FROM
// or a JOIN, or updates or deletes them. It reads one string literal at a
// time, so SQL built by concatenating literals or at run time is not seen.
var installationRowLock = regexp.MustCompile(`(?is)\b(?:from|join)\s+(?:"?public"?\.)?"?plugin_installations\b[^;]*\bfor\s+(?:no\s+key\s+update|update|share|key\s+share)\b` +
	`|\b(?:update(?:\s+only)?|delete\s+from(?:\s+only)?)\s+(?:"?public"?\.)?"?plugin_installations\b`)

// signInRowWriters is every statement outside tests that writes
// auth_sessions or device_login_requests, or deletes identities, accounts,
// installations or profiles (whose foreign-key actions write them), keyed by
// file and enclosing function, with the rule that keeps it from deadlocking
// with a plugin uninstall. The test below checks that every writer is listed
// here, not that it keeps the rule named beside it: the rule is for whoever
// adds or changes a writer to read and check.
var signInRowWriters = map[string]string{
	// The uninstall itself: the bindings lock, the installation, then the
	// server-settings lock (sign-in provider guard), then the installation's
	// identities FOR UPDATE NOWAIT in id order (it never waits for one while
	// holding the settings lock; a held identity rolls the attempt back and
	// it retries, then answers busy), then the delete: identities (cascade),
	// then device sign-in requests and sessions (SET NULL).
	"internal/plugins/installation.go:deleteOnce": "the uninstall",

	"internal/auth/admin_users.go:MutateAdminAccountIn":                        identitiesFirst,
	"internal/auth/password_reset.go:revokeSignInsInTransaction":               identitiesFirst,
	"internal/auth/device_login.go:withdrawDeviceSignInApprovalsInTransaction": identitiesFirst,
	"internal/auth/session.go:revokeAsAdmin":                                   identitiesFirst,
	"internal/auth/repository.go:ReplaceTemporaryPassword":                     identitiesFirst,
	"internal/auth/provider_recheck.go:applyAnswer":                            identitiesFirst,
	"internal/auth/identity_repository.go:deleteIdentity":                      identitiesFirst,
	"internal/auth/device_login.go:Approve":                                    identitiesFirst,
	"internal/auth/device_login.go:approveForProfile":                          identitiesFirst,
	"internal/auth/device_login.go:poll":                                       identitiesFirst,
	// Collecting a pre-approved request runs inside poll, after its locks.
	"internal/auth/device_login_preapproval.go:preapprovedSession": identitiesFirst,
	// approvingProviderChain takes the account row and its identities.
	"internal/auth/device_login_preapproval.go:Preapprove": identitiesFirst,
	// App keys: the sessions a key opened carry the identity the key was
	// bound to. deleteIdentity holds that identity before it calls
	// revokeIdentityKeysTx; the other two take the account's identities
	// themselves.
	"internal/auth/app_key_repository.go:endDeviceKeySessions": identitiesFirst,
	// Ending a setup code's session and what is still tied to it ("Not you?
	// Remove it", signing it out, Signed-in sessions or an administrator):
	// every caller takes the account row, then the account's identities,
	// then the sessions in id order (lockTiedSessionsTx).
	"internal/auth/setup_code_ties.go:endTiedSessionsAsOfTx":   identitiesFirst,
	"internal/auth/setup_code_ties.go:endSessionAndTied":       identitiesFirst,
	"internal/auth/app_key_repository.go:revokeAccountKeysTx":  identitiesFirst,
	"internal/auth/app_key_repository.go:revokeIdentityKeysTx": identitiesFirst,
	// Promotion: under the account lock, after revokeAccountKeysTx has taken
	// the account's identities and ended its key sessions.
	// Turning the app key switch off ends every key session on the server.
	"internal/auth/app_key_switch.go:endKeySessionsTx": installationsFirst,

	"internal/auth/session.go:insertSession":                     oneRow,
	"internal/auth/device_login.go:markOpened":                   oneRow,
	"internal/auth/device_login.go:Cancel":                       oneRow,
	"internal/auth/device_login.go:Deny":                         oneRow,
	"internal/auth/device_login.go:withdrawQuickConnectApproval": oneRow,
	"internal/auth/device_login.go:create":                       oneRow,
	"internal/auth/device_login.go:createWithFreshCodes":         oneRow,
	"internal/auth/session.go:Revoke":                            oneRow,
	"internal/auth/session.go:revokeChecked":                     oneRow,
	"internal/auth/session.go:UpdateLastSeen":                    oneRow,
	"internal/auth/session.go:ExtendExpiresAt":                   oneRow,
	// Locks and denies the one pre-approved request it was given.
	"internal/auth/device_login_preapproval.go:revokePreapprovalTx": oneRow,

	// Only sessions without an identity change. The target identity is
	// either newly inserted or locked FOR SHARE when break-glass ends.
	"internal/auth/account_resolution.go:attachLocalSessions": noIdentityRows,
	"internal/auth/owner.go:moveOwnership":                    noIdentityRows,
	"internal/auth/repository.go:endImpersonationsInvolving":  noIdentityRows,

	"internal/auth/session.go:DeleteExpired":      neverWaits,
	"internal/auth/device_login.go:DeleteExpired": neverWaits,

	"internal/auth/user_delete.go:Delete":              newAccount,
	"internal/auth/session.go:RevokeAllByUser":         unused,
	"internal/auth/session.go:RevokeAllByImpersonator": unused,
	// Deleting a profile, and a profile set that no longer lists one: both
	// lock the account row first (lockAccountForProfileDelete, or the set's
	// own lock) and take the identities (LockSignInIdentities) before the
	// profile's row, whose deletion clears the requests approved for it.
	"internal/userstore/pgstore/profiles.go:deleteProfileRowsTx": identitiesFirst,
}

// signInRowWrite matches SQL that writes the tables, allowing a schema and
// any spacing; a table name inside a longer one does not match.
var signInRowWrite = regexp.MustCompile(`(?is)\b(?:update(?:\s+only)?|insert\s+into|delete\s+from(?:\s+only)?)\s+(?:"?public"?\.)?"?(?:auth_sessions|device_login_requests)\b` +
	`|\bdelete\s+from(?:\s+only)?\s+(?:"?public"?\.)?"?(?:plugin_auth_identities|users|plugin_installations|user_profiles)\b`)

// Every writer of an account's sign-in rows is listed in signInRowWriters
// with the rule that keeps it from deadlocking with a plugin uninstall, and
// every function that locks plugin installation rows is listed in
// installationRowLockers with the rule that keeps those rows before the
// settings lock. A new one is added there once it follows one of them.
func TestEverySignInRowWriterKeepsTheLockOrder(t *testing.T) {
	writers := functionsMatching(t, signInRowWrite)
	for _, writer := range slices.Sorted(maps.Keys(writers)) {
		if _, ok := signInRowWriters[writer]; !ok {
			t.Errorf("%s writes login sessions, device sign-in requests or a row whose deletion clears them; lock the account row and then its identities first (lockIdentitiesBeforeSessions) and add it to signInRowWriters with its rule", writer)
		}
	}
	for _, writer := range slices.Sorted(maps.Keys(signInRowWriters)) {
		if !writers[writer] {
			t.Errorf("signInRowWriters lists %s, which no longer writes those rows; remove it", writer)
		}
	}
	lockers := functionsMatching(t, installationRowLock)
	for _, locker := range slices.Sorted(maps.Keys(lockers)) {
		if _, ok := installationRowLockers[locker]; !ok {
			t.Errorf("%s locks or writes plugin installation rows; take them before the settings lock (or in a transaction that never takes it) and add it to installationRowLockers with its rule", locker)
		}
	}
	for _, locker := range slices.Sorted(maps.Keys(installationRowLockers)) {
		if !lockers[locker] {
			t.Errorf("installationRowLockers lists %s, which no longer locks those rows; remove it", locker)
		}
	}
}

// functionsMatching returns, as file:function, every function outside tests
// in internal and cmd holding a string literal re matches.
func functionsMatching(t *testing.T, re *regexp.Regexp) map[string]bool {
	t.Helper()
	root := filepath.Join("..", "..")
	found := map[string]bool{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if name := d.Name(); name == "testdata" || name == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			for _, fn := range functionsWithLiteral(t, path, re) {
				found[filepath.ToSlash(rel)+":"+fn] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return found
}

// functionsWithLiteral returns the functions in path holding a string
// literal that re matches; one outside any function is reported as
// "<package scope>".
func functionsWithLiteral(t *testing.T, path string, re *regexp.Regexp) []string {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !re.Match(src) {
		return nil
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	visit := func(name string, node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if value, err := strconv.Unquote(lit.Value); err == nil && re.MatchString(value) {
				out = append(out, name)
			}
			return true
		})
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			visit(fn.Name.Name, fn)
		} else {
			visit("<package scope>", decl)
		}
	}
	return out
}
