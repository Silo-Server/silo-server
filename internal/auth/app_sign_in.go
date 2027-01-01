package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Signing an app in on this server's own page in the system browser
// (docs/architecture/two-step-sign-in.md, "Apps that sign in through the
// browser"). Apps from before two-step sign-in can open a browser sign-in but
// cannot ask for a second step, so the page asks for the password and the
// code. It uses the
// native handshake of the OAuth providers (parked starts, start origin, PKCE,
// app redirect, completion codes) with no plugin and no identity behind it.

const (
	// AppSignInProviderID names the page in provider discovery.
	AppSignInProviderID = "silo-browser"
	// AppSignInProviderName completes the apps' "Sign in with ..." button and
	// the televisions' "If you sign in with ..., use your phone" hint.
	AppSignInProviderName = "your browser"

	// appSignInSegment takes the place of an installation ID in the native
	// start path. Released Apple and Android apps open no other shape.
	appSignInSegment = "silo"
	// appSignInPagePath is the web page the start opens.
	appSignInPagePath = "/login/app"
	// appSignInCookiePath, below the API prefix, holds every operation the
	// page calls.
	appSignInCookiePath = "/auth/app-sign-in"

	appSignInTTL = 10 * time.Minute

	secondFactorPurposeAppSignIn = "app_sign_in"

	// oauthReasonCanceled is the error an app gets when the person stopped on
	// the page. Released apps show their general sign-in failure for it.
	oauthReasonCanceled = "canceled"
)

var (
	// ErrAppSignInGone: the sign-in page's flow is unknown, used or expired,
	// or was started in another browser.
	ErrAppSignInGone = errors.New("the app sign-in is no longer open")
	// ErrAppSignInSession: the browser's session cannot sign an app in, so
	// the person signs in on the page instead.
	ErrAppSignInSession = errors.New("this session cannot sign an app in")
)

// AppSignInStartPath is the native start of the server's own sign-in page
// below the server base.
func AppSignInStartPath(prefix string) string {
	return prefix + "/auth/oauth/" + appSignInSegment + "/native/start"
}

// AppSignInFlow names an open sign-in page: the ID in its address and the
// value of the cookie the start set in its browser.
type AppSignInFlow struct {
	ID     string
	Binder string
}

// AppSignInPage is what the page shows before anyone signs in.
type AppSignInPage struct {
	ServerName string
	// ChooseAccount: the app asked for another account, so the page does not
	// offer the one this browser is signed in with.
	ChooseAccount bool
	ExpiresAt     time.Time
}

// AppSignInCookieName is the name of the cookie of the flow with this ID.
func AppSignInCookieName(flowID string) string { return OAuthBinderCookieName(flowID) }

// openAppSignIn opens the page for a checked start on the public origin.
func (h *OAuthHandler) openAppSignIn(w http.ResponseWriter, r *http.Request, req OAuthStartRequest) {
	id, binder, err := h.deps.AppSignIns.open(r.Context(), req)
	if err != nil {
		h.writeStartFailure(w, r, req, &OAuthHandshakeError{Status: http.StatusInternalServerError, Message: "app sign-in could not start"})
		return
	}
	http.SetCookie(w, oauthBinderCookie(id, binder, h.PublicURL(req.Prefix+appSignInCookiePath, nil), int(appSignInTTL/time.Second)))
	http.Redirect(w, r, h.PublicURL(appSignInPagePath, url.Values{OAuthNativeFlowParameter: {id}}), http.StatusFound)
}

// AppSignIns runs the server's own sign-in page for apps.
type AppSignIns struct {
	service *Service
	factors *SecondFactors
	oauth   *OAuthHandler
}

// NewAppSignIns connects the page to the OAuth handler whose native handshake
// it uses.
func NewAppSignIns(service *Service, factors *SecondFactors, oauth *OAuthHandler) *AppSignIns {
	a := &AppSignIns{service: service, factors: factors, oauth: oauth}
	oauth.deps.AppSignIns = a
	return a
}

// Available reports whether the page can work, whether or not anyone needs it:
// apps come back to the server's public URL, and the page asks for a password.
func (a *AppSignIns) Available(ctx context.Context) (bool, error) {
	if !a.oauth.NativeSignInAvailable() {
		return false, nil
	}
	if providers, _ := a.service.registeredProviders(); slices.ContainsFunc(providers, func(p RegisteredProvider) bool {
		return p.Info.Mode == ProviderModeCredentials && p.Info.ID != LocalProviderID
	}) {
		return true, nil
	}
	return a.service.users.LocalPasswordLoginAllowed(ctx)
}

// Offered reports whether provider discovery lists the page: the server has a
// public URL and at least one account needs a second step. Every other
// account signs in to the apps with its password as before, and the entry
// would only add a button to every sign-in screen.
func (a *AppSignIns) Offered(ctx context.Context) (bool, error) {
	if !a.oauth.NativeSignInAvailable() {
		return false, nil
	}
	var enrolled bool
	if err := a.service.sessions.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM auth_second_factor_accounts WHERE enrolled)`).Scan(&enrolled); err != nil {
		return false, fmt.Errorf("checking for accounts with two-step sign-in: %w", err)
	}
	return enrolled, nil
}

// open stores a flow for a checked start and answers its ID and the value of
// its browser cookie.
func (a *AppSignIns) open(ctx context.Context, req OAuthStartRequest) (id, binder string, err error) {
	if id, err = randomHex(32); err != nil {
		return "", "", err
	}
	binder, binderHash, err := newOAuthBinder()
	if err != nil {
		return "", "", err
	}
	if _, err := a.service.sessions.pool.Exec(ctx, `INSERT INTO auth_app_sign_ins
			(flow_hash, browser_hash, code_challenge, app_state, start_origin, choose_account, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp() + make_interval(secs => $7))`,
		oauthCompletionCodeHash(id), binderHash, req.CodeChallenge, req.AppState, req.startOrigin,
		req.Prompt == OIDCPromptSelectAccount, appSignInTTL.Seconds()); err != nil {
		return "", "", fmt.Errorf("storing the app sign-in: %w", err)
	}
	return id, binder, nil
}

// appSignIn is a stored flow.
type appSignIn struct {
	codeChallenge string
	appState      string
	startOrigin   string
	chooseAccount bool
	expiresAt     time.Time
}

const (
	appSignInColumns = `code_challenge, app_state, start_origin, choose_account, expires_at`
	readAppSignInSQL = `SELECT ` + appSignInColumns + ` FROM auth_app_sign_ins
		WHERE flow_hash = $1 AND browser_hash = $2 AND expires_at > clock_timestamp()`
	endAppSignInSQL = `DELETE FROM auth_app_sign_ins
		WHERE flow_hash = $1 AND browser_hash = $2 AND expires_at > clock_timestamp() RETURNING ` + appSignInColumns
)

// find runs readAppSignInSQL or endAppSignInSQL for flow.
func (f AppSignInFlow) find(ctx context.Context, db rowQuerier, query string) (appSignIn, error) {
	var out appSignIn
	err := db.QueryRow(ctx, query, oauthCompletionCodeHash(f.ID), oauthBinderHash(f.Binder)).
		Scan(&out.codeChallenge, &out.appState, &out.startOrigin, &out.chooseAccount, &out.expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrAppSignInGone
	}
	if err != nil {
		return out, fmt.Errorf("reading the app sign-in: %w", err)
	}
	return out, nil
}

// check refuses a flow that is not open before anything is judged.
func (a *AppSignIns) check(ctx context.Context, flow AppSignInFlow) error {
	_, err := flow.find(ctx, a.service.sessions.pool, readAppSignInSQL)
	return err
}

// Page answers what the open page shows.
func (a *AppSignIns) Page(ctx context.Context, flow AppSignInFlow) (AppSignInPage, error) {
	row, err := flow.find(ctx, a.service.sessions.pool, readAppSignInSQL)
	if err != nil {
		return AppSignInPage{}, err
	}
	name, err := a.factors.serverName(ctx)
	if err != nil {
		return AppSignInPage{}, err
	}
	return AppSignInPage{ServerName: name, ChooseAccount: row.chooseAccount, ExpiresAt: row.expiresAt}, nil
}

// Cancel ends the flow and answers the app redirect that says so.
func (a *AppSignIns) Cancel(ctx context.Context, flow AppSignInFlow) (string, error) {
	row, err := flow.find(ctx, a.service.sessions.pool, endAppSignInSQL)
	if err != nil {
		return "", err
	}
	return a.oauth.nativeRedirect(ctx, row.startOrigin, row.appState, "error", oauthReasonCanceled), nil
}

// Password signs in with a Silo or directory password and answers the app
// redirect. An account with two-step sign-in answers
// *SecondFactorRequiredError, for SecondFactor to finish.
func (a *AppSignIns) Password(ctx context.Context, flow AppSignInFlow, username, password, deviceName, ip string) (string, error) {
	if err := a.check(ctx, flow); err != nil {
		return "", err
	}
	if !utf8.ValidString(username) || strings.ContainsRune(username, 0) {
		// Text the database cannot compare, so no account has this name.
		return "", ErrInvalidCredentials
	}
	target := &appSignInTarget{flow: flow}
	if _, _, err := a.service.budgetedLogin(ctx, "", username, password, deviceName, ip,
		passwordSignInCaller{answersSecondFactor: true, app: target}); err != nil {
		return "", err
	}
	return a.redirect(ctx, target), nil
}

// SecondFactor answers the challenge Password issued.
func (a *AppSignIns) SecondFactor(ctx context.Context, flow AppSignInFlow, in SecondFactorSignIn) (string, error) {
	if err := a.check(ctx, flow); err != nil {
		return "", err
	}
	target := &appSignInTarget{flow: flow}
	if _, _, err := a.factors.completeSignIn(ctx, in, target); err != nil {
		return "", err
	}
	return a.redirect(ctx, target), nil
}

// Continue signs the app in to the account the browser is signed in to. An
// account with two-step sign-in answers again with a code; without one it is
// *SecondFactorRequiredError with the methods. Only a session the person
// opened with a password or through a provider can do this: a session that
// was itself handed to a device, opened by an app's key, or belongs to an
// administrator acting as the account is ErrAppSignInSession.
func (a *AppSignIns) Continue(ctx context.Context, flow AppSignInFlow, claims *Claims, answer *SecondFactorAnswer, deviceName, ip string) (string, error) {
	if err := a.check(ctx, flow); err != nil {
		return "", err
	}
	var given SecondFactorAnswer
	if answer != nil {
		var ok bool
		if given, ok = answer.normalize(); !ok {
			return "", ErrSecondFactorCodeInvalid
		}
	}
	target := &appSignInTarget{flow: flow, sourceSessionID: claims.SessionID}
	var (
		// refusal is committed: a wrong code has been counted.
		refusal error
		audit   *auditmutation.Entry
	)
	err := pgx.BeginFunc(ctx, a.service.sessions.pool, func(tx pgx.Tx) error {
		user, err := lockEnabledUser(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		source, err := readAppSignInSource(ctx, tx, user.ID, claims.SessionID)
		if err != nil {
			return err
		}
		state, err := a.factors.readState(ctx, tx, user.ID)
		if err != nil {
			return err
		}
		proof := proofOf(source.evidence)
		if state.enrolled {
			if answer == nil {
				refusal = &SecondFactorRequiredError{Methods: state.methods()}
				return nil
			}
			accepted, entry, err := a.factors.judge(ctx, tx, user.ID, given, originSession)
			if err != nil {
				return err
			}
			if !accepted {
				refusal = ErrSecondFactorCodeInvalid
				return nil
			}
			audit = entry
			// A provider's sign-in keeps its own evidence: no evidence
			// says provider and code.
			proof.SecondFactorAt = time.Now()
			if stepped := source.evidence.withSecondFactor(); stepped != "" {
				proof.Evidence = stepped
			}
		}
		_, err = target.finish(ctx, tx, user, proof, models.AuthSession{DeviceName: deviceName, IPAddress: ip, IdentityID: source.identityID})
		return err
	})
	if err != nil {
		return "", err
	}
	if refusal != nil {
		return "", refusal
	}
	auditmutation.CommitMutation(ctx, audit)
	return a.redirect(ctx, target), nil
}

func (a *AppSignIns) redirect(ctx context.Context, target *appSignInTarget) string {
	return a.oauth.nativeRedirect(ctx, target.row.startOrigin, target.row.appState, "code", target.code)
}

// appSignInSource is the browser session an app sign-in continues.
type appSignInSource struct {
	evidence      SignInEvidence
	identityID    *int64
	providerSince *time.Time
}

// readAppSignInSource locks a live session that may sign an app in and
// answers how the person proved themselves for it, without the second step it
// may have had.
func readAppSignInSource(ctx context.Context, db rowQuerier, userID int, sessionID string) (appSignInSource, error) {
	var (
		out      appSignInSource
		evidence string
	)
	err := db.QueryRow(ctx, `SELECT COALESCE(sign_in_evidence, ''), identity_id, provider_since FROM auth_sessions
		WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > clock_timestamp()
			AND purpose = $3 AND impersonator_user_id IS NULL AND opened_via IN ($4, $5) FOR SHARE`,
		sessionID, userID, models.SessionPurposeAccount, models.SessionOpenedPassword, models.SessionOpenedProvider).
		Scan(&evidence, &out.identityID, &out.providerSince)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrAppSignInSession
	}
	if err != nil {
		return out, fmt.Errorf("reading the browser's session: %w", err)
	}
	switch SignInEvidence(evidence) {
	case EvidencePassword, EvidencePasswordSecondFactor, EvidenceSetup:
		out.evidence = EvidencePassword
	case EvidenceDirectoryPassword, EvidenceDirectoryPasswordSecondFactor:
		out.evidence = EvidenceDirectoryPassword
	case EvidenceProvider, EvidenceNetwork:
		out.evidence = SignInEvidence(evidence)
	default:
		return out, ErrAppSignInSession
	}
	return out, nil
}

// appSignInTarget makes a sign-in end in a code for the app instead of a
// session for the browser.
type appSignInTarget struct {
	flow            AppSignInFlow
	sourceSessionID string

	// Set by finish.
	row  appSignIn
	code string
}

// finish ends the flow and stores what was proved under a one-time code, in
// the transaction that holds the account. No session opens here: the app's
// opens when it redeems the code (openAppSession).
func (t *appSignInTarget) finish(ctx context.Context, db OAuthSessionDB, user *models.User, proof SignInProof, session models.AuthSession) (*TokenPair, error) {
	row, err := t.flow.find(ctx, db, endAppSignInSQL)
	if err != nil {
		return nil, err
	}
	state, err := readSecondFactorState(ctx, db, user.ID)
	if err != nil {
		return nil, err
	}
	code, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	completion := OAuthCompletion{
		Code: code, Kind: OAuthFlowNative, CodeChallenge: row.codeChallenge, UserID: user.ID,
		DeviceName: session.DeviceName, IP: session.IPAddress, ExpiresAt: time.Now().UTC().Add(oauthCompletionTTL),
		Proof: &CompletionProof{SignInProof: proof, PasswordMark: passwordMark(user), Generation: state.generation, SourceSessionID: t.sourceSessionID},
	}
	if session.IdentityID != nil {
		completion.IdentityID = *session.IdentityID
	}
	if err := insertCompletion(ctx, db, completion); err != nil {
		return nil, err
	}
	t.row, t.code = row, code
	return &TokenPair{User: user}, nil
}

// CompletionProof is what the server's own sign-in page proved for a
// completion code, with the account state it was proved against.
type CompletionProof struct {
	SignInProof
	PasswordMark []byte
	Generation   int64
	// SourceSessionID is the browser session the person continued with.
	SourceSessionID string
}

// openAppSession opens the session of a code from the server's own page, on
// the redemption's transaction, which holds the account. Everything that let
// the person through is checked again, so an account disabled, a password or
// second factor changed, a sign-in turned off or refused, or a browser
// session ended since then opens nothing.
func (s *Service) openAppSession(ctx context.Context, db OAuthSessionDB, c OAuthCompletion) (*TokenPair, error) {
	user, err := lockUser(ctx, db, c.UserID)
	if err != nil {
		return nil, fmt.Errorf("load app sign-in account: %w", err)
	}
	if !user.Enabled {
		return nil, ErrUserDisabled
	}
	state, err := readSecondFactorState(ctx, db, user.ID)
	if err != nil {
		return nil, err
	}
	if state.generation != c.Proof.Generation || string(c.Proof.PasswordMark) != string(passwordMark(user)) {
		return nil, ErrOAuthCompletionNotFound
	}
	session := models.AuthSession{
		DeviceName: c.DeviceName, IPAddress: c.IP, IdentityID: identityRef(c.IdentityID), OpenedVia: evidenceOrigins[c.Proof.Evidence],
	}
	if c.Proof.SourceSessionID != "" {
		source, err := readAppSignInSource(ctx, db, user.ID, c.Proof.SourceSessionID)
		if err != nil {
			return nil, err
		}
		session.ProviderSince = source.providerSince
	}
	if session.OpenedVia == models.SessionOpenedPassword {
		err = recheckLocalPassword(ctx, db, user)
	} else {
		err = recheckIdentity(ctx, db, user.ID, c.IdentityID, c.Proof.Evidence)
	}
	if err != nil {
		return nil, err
	}
	return s.openAccountSession(ctx, db, user, c.Proof.SignInProof, session)
}

// recheckLocalPassword refuses a locked account that may no longer sign in
// with its Silo password.
func recheckLocalPassword(ctx context.Context, db OAuthSessionDB, user *models.User) error {
	if !user.LocalPasswordLoginEnabled {
		return ErrLocalLoginDisabled
	}
	if !user.BreakGlass {
		if err := lockServerSettings(ctx, db); err != nil {
			return err
		}
	}
	return localPasswordPolicy(ctx, db, user)
}

// recheckIdentity refuses a sign-in whose provider identity was removed or
// turned off, or, on a provider's network, refused since. It locks the
// identity.
func recheckIdentity(ctx context.Context, db OAuthSessionDB, userID int, identityID int64, evidence SignInEvidence) error {
	installationID, err := lockOAuthIdentity(ctx, db, userID, identityID)
	if err != nil || evidence != EvidenceNetwork {
		return err
	}
	authority, err := primaryAuthorityOf(ctx, db, userID, installationID)
	if err != nil {
		return err
	}
	if authority.refused {
		return ErrNotPermitted
	}
	return nil
}

// deleteExpiredAppSignIns deletes sign-in pages nobody finished.
func (s *PGOAuthStore) deleteExpiredAppSignIns(ctx context.Context, now time.Time) (int, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM auth_app_sign_ins WHERE expires_at < $1`, now)
	if err != nil {
		return 0, fmt.Errorf("delete expired app sign-ins: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
