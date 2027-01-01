package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	netmail "net/mail"
	"strings"
	"unicode/utf8"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/demomode"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// AccountResolver turns a provider's answer into a Silo account. It is the
// host half of external sign-in shared by every auth plugin (OIDC, LDAP);
// the order is fixed (docs/architecture/external-sign-in.md):
//
//  1. an identity already linked to (installation, subject) signs in its
//     account;
//  2. a linking flow started from a signed-in session links the identity to
//     that account;
//  3. with email auto-match on and the email explicitly verified, the
//     unlinked ordinary (role user) account holding that email is linked;
//  4. with account creation on, a new account is created;
//  5. otherwise the sign-in is refused (ErrAccountRequired).
//
// Each resolution runs in one transaction under a per-identity advisory
// lock, so concurrent first sign-ins on any node create one account.
type AccountResolver struct {
	pool     *pgxpool.Pool
	accounts *AccountProvisioner
	// onSessionsRevoked runs after commit for an account whose login
	// sessions a role change or a provider re-check revoked, so every
	// replica drops cached compatibility sessions.
	onSessionsRevoked func(context.Context, int)
	// cipher encrypts the plugins' refresh_state at rest; nil stores none.
	cipher *secret.Cipher
	// demo reads demo.enabled (the shared demomode.Setting in production);
	// nil means demo mode cannot be on.
	demo demomode.Reader
	// onScopeChanged runs after commit for accounts a provider's group rules
	// moved to another access group; nil skips it.
	onScopeChanged func(context.Context, []int)
}

// WithScopeChangedNotifier makes the resolver, and the re-checks that use
// it, report accounts that provider group rules moved to another access
// group, so per-account caches such as recommendations drop their scope.
func (r *AccountResolver) WithScopeChangedNotifier(notify func(context.Context, []int)) *AccountResolver {
	r.onScopeChanged = notify
	return r
}

// NewAccountResolver builds the resolver. accounts provisions new accounts
// with their default profile; onSessionsRevoked may be nil.
func NewAccountResolver(pool *pgxpool.Pool, accounts *AccountProvisioner, onSessionsRevoked func(context.Context, int)) *AccountResolver {
	return &AccountResolver{pool: pool, accounts: accounts, onSessionsRevoked: onSessionsRevoked}
}

// WithSecretCipher makes the resolver store the plugins' refresh_state
// (encrypted with c) for the provider re-check.
func (r *AccountResolver) WithSecretCipher(c *secret.Cipher) *AccountResolver {
	r.cipher = c
	return r
}

// WithDemoSettings makes the resolver enforce demo mode as read through
// demo: no identity is attached to an account that is not an administrator
// while it is on.
func (r *AccountResolver) WithDemoSettings(demo demomode.Reader) *AccountResolver {
	r.demo = demo
	return r
}

// demoState is demo mode as read before a resolution's transaction, so a
// failed read cannot abort it.
type demoState struct {
	on  bool
	err error
}

// knownOff reports that demo mode is known to be off. A setting this process
// has never read (err) is not known off.
func (d demoState) knownOff() bool {
	return d.err == nil && !d.on
}

func (r *AccountResolver) readDemo(ctx context.Context) demoState {
	if r.demo == nil {
		return demoState{}
	}
	value, err := r.demo.Get(ctx, demomode.SettingKey)
	return demoState{on: value == demomode.OnValue, err: err}
}

// ResolveInput is one sign-in to resolve.
type ResolveInput struct {
	InstallationID int
	// AutoProvision is the binding's account-creation switch.
	AutoProvision bool
	// Network: the installation is a network provider, whose identity
	// defers to the account's primary provider (primaryAuthority).
	Network  bool
	Identity ExternalIdentity
	// LinkingUserID is the signed-in account a linking flow links to; 0 for
	// an ordinary sign-in.
	LinkingUserID int
	// LinkGeneration is the generation of the account's second factors when
	// the browser flow that links started; nil for a link made within one
	// request of the account's own session.
	LinkGeneration *int64
	// AnswerFence is the value takeAnswerFence answered before the provider
	// was asked. The answer is not applied to a linked identity that holds a
	// later answer (errStaleProviderAnswer). 0 skips the check, for callers
	// that hold no answer a re-check could be newer than.
	AnswerFence int64
}

// ErrLinkingFlowEnded refuses a linking flow that started before the
// account's two-step sign-in was turned on or off or its factors changed.
var ErrLinkingFlowEnded = errors.New("two-step sign-in changed since the linking flow started")

// errStaleProviderAnswer refuses a sign-in whose provider answer may be older
// than an answer already recorded for the identity: a re-check that asked
// after the sign-in did, and demoted or refused the account, must not be
// undone by it. The person signs in again and the provider answers afresh.
var errStaleProviderAnswer = fmt.Errorf("%w: a newer answer about the identity was recorded while the provider answered this sign-in", ErrProviderUnavailable)

// answerSeq is the one global sequence that orders provider answers about
// identities across API servers (plugin_auth_identities.answer_seq).
const answerSeq = `nextval('plugin_auth_identity_answer_seq')`

// takeAnswerFence takes the next answer sequence value, before a sign-in asks
// its provider. Every re-check answer recorded for an identity afterwards
// holds a later value, so resolution can tell that the sign-in's answer may
// be the older one.
func takeAnswerFence(ctx context.Context, db rowQuerier) (int64, error) {
	var fence int64
	if err := db.QueryRow(ctx, `SELECT `+answerSeq).Scan(&fence); err != nil {
		return 0, fmt.Errorf("taking the provider answer fence: %w", err)
	}
	return fence, nil
}

// resolution collects what one transaction did, reported after commit.
type resolution struct {
	user *models.User
	// identityID is the identity the sign-in resolved through.
	identityID     int64
	sessionsRevoke bool
	// scopeChanged: a provider rule moved the account to another access
	// group, which changes the libraries it can see.
	scopeChanged bool
	// created: the sign-in created the account (createAccount).
	created bool
	// createdInFallback: the sign-in created the account in the group
	// mapping's fallback group.
	createdInFallback bool
	audit             []auditEvent
	// demo is demo mode as read before the transaction.
	demo demoState
}

type auditEvent struct {
	event string
	attrs []any
}

// Resolve finds, links or creates the account for in and applies the
// provider's managed role. It also answers the identity the sign-in went
// through, which the login session it opens carries. The plugin's
// refresh_state is stored on that identity in the same transaction.
func (r *AccountResolver) Resolve(ctx context.Context, in ResolveInput) (*models.User, int64, error) {
	if r == nil || r.pool == nil {
		return nil, 0, ErrProviderUnavailable
	}
	var result resolution
	demo := r.readDemo(ctx)
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		result = resolution{demo: demo}
		if err := r.resolve(ctx, tx, in, &result); err != nil {
			return err
		}
		if result.identityID == 0 {
			return nil
		}
		if err := recordGroupMembership(ctx, tx, result.identityID, in.Identity.GroupMembership, in.AnswerFence); err != nil {
			return err
		}
		return r.storeRefreshState(ctx, tx, result.identityID, in.Identity.RefreshState)
	})
	if err != nil {
		return nil, 0, err
	}
	for _, event := range result.audit {
		auditAuthEvent(ctx, event.event, event.attrs...)
	}
	if result.sessionsRevoke {
		RunSessionCleanup(ctx, result.user.ID, r.onSessionsRevoked)
	}
	if result.scopeChanged && r.onScopeChanged != nil {
		r.onScopeChanged(ctx, []int{result.user.ID})
	}
	return result.user, result.identityID, nil
}

func (r *AccountResolver) resolve(ctx context.Context, tx pgx.Tx, in ResolveInput, out *resolution) error {
	identity := in.Identity
	if err := lockExternalSubject(ctx, tx, in.InstallationID, identity.Subject); err != nil {
		return err
	}
	// Before any account row, as every account-group writer does: the
	// provider's group rules may move the account (syncProviderAccessGroup).
	if err := lockAccessGroups(ctx, tx); err != nil {
		return err
	}
	linked, err := identityBySubject(ctx, tx, in.InstallationID, identity.Subject)
	if err != nil && !errors.Is(err, ErrIdentityNotFound) {
		return err
	}

	// 1. Identity already linked.
	if linked != nil {
		if in.LinkingUserID != 0 {
			if linked.UserID != in.LinkingUserID {
				return ErrIdentityLinkedElsewhere
			}
			// A linking flow for the identity the account already holds.
			return ErrAccountAlreadyLinked
		}
		if in.AnswerFence != 0 {
			// The subject lock is held, so a re-check that asked the provider
			// has committed its answer or has not asked yet.
			var stale bool
			if err := tx.QueryRow(ctx, `SELECT answer_seq > $2 FROM plugin_auth_identities WHERE id = $1`,
				linked.ID, in.AnswerFence).Scan(&stale); err != nil {
				return fmt.Errorf("reading the identity's latest provider answer: %w", err)
			}
			if stale {
				slog.WarnContext(ctx, "sign-in refused: a newer provider answer about the identity was recorded while the provider answered it",
					"component", "auth", auditInstallationID, in.InstallationID, auditUserID, linked.UserID)
				return errStaleProviderAnswer
			}
		}
		user, err := lockUser(ctx, tx, linked.UserID)
		if err != nil {
			return err
		}
		if !user.Enabled {
			return ErrUserDisabled
		}
		if err := recordIdentitySignIn(ctx, tx, linked.ID, identity); err != nil {
			return err
		}
		out.identityID = linked.ID
		return r.finish(ctx, tx, in, user, out)
	}

	// 2. Linking flow in progress.
	if in.LinkingUserID != 0 {
		user, err := lockUser(ctx, tx, in.LinkingUserID)
		if err != nil {
			if IsNotFound(err) {
				return ErrNotPermitted
			}
			return err
		}
		if !user.Enabled {
			return ErrUserDisabled
		}
		// Demo visitors share one account that is not an administrator, so
		// none may change how it signs in, even through a flow started
		// before demo mode was turned on. A setting this process has never
		// read fails the link.
		if user.Role != models.RoleAdmin {
			if out.demo.err != nil {
				return out.demo.err
			}
			if out.demo.on {
				return ErrDemoRestricted
			}
		}
		// A browser flow comes back from the provider with no session. It
		// was started with a fresh second step (OAuthHandler.IssueLinkTicket)
		// for the account as it was then.
		if in.LinkGeneration != nil {
			state, err := readSecondFactorState(ctx, tx, user.ID)
			if err != nil {
				return err
			}
			if state.generation != *in.LinkGeneration {
				return ErrLinkingFlowEnded
			}
		}
		if in.LinkGeneration == nil || requestClaims(ctx) != nil {
			if err := requireFreshSecondFactor(ctx, tx, user.ID); err != nil {
				return err
			}
		}
		linked, err := linkIdentityTx(ctx, tx, user, in.InstallationID, identity, true, true)
		if err != nil {
			return err
		}
		out.identityID = linked.ID
		out.audit = append(out.audit, auditEvent{"identity_linked", []any{
			auditInstallationID, in.InstallationID, auditUserID, user.ID, "method", "linking"}})
		return r.finish(ctx, tx, in, user, out)
	}

	// 3. Email auto-match (admin opt-in, verified email only). Only ordinary
	// accounts match: an email the provider asserts must never hand it the
	// Owner, an admin, a break-glass account or one with two-step sign-in,
	// which an administrator links explicitly. Any other holder of the email falls through to
	// creation, which refuses with email_in_use.
	//
	// Silo never verified the account's email (registration and profile
	// edits store what was typed), so whoever set it may hold the account's
	// credentials. Nobody re-authenticated as that account here, so every
	// credential the provider did not vouch for ends with the link: login
	// and Audiobookshelf sessions, device approvals and API keys.
	if identity.Email != "" && identity.emailVerified() {
		autoMatch, err := emailAutoMatchEnabled(ctx, tx)
		if err != nil {
			return err
		}
		// Every account matching could reach is not an administrator, and
		// on a demo server visitors share one of them: there matching
		// applies to no account, as when it is off. A setting this process
		// has never read matches nothing.
		autoMatch = autoMatch && out.demo.knownOff()
		if autoMatch {
			user, err := scanUser(tx.QueryRow(ctx, `SELECT `+allColumns+` FROM users
				WHERE email = $1 AND `+emailMatchCandidateSQL("users")+` FOR UPDATE`, NormalizeEmail(identity.Email)))
			if err != nil && !IsNotFound(err) {
				return err
			}
			if user != nil {
				// The statement above may have waited for the account while
				// its two-step sign-in was turned on, which it does not see.
				user, err = scanUser(tx.QueryRow(ctx, `SELECT `+allColumns+` FROM users
					WHERE id = $1 AND `+emailMatchCandidateSQL("users"), user.ID))
				if err != nil && !IsNotFound(err) {
					return err
				}
			}
			if user != nil {
				alreadyLinked, err := accountHasIdentityAt(ctx, tx, user.ID, in.InstallationID)
				if err != nil {
					return err
				}
				if !alreadyLinked {
					if !user.Enabled {
						return ErrUserDisabled
					}
					linked, err := linkIdentityTx(ctx, tx, user, in.InstallationID, identity, true, false)
					if err != nil {
						return err
					}
					// Whoever held the account before the match may hold its
					// app keys too. Keys before sessions, the order every
					// sweep takes (revokeAccountKeysTx).
					if _, err := revokeAccountKeysTx(ctx, tx, user.ID); err != nil {
						return err
					}
					if err := RevokeSignInsInTransaction(ctx, tx, user.ID); err != nil {
						return err
					}
					keys, err := deleteAPIKeys(ctx, tx, user.ID)
					if err != nil {
						return err
					}
					out.sessionsRevoke = true
					out.identityID = linked.ID
					out.audit = append(out.audit, auditEvent{"identity_linked", []any{
						auditInstallationID, in.InstallationID, auditUserID, user.ID, "method", "email_match",
						"credentials_revoked", true, "api_keys", keys}})
					return r.finish(ctx, tx, in, user, out)
				}
			}
		}
	}

	// 4. Account creation.
	if !in.AutoProvision {
		return ErrAccountRequired
	}
	user, identityID, err := r.createAccount(ctx, tx, in, out)
	if err != nil {
		return err
	}
	out.identityID = identityID
	out.audit = append(out.audit, auditEvent{"account_created", []any{
		auditInstallationID, in.InstallationID, auditUserID, user.ID, auditUsername, user.Username, auditRole, user.Role}})
	// The provider created the account, so its rules own the access group
	// until an administrator pins it.
	if _, err := tx.Exec(ctx, `UPDATE users SET access_group_pinned = false WHERE id = $1`, user.ID); err != nil {
		return fmt.Errorf("handing the access group to the provider: %w", err)
	}
	out.user = r.syncAccessGroup(ctx, tx, in, user, out)
	return nil
}

// finish applies the managed role and records the account the sign-in
// resolved to. A network identity (in.Network) of an account that also has a
// primary provider identity (primaryAuthority) leaves the role to that
// provider, and cannot sign in while that provider refuses the account.
func (r *AccountResolver) finish(ctx context.Context, tx pgx.Tx, in ResolveInput, user *models.User, out *resolution) error {
	managed := in.Identity.ManagedRole
	if in.Network {
		authority, err := primaryAuthorityOf(ctx, tx, user.ID, in.InstallationID)
		if err != nil {
			return err
		}
		if authority.refused {
			return ErrNotPermitted
		}
		if authority.defers {
			managed = pluginv1.AuthManagedRole_AUTH_MANAGED_ROLE_UNSPECIFIED
		}
	}
	synced, event, err := syncManagedRole(ctx, tx, user, managed)
	if err != nil {
		return err
	}
	if event != nil {
		event.attrs = append(event.attrs, auditInstallationID, in.InstallationID)
		out.audit = append(out.audit, *event)
	}
	if synced != nil {
		out.sessionsRevoke = true
		user = synced
	}
	out.user = r.syncAccessGroup(ctx, tx, in, user, out)
	return nil
}

// syncAccessGroup applies the provider's group rules after the role sync,
// so a provider demotion to user is placed in the same transaction. It
// returns the account as it now stands.
func (r *AccountResolver) syncAccessGroup(ctx context.Context, tx pgx.Tx, in ResolveInput, user *models.User, out *resolution) *models.User {
	synced, event, _ := syncProviderAccessGroup(ctx, tx, user, groupSyncInput{
		InstallationID: in.InstallationID, IdentityID: out.identityID,
		Fresh: in.Identity.GroupMembership, FreshSeq: in.AnswerFence, Method: "sign_in",
		Created: out.created, CreatedInFallback: out.createdInFallback})
	if event != nil {
		out.audit = append(out.audit, *event)
	}
	if synced == nil {
		return user
	}
	out.scopeChanged = true
	return synced
}

// emailMatchCandidateSQL is the SQL test that the users row named by alias
// is an account email auto-match may link: an ordinary account, never the
// Owner, an admin, a break-glass account, or one with two-step sign-in, which
// a matching email must not open.
func emailMatchCandidateSQL(alias string) string {
	return alias + `.role = 'user' AND NOT ` + alias + `.is_owner AND NOT ` + alias + `.break_glass
		AND NOT EXISTS (SELECT 1 FROM auth_second_factor_accounts sf WHERE sf.user_id = ` + alias + `.id AND sf.enrolled)`
}

func lockUser(ctx context.Context, tx rowQuerier, id int) (*models.User, error) {
	return scanUser(tx.QueryRow(ctx, `SELECT `+allColumns+` FROM users WHERE id = $1 FOR UPDATE`, id))
}

// linkIdentityTx links identity to user. An account holds at most one
// identity per installation, and an identity belongs to one account. Linking
// turns the account's local password off unless it is a break-glass account
// or the installation is a network provider: a network identity is an extra
// way in, so the password keeps working where the overlay does not reach,
// while the provider vouches for the person (networkRefused).
// attachSessions moves the account's open local sessions under the identity,
// for a link the account's holder made (self-service or an administrator);
// email auto-match revokes them instead. A break-glass account and a network
// link keep them local: password sessions stay password sessions.
func linkIdentityTx(ctx context.Context, tx pgx.Tx, user *models.User, installationID int, identity ExternalIdentity, signedIn, attachSessions bool) (*LinkedIdentity, error) {
	existing, err := identityBySubject(ctx, tx, installationID, identity.Subject)
	switch {
	case err == nil && existing.UserID != user.ID:
		return nil, ErrIdentityLinkedElsewhere
	case err == nil:
		return nil, ErrAccountAlreadyLinked
	case !errors.Is(err, ErrIdentityNotFound):
		return nil, err
	}
	alreadyLinked, err := accountHasIdentityAt(ctx, tx, user.ID, installationID)
	if err != nil {
		return nil, err
	}
	if alreadyLinked {
		return nil, ErrAccountAlreadyLinked
	}
	linked, err := insertIdentity(ctx, tx, user.ID, installationID, identity, signedIn, attachSessions)
	if err != nil {
		if isDuplicateKeyError(err) {
			return nil, ErrIdentityLinkedElsewhere
		}
		return nil, err
	}
	network, err := installationIsNetwork(ctx, tx, installationID)
	if err != nil {
		return nil, err
	}
	keepsPassword := user.BreakGlass || network
	if user.LocalPasswordLoginEnabled && !keepsPassword {
		if _, err := tx.Exec(ctx, `UPDATE users SET local_password_login_enabled = false, updated_at = NOW() WHERE id = $1`, user.ID); err != nil {
			return nil, fmt.Errorf("turning off local password sign-in: %w", err)
		}
		user.LocalPasswordLoginEnabled = false
	}
	if attachSessions && !keepsPassword {
		if err := attachLocalSessions(ctx, tx, user.ID, linked.ID); err != nil {
			return nil, err
		}
		// Its app keys too: a key enrolled from a password session would
		// otherwise keep opening sessions the provider never re-checks.
		if err := bindAccountKeysToIdentity(ctx, tx, user.ID, linked.ID); err != nil {
			return nil, err
		}
	}
	return linked, nil
}

// When the provider takes over password sign-in, its rechecks also cover
// open local sessions. Preserve the age of any prior provider chain.
func attachLocalSessions(ctx context.Context, tx pgx.Tx, userID int, identityID int64) error {
	if _, err := tx.Exec(ctx, `UPDATE auth_sessions SET identity_id = $1, provider_since = COALESCE(provider_since, created_at)
		WHERE user_id = $2 AND identity_id IS NULL AND impersonator_user_id IS NULL
			AND revoked_at IS NULL AND expires_at > NOW()`, identityID, userID); err != nil {
		return fmt.Errorf("attaching sessions to the identity: %w", err)
	}
	return nil
}

// Audit record keys and demotion refusal reasons.
const (
	auditInstallationID = "installation_id"
	auditUserID         = "user_id"
	auditCheckStatus    = "status"
	auditRole           = "role"
	auditUsername       = "username"

	demotionReasonOwner      = "owner"
	demotionReasonBreakGlass = "break_glass"
	demotionReasonLastAdmin  = "last_admin"

	// fallbackUsername names a new account when the provider gave nothing
	// usable.
	fallbackUsername = "user"
)

// newAccountGroup is the access group a provider creates an account with,
// nil for the server default. While the provider's rules place accounts, a
// new user account starts in their fallback group, the floor every rule
// grants upward from, so a first group sync that fails or waits for a source
// change leaves it there and not in the server default. The read takes no
// share lock: two first sign-ins holding one would deadlock when each binds
// the rules' source (applyProviderAccessGroup). That sync re-reads the
// mapping under the lock and moves the account to the current fallback
// group if the rules stopped assigning meanwhile.
func newAccountGroup(ctx context.Context, tx pgx.Tx, installationID int, role string) (*int64, error) {
	if role != models.RoleUser {
		return nil, nil
	}
	m, err := loadGroupMapping(ctx, tx, installationID, false)
	if err != nil || !m.assigns() {
		return nil, err
	}
	return &m.FallbackGroupID, nil
}

// maxUsernameAttempts bounds the suffixes tried for a new username.
const maxUsernameAttempts = 50

func (r *AccountResolver) createAccount(ctx context.Context, tx pgx.Tx, in ResolveInput, out *resolution) (*models.User, int64, error) {
	pending, err := claimSetupBoundary(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	if pending {
		return nil, 0, ErrAccountRequired
	}
	identity := in.Identity
	email := normalizedProviderEmail(identity.Email)
	if email != "" {
		taken, err := loginIdentifierTaken(ctx, tx, email)
		if err != nil {
			return nil, 0, err
		}
		if taken {
			return nil, 0, ErrEmailInUse
		}
	}
	role := models.RoleUser
	if identity.ManagedRole == pluginv1.AuthManagedRole_AUTH_MANAGED_ROLE_ADMIN {
		role = models.RoleAdmin
	}
	accessGroupID, err := newAccountGroup(ctx, tx, in.InstallationID, role)
	if err != nil {
		return nil, 0, err
	}
	out.created, out.createdInFallback = true, accessGroupID != nil
	password, err := randomPluginOnlyPassword()
	if err != nil {
		return nil, 0, fmt.Errorf("generate plugin-only password: %w", err)
	}
	localPasswordLogin := false
	base := usernameBase(identity)
	profileName := defaultProfileName(identity)
	withProfile := r.accounts != nil && r.accounts.SupportsTransactionalProfiles()
	if !withProfile {
		slog.WarnContext(ctx, "profile store cannot join account creation; creating the account without a profile",
			"component", "auth", auditInstallationID, in.InstallationID)
	}

	for attempt := 0; attempt < maxUsernameAttempts; attempt++ {
		username := base
		if attempt > 0 {
			username = fmt.Sprintf("%s_%d", base, attempt+1)
		}
		taken, err := loginIdentifierTaken(ctx, tx, username)
		if err != nil {
			return nil, 0, err
		}
		if taken {
			continue
		}
		accountEmail := email
		if accountEmail == "" {
			// Silo accounts need a unique email. A provider that sends none
			// gets a reserved, undeliverable placeholder.
			accountEmail = fmt.Sprintf("%s@plugin-%d.invalid", username, in.InstallationID)
		}
		input := CreateAccountInput{
			User: models.CreateUserInput{
				Email:                     accountEmail,
				Username:                  username,
				Password:                  password,
				LocalPasswordLoginEnabled: &localPasswordLogin,
				Role:                      role,
				AccessGroupID:             accessGroupID,
			},
			DefaultProfile: DefaultProfileOptions{Enabled: withProfile, Name: profileName},
		}
		// A savepoint keeps a lost race on the username from aborting the
		// whole transaction.
		savepoint, err := tx.Begin(ctx)
		if err != nil {
			return nil, 0, err
		}
		var user *models.User
		if r.accounts != nil {
			user, err = r.accounts.CreateAccountInTransaction(ctx, savepoint, input)
		} else {
			user, err = createUser(ctx, savepoint, input.User)
		}
		if err != nil {
			_ = savepoint.Rollback(ctx)
			if IsDuplicate(err) {
				if email != "" {
					if taken, takenErr := loginIdentifierTaken(ctx, tx, email); takenErr == nil && taken {
						return nil, 0, ErrEmailInUse
					}
				}
				continue
			}
			return nil, 0, fmt.Errorf("creating account: %w", err)
		}
		if err := savepoint.Commit(ctx); err != nil {
			return nil, 0, err
		}
		linked, err := insertIdentity(ctx, tx, user.ID, in.InstallationID, identity, true, false)
		if err != nil {
			return nil, 0, err
		}
		return user, linked.ID, nil
	}
	return nil, 0, fmt.Errorf("creating account: no free username for %q", base)
}

// loginIdentifierTaken reports whether any account uses value as its
// username or email. Sign-in treats both columns as one identity space.
func loginIdentifierTaken(ctx context.Context, tx pgx.Tx, value string) (bool, error) {
	var taken bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE username = $1 OR email = $1)`, value).Scan(&taken)
	if err != nil {
		return false, fmt.Errorf("checking login identifier: %w", err)
	}
	return taken, nil
}

func normalizedProviderEmail(email string) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return ""
	}
	parsed, err := netmail.ParseAddress(email)
	if err != nil || parsed.Address != email {
		return ""
	}
	return NormalizeEmail(email)
}

// maxGeneratedUsername keeps generated names readable; suffixes add a few
// characters.
const maxGeneratedUsername = 64

// usernameBase picks the new account's username: the provider's username,
// else the email's local part, else the subject, sanitized. A provider
// username with an @ (a Kanidm SPN, an Entra or AD user principal name)
// contributes the part before it, since the sanitizer would otherwise glue
// the domain on. Never matched against existing accounts: it only names a
// new one.
func usernameBase(identity ExternalIdentity) string {
	username, _, _ := strings.Cut(identity.Username, "@")
	candidates := []string{username}
	if local, _, ok := strings.Cut(identity.Email, "@"); ok {
		candidates = append(candidates, local)
	}
	subject := identity.Subject
	if i := strings.LastIndex(subject, "|"); i >= 0 {
		subject = subject[i+1:]
	}
	candidates = append(candidates, subject)
	for _, candidate := range candidates {
		if base := sanitizeUsername(candidate); base != "" {
			return truncateRunes(base, maxGeneratedUsername)
		}
	}
	return fallbackUsername
}

func defaultProfileName(identity ExternalIdentity) string {
	name := firstNonEmpty(identity.DisplayName, identity.Username)
	if name == "" {
		name = usernameBase(identity)
	}
	return truncateRunes(name, 100)
}

func truncateRunes(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:limit]))
}

// adminRoleLock serializes demotions so two concurrent sign-ins cannot each
// demote one of the last two enabled admins.
const adminRoleLock = "silo:auth:admin-role"

// syncManagedRole applies the provider's managed role to user in tx. It
// returns the updated account when the role changed (its login sessions are
// revoked in tx, as an administrator's promotion does) and the audit event
// for any change or skipped demotion. ADMIN promotes, USER demotes, anything
// else leaves the role alone. The Owner, break-glass accounts and the last
// enabled admin are never demoted.
func syncManagedRole(ctx context.Context, tx pgx.Tx, user *models.User, managed pluginv1.AuthManagedRole) (*models.User, *auditEvent, error) {
	var target string
	switch managed {
	case pluginv1.AuthManagedRole_AUTH_MANAGED_ROLE_ADMIN:
		target = models.RoleAdmin
	case pluginv1.AuthManagedRole_AUTH_MANAGED_ROLE_USER:
		target = models.RoleUser
	default:
		return nil, nil, nil
	}
	if user.Role == target {
		return nil, nil, nil
	}
	if target == models.RoleUser {
		if reason, err := demotionBlocked(ctx, tx, user); err != nil || reason != "" {
			if reason != "" {
				slog.WarnContext(ctx, "provider asked to demote an admin; kept the admin role", "component", "auth",
					auditUserID, user.ID, "reason", reason)
				return nil, &auditEvent{"role_change_skipped", []any{auditUserID, user.ID, "old_role", user.Role, "new_role", target, "reason", reason}}, nil
			}
			return nil, nil, err
		}
	}
	if err := updateUser(ctx, tx, user.ID, models.UpdateUserInput{Role: &target}, nil); err != nil {
		return nil, nil, fmt.Errorf("applying provider role: %w", err)
	}
	if err := RevokeSignInsInTransaction(ctx, tx, user.ID); err != nil {
		return nil, nil, err
	}
	updated, err := userByID(ctx, tx, user.ID)
	if err != nil {
		return nil, nil, err
	}
	return updated, &auditEvent{"role_changed", []any{auditUserID, user.ID, "old_role", user.Role, "new_role", target}}, nil
}

// demotionBlocked names why user must keep the admin role, or "" when a
// demotion may proceed.
func demotionBlocked(ctx context.Context, tx pgx.Tx, user *models.User) (string, error) {
	switch {
	case user.IsOwner:
		return demotionReasonOwner, nil
	case user.BreakGlass && user.HasLocalPassword():
		// Break-glass exists for local recovery; an account that cannot use
		// its password gets no immunity from it.
		return demotionReasonBreakGlass, nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, adminRoleLock); err != nil {
		return "", fmt.Errorf("acquiring admin role lock: %w", err)
	}
	var others int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE role = 'admin' AND enabled AND id <> $1`, user.ID).Scan(&others); err != nil {
		return "", fmt.Errorf("counting admins: %w", err)
	}
	if others == 0 {
		return demotionReasonLastAdmin, nil
	}
	return "", nil
}

// auditAuthEvent writes one external sign-in audit record to the
// operational log (component auth, audit_event set), which administrators
// read and filter in the admin log views.
func auditAuthEvent(ctx context.Context, event string, attrs ...any) {
	args := append([]any{"component", "auth", "audit_event", event}, attrs...)
	slog.InfoContext(ctx, "auth audit", args...)
}
