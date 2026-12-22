package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/invitations"
)

// AppCode is an app code as a server's web page hands it to the Silo app.
type AppCode struct {
	Code          string      `json:"code" doc:"The app code: base64url of 32 random bytes. Good once within expires_in seconds: a setup code (purpose setup) with signInWithAppCode, any other session code with redeemAppCode" example:"8bqRFq-gVv5Dxjb61BaVfnDB3-F24muoSMMiatX49VA"`
	ExpiresIn     int         `json:"expires_in" doc:"Seconds the code stays good: ten minutes, or less when the invitation expires sooner" example:"600"`
	ServerAddress string      `json:"server_address" doc:"The server address the app connects to, which a page shows with the code or puts in the link: server.public_url when the request arrived on that address (so a path prefix survives), otherwise the address the request arrived on" example:"https://media.example.com"`
	ID            string      `json:"id,omitempty" doc:"A session code's handle for getAppCodeStatus, which its issuing session reads to learn when the code is used. Not the code; it redeems nothing. Absent for a join code" example:"6f1c2b9e-3d4a-4f5b-8c7d-9e0f1a2b3c4d"`
	Setup         *SetupLinks `json:"setup,omitempty" doc:"The setup links for a code issued with purpose setup, present only when link_allowed is true"`
	LinkAllowed   bool        `json:"link_allowed" doc:"Whether a page may put this code in a link (the join link, or for purpose setup the links in setup). True for a join code whose redeem creates an account with no administrative power, and for a setup code (purpose setup) on an account that is not an administrator's. When false, show the server address and the code as text to type or copy in the app, and never build a link, a scannable link or anything a device could open from them: a link can be received by an app other than Silo, which would redeem the code first. A scan code (text with no scheme, drawn as a QR code for the Silo app's scanner; any QR reader can read it; see docs/architecture/app-keys.md) is not such a link. False for createAppCode without purpose setup" example:"true"`
}

// SetupLinks are the links a setup code may travel in (docs/architecture/app-keys.md, Setup codes).
type SetupLinks struct {
	SchemeLink    string `json:"scheme_link" doc:"silo://connect?server=<server address>: opens an installed Silo app with this server filled in. It never carries the code, since any app can claim a custom scheme" example:"silo://connect?server=https%3A%2F%2Fmedia.example.com"`
	UniversalLink string `json:"universal_link,omitempty" format:"uri" doc:"https://connect.siloserver.org/setup#v1.<unpadded base64url of server_address>.<code>: opens the Silo app, its App Clip or Google Play with this server and code. They ride in the fragment, so the connect site never receives them. Present for every server_address a phone could reach, private ones included, while the auth.setup_links setting is on; absent otherwise, and when link_allowed is false. Built and parsed as the setup link vectors in contracts/setup-links/v1/vectors.json say" example:"https://connect.siloserver.org/setup#v1.aHR0cHM6Ly9tZWRpYS5leGFtcGxlLmNvbQ.8bqRFq-gVv5Dxjb61BaVfnDB3-F24muoSMMiatX49VA"`
	PlayStoreURL  string `json:"play_store_url,omitempty" format:"uri" doc:"The Silo listing on Google Play with an install referrer carrying v=1, the server address and this code (url-encoded v=1&server=<server address>&code=<code>, under 1 KB), which Play hands only to the installed Silo app on its first launch. Google Play sees the referrer, the server address and the code, private addresses included: it is present for every server_address a phone could reach, and absent only for one that names the device it is used on (the loopback host name or a name under it, or a loopback, unspecified or multicast IP), for a referrer that would pass 1 KB, when link_allowed is false, and while the auth.setup_links setting (Allow setup links) is off" example:"https://play.google.com/store/apps/details?id=org.siloserver.silo&referrer=code%3D8bqRFq-gVv5Dxjb61BaVfnDB3-F24muoSMMiatX49VA%26server%3Dhttps%253A%252F%252Fmedia.example.com%26v%3D1"`
}

// AppCodeStatusInput names a session code by its handle.
type AppCodeStatusInput struct {
	ID string `path:"id" format:"uuid" doc:"The code's id from createAppCode" example:"6f1c2b9e-3d4a-4f5b-8c7d-9e0f1a2b3c4d"`
}

// AppCodeStatus is a session code as its issuing session reads it.
type AppCodeStatus struct {
	State     string          `json:"state" enum:"pending,used,expired" doc:"pending: not redeemed and still good. used: redeemed. expired: its ten minutes passed unredeemed" example:"used"`
	ExpiresAt Instant         `json:"expires_at" doc:"For a pending or expired code, when it stops working. For a used code, when its status and undo end: an hour after its use, until the hourly cleanup after that deletes it"`
	UsedAt    *Instant        `json:"used_at,omitempty" doc:"When the code was redeemed"`
	Device    *AppCodeDevice  `json:"device,omitempty" doc:"The device the redeem enrolled, while its key exists; revoke it with revokeAppDeviceKey"`
	Session   *AppCodeSession `json:"session,omitempty" doc:"The login session signInWithAppCode opened with the code, while it is live; end it with undoAppCodeSetup or deleteSession"`
}

// AppCodeSession names the login session a setup code was traded for.
type AppCodeSession struct {
	ID         string `json:"id" doc:"The login session's id, as listSessions names it" example:"4b0f8f7e-9b7e-4f4f-9c55-1c8a3c1f2a10"`
	DeviceName string `json:"device_name" doc:"The device name the app sent in X-Silo-Device-Name, else its User-Agent" example:"Alex's iPhone"`
	Platform   string `json:"platform" doc:"The platform the app sent in X-Silo-Device-Platform; may be empty" example:"ios"`
}

// AppCodeDevice names the device a redeemed code enrolled.
type AppCodeDevice struct {
	ID       string `json:"id" doc:"The device key's id, as listAppKeys names it" example:"0c5f1a52-7e0c-4f0e-9f43-2f1f6f0c7d11"`
	Name     string `json:"name" doc:"The device name the app sent" example:"Alex's iPhone"`
	Platform string `json:"platform" doc:"The platform the app sent; may be empty" example:"ios"`
}

// AppCodeStatusOutput is the getAppCodeStatus response.
type AppCodeStatusOutput struct {
	Body AppCodeStatus
}

// PreviewAppCodeInput is the code an app is about to redeem.
type PreviewAppCodeInput struct {
	RawBody []byte
	Body    struct {
		Code   string `json:"code" minLength:"1" maxLength:"64" doc:"The app code from a setup link, install referrer or scan code" example:"8bqRFq-gVv5Dxjb61BaVfnDB3-F24muoSMMiatX49VA"`
		Redeem string `json:"redeem,omitempty" enum:"session,app_key" doc:"The redeem the app will call, so the preview applies exactly its refusals. session: signInWithAppCode, whatever app key enrollment says; only a setup code previews. app_key, or absent: redeemAppCode, which never takes a setup code; while app keys don't enroll nothing previews this way" example:"session"`
	}
}

// previewRedeemSession is the session redeem a preview may name
// (PreviewAppCodeInput.Body.Redeem); app_key, or none, is the app-key redeem.
const previewRedeemSession = "session"

// AppCodePreview is who a live code signs in as.
type AppCodePreview struct {
	AccountName string `json:"account_name" doc:"The account's name, for \"Continue as <name>\"" example:"alex"`
	ExpiresIn   int    `json:"expires_in" doc:"Seconds the code stays good" example:"412"`
}

// AppCodePreviewOutput is the previewAppCode response.
type AppCodePreviewOutput struct {
	Body AppCodePreview
}

// AppCodeOutput is the response of both operations that issue an app code.
// Like every credential response it is Cache-Control: no-store.
type AppCodeOutput struct {
	Body AppCode
}

// InvitationAppCodeInput starts a join through the Silo app.
type InvitationAppCodeInput struct {
	RawBody []byte
	Body    struct {
		Token    string `json:"token" minLength:"1" maxLength:"128" doc:"The token from the invitation link's fragment"`
		Username string `json:"username,omitempty" maxLength:"254" doc:"The account name the person chose. Required when the lookup reports email_required; an emailed invitation's account takes its address instead, and this is ignored"`
		Email    string `json:"email,omitempty" maxLength:"254" doc:"An optional email address for an invitation with no address of its own; ignored for an emailed invitation"`
	}
}

// SessionAppCodeInput is the createAppCode request: an empty JSON object.
type SessionAppCodeInput struct {
	RawBody []byte
	Body    struct {
		Purpose string `json:"purpose,omitempty" enum:"setup" doc:"setup: a code for the Set up a phone or tablet panel, which may travel in the setup links the response carries (link_allowed, setup) unless the account is an administrator's. Omit it for an Open in Silo code shown as text to type"`
	}
}

// RedeemAppCodeInput is the body of redeemAppCode: the person key being
// enrolled beside a redeem envelope it signed.
type RedeemAppCodeInput struct {
	SignInDeviceHeaders
	RawBody []byte
	Body    struct {
		PersonKey string         `json:"person_key" minLength:"43" maxLength:"43" doc:"The person key being enrolled: base64url of its 32-byte signing key commitment" example:"FIwawKrmkR0OjLTSmkUnD12un0Ty7HcSwnMuQ-CUsj0"`
		Message   AppKeyEnvelope `json:"message" doc:"A redeem envelope signed with the private half of person_key, with device_sig; the app code is in its payload"`
	}
}

// AppKeySessionAccess is what the caller's login session may do with the
// account's app keys.
type AppKeySessionAccess struct {
	List        bool `json:"list" doc:"Whether this session may list the account's app keys and waiting devices (listAppKeys, listPendingAppKeys) and deny a waiting device" example:"true"`
	Manage      bool `json:"manage" doc:"Whether this session may enroll and replace keys, issue an app code (createAppCode) and make the account's other changes that lead to lasting access; the main-profile rule still applies to each" example:"true"`
	Approve     bool `json:"approve" doc:"Whether this session may approve a waiting device: manage, and the request acts as the household's verified main profile" example:"false"`
	SignInAgain bool `json:"sign_in_again" doc:"Whether signing in again in this browser would give a session that may: true for a session opened by device sign-in, or before this server recorded how sessions open, when the account has a local password the server accepts or a sign-in provider account. False for an administrator acting as the account, an API key, a remote-playback session, a session another app opened with a grant and a session opened by demo sign-in (or collected by a device a demo session approved). For a demo session it stays false while demo mode is off and the account has a local password the server accepts, although a password sign-in in the same browser would then open a session that may manage keys: the visitor presented no credential and may not know the password" example:"false"`
}

// AppKeySessionAccessOutput is the getAppKeySessionAccess response.
type AppKeySessionAccessOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         AppKeySessionAccess
}

// redeemSealedReply is redeemAppCode's sealed answer: the signed_in
// plaintext with the account's name and person key.
var redeemSealedReply = personSealedReply("username, person_key, ",
	"; username is the account's name, and person_key one of: enrolled (the request's person key is the account's person key, now or already), kept (the account kept a different person key, named by person_key_id; the request's key is not stored) or replaced (a sign-in link's code brought a different key, and the account's old person key was revoked). A client tells whether the account holds the key it sent by comparing person_key_id with the ID of that key, not by person_key. person_key says how the account came to hold its key (enrolled, kept, replaced); a client that does not know a value still has its answer from the ID")

// redeemPayloadLocation is where redeem's signed payload sits in its body.
const redeemPayloadLocation = locationBody + ".message.payload"

// appCodeLifeNote is the life of a code; the invitation's version adds its
// bound.
const (
	appCodeLifeNote           = " The code lives ten minutes and works once. The response is no-store."
	invitationAppCodeLifeNote = " The code lives ten minutes, never past the invitation's expiry, and works once. The response is no-store."
)

// setupCodeSessionNote is the refusal every operation that may leave access
// behind gives a session a setup code opened (auth.ErrSetupCodeSessionNotAllowed).
const setupCodeSessionNote = " A session a setup code opened (signInWithAppCode) is 403 setup_code_session_not_allowed instead of permission_denied: it may do nothing that would outlive \"Not you? Remove it\" (it may approve a TV sign-in or a playback handoff, which that undo ends with it), so the app signs in with a password or the sign-in provider for this, or the person uses another device."

// serverAddressNote says what server_address is for.
const serverAddressNote = " server_address is where the app should connect, not proof of which server answers there: the redeem's signed server_id and the origin rule are."

func registerAppCodes(reg *Registry) {
	invite := humaOp(http.MethodPost, Prefix+"/invitations/app-code", "createInvitationAppCode", "invitations",
		"Start joining through the Silo app with an invitation link.")
	invite.Description = "The invite page calls this when the person chooses to join with the Silo app. It checks the invitation as acceptInvitationLink does, reserves the account name and answers an app code for the app to redeem (redeemAppCode); the invitation stays open, and nothing is created until the app redeems the code. A second code from the same invitation replaces the first, which stops working. An emailed invitation's account takes its address as name and email; for an invitation with no address (email_required in the lookup) username is required and email optional. An unknown, used, revoked or expired invitation is 404 not_found. A name or email another account holds, or another unspent code reserves, is 409 conflict with errors[0] {code: duplicate, location: body.username or body.email}, naming the field that clashed. A missing username is 422 at body.username, and so is a username containing @ that isn't the email the same request gives (it could be someone else's address); an invalid email is 422 at body.email. An invitation that creates a profile on a server whose profile store can't create it in the same transaction is 501 capability_unsupported, as accept answers (acceptance_available and app_join are false in the lookup). With local password sign-in off on this server the answer is 409 provider_sign_in_required: an invitation never creates an account whose only way in is its app keys there; the person signs in with the server's provider on its site instead and uses createAppCode. 409 capability_disabled while new enrollment or app key sign-in is off. Spends the per-address invitation rate-limit budget, which the lookup shares: 20 a minute with a burst of 10 by default, and each code and each renewal spends one." + invitationAppCodeLifeNote + serverAddressNote
	invite.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusTooManyRequests}
	Register(reg, Operation{Operation: invite, RetrySafety: RetrySafetyNonRetryable, Class: ClassPublic, ServiceBacked: true,
		RateLimitBucket: "invitation", MaxBodyBytes: 4 << 10}, reg.createInvitationAppCode)

	session := humaOp(http.MethodPost, Prefix+"/auth/app-codes", "createAppCode", "app-keys",
		"Issue an app code that lets the Silo app enroll its keys on the signed-in account.")
	session.Description = "Send an empty JSON object for the Open in Silo action on a server's site, or {\"purpose\":\"setup\"} for the Set up a phone or tablet panel (setup_codes in getAppKeyCapability; see the purpose member). Open in Silo: the app redeems the code (redeemAppCode) to enroll a person key and its device key on this account, which take this session's provider identity. A code whose session has ended by then no longer works. With local passwords off, a session without a provider binding gets 403 local_login_disabled unless the account is a break-glass administrator. Sign in through the provider before requesting a code. Only the account's own login session issues one: an API key, an administrator acting as the account, a remote-playback session, and a session opened by device sign-in or by another app's key are 403 permission_denied. A session opened before this server recorded how sessions open is refused the same way; signing in again clears that (getAppKeySessionAccess says whether it would). Works with local password sign-in off from a session the server's sign-in provider opened; that is how a person gets the app on such a server. The redeem doesn't check the main profile's PIN again: the code was issued to the verified main profile and ends with the session that issued it. An Open in Silo code (no purpose) is 409 capability_disabled while new enrollment or app key sign-in is off (app_codes in getAppKeyCapability). A setup code reads neither: it is issued whenever setup_codes is true, also on a server that doesn't enroll app keys, where the app trades it for a login session (signInWithAppCode). There, an administrator's account asking for one is 403 permission_denied, since a setup code never signs in an administrator; while app keys enroll, it gets an Open in Silo code instead (link_allowed false). In demo mode a setup code is 409 capability_disabled." + appCodeLifeNote + serverAddressNote + mainProfileRule + setupCodeSessionNote
	session.Errors = []int{http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests}
	sessionOp := mainProfileOnly(Operation{Operation: session, RetrySafety: RetrySafetyNonRetryable, ServiceBacked: true, Audited: true,
		RateLimitBucket: bucketKeySignIn, MaxBodyBytes: 1 << 10})
	Register(reg, withOrigins(sessionOp, grantedRefusedSignIn), reg.createAppCode)

	redeem := humaOp(http.MethodPost, Prefix+"/auth/app-codes/redeem", "redeemAppCode", "app-keys",
		"Enroll a person key and a device key with an app code and open the device's login session.")
	redeem.Description = "message is a redeem envelope signed with the private half of person_key (its kid must be person_key's ID), with device_sig; the app code is in its payload. The server checks enrollment again at redemption and returns 409 capability_disabled if setup has closed. A join code creates the invited account, with no password and the invitation's access, enrolls both keys and marks the invitation accepted, in one transaction. A session code enrolls the device key on the account that issued it, with that session's provider identity: person_key is enrolled when the account has none. When the account already has a different person key, the redeem keeps it: the device key is enrolled under the account's person key, nothing is revoked, devices waiting for approval stay waiting, and person_key is not stored (it only proves the device signed the envelope). A person who has lost every other device then replaces the account's person key from the new session with replacePersonKey as the main profile. A sign-in link's code (redeemSignInLink) enrolls a new or replacing person key and its device unbound to any provider (the account's own person key sent again keeps its provider binding, and its device takes it), and its person_key replaces a different one the account holds (person_key replaced), which is revoked with the devices it introduced that wait for approval; devices already enrolled keep their keys. Keys from a code start active, also on an administrator's account from a session or join code; a sign-in link's code is refused for an administrator's account. 404 app_code_invalid: the code is unknown, used or expired, its invitation was revoked, replaced or accepted since, the session that issued it ended, it is a setup code (createAppCode with purpose setup), which only ever opens the limited session through signInWithAppCode, even in an app with Silo Sync, or it is a sign-in link's code and the account is an administrator's. A refused setup code stays good. 409 conflict has two causes, told apart by errors[0].code: duplicate (at body.message.payload) means the reserved name or email was taken since, and the person gets a new code from the page with another name; key_enrolled means a public key is already enrolled on this server, at body.person_key for the person key or body.message.payload for the device key, and the app makes that key again and redeems the same code on a new challenge. Every refusal after the code is looked up rolls the code back, so it stays good for its ten minutes; the challenge is spent once the signature verifies. 409 provider_sign_in_required: a join code while local password sign-in is off. A malformed payload field is 422 at body.message.payload. Spends the per-address key_sign_in rate-limit budget." + appKeySignedBodyNote + redeemSealedReply + providerAnswersDescription
	redeem.Errors = []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusTooManyRequests}
	redeemOp := Operation{Operation: redeem, RetrySafety: RetrySafetyNonRetryable, Class: ClassPublic, ServiceBacked: true, Audited: true,
		RateLimitBucket: bucketKeySignIn, MaxBodyBytes: 32 << 10}
	Register(reg, redeemOp, reg.redeemAppCode)

	sessionAccess := humaOp(http.MethodGet, Prefix+"/auth/keys/session", "getAppKeySessionAccess", "app-keys",
		"Describe what the caller's login session may do with the account's app keys.")
	sessionAccess.Description = "So a page can tell, before it asks, whether this session may list or manage keys, and whether signing in again would help. Answers while auth.app_key_sign_in is off; read getAppKeyCapability for the switch. approve follows the X-Profile-Id the request declares. In demo mode a caller that is not an administrator gets list true (the lists answer it empty) and manage, approve and sign_in_again false, for every login session however it was opened; an API key, an administrator acting as the account and another app's session get their usual answer (every member false), a remote-playback session is refused 403 permission_denied before the route runs, and for any other non-administrator caller a server whose every read of whether demo mode is on has failed since it started answers 500 internal_error (once a read has succeeded, a failed read answers from the last value)."
	Register(reg, Operation{Operation: sessionAccess, Class: ClassProfileScoped, ProfileOptional: true, ServiceBacked: true, Origins: grantedOwnSession}, reg.getAppKeySessionAccess)

	status := humaOp(http.MethodGet, Prefix+"/auth/app-codes/{id}", "getAppCodeStatus", "app-keys",
		"Read whether an app code this session issued has been used.")
	status.Description = "The Set up a phone or tablet panel polls this while it shows a code, to say which device used it. Only the login session that issued the code reads it; any other caller, an unknown id, and a code the hourly cleanup has deleted are 404 app_code_invalid. The redeem moves a used code's expires_at to an hour after it, and the hourly cleanup deletes codes past expires_at, so a code used near the end of its ten minutes keeps its status and undo for at least that hour; for a used code, expires_at is when they end. A session another app opened with its key is 403 permission_denied. state is pending, used or expired; a used code names the device its redeem enrolled while that key exists (device), or the login session signInWithAppCode opened while it is live (session). Answers while auth.app_key_sign_in is off and while app keys don't enroll. In demo mode a caller that is not an administrator gets 404 app_code_invalid. The response is no-store."
	status.Errors = []int{http.StatusForbidden, http.StatusNotFound}
	Register(reg, Operation{Operation: status, Class: ClassAuthenticated, ServiceBacked: true, Origins: grantedRefusedSignIn}, reg.getAppCodeStatus)

	undo := humaOp(http.MethodPost, Prefix+"/auth/app-codes/{id}/undo", "undoAppCodeSetup", "app-keys",
		"Remove what a used app code set up: \"Not you? Remove it\".")
	undo.Description = "No body. From the login session that issued the code (getAppCodeStatus answers it used): for a code traded for a login session (signInWithAppCode), it ends that session, as deleteSession would, with every session still tied to it (a TV it approved in the last 24 hours, a playback handoff it started, and on from those) and any approval of theirs that no device collected, and person_key_replaced is false. Otherwise it revokes the device key the redeem enrolled and ends that device's sessions. When the redeem also enrolled the account's person key (the account had none), it revokes that person key and every device key it vouched for, so whoever scanned the code keeps no way to add devices; a person key the account already held is never touched. person_key_replaced is true when the account's live person key is no longer the one the device enrolled under (whether the setup made it or the account held it), because something replaced it since; that newer key is left alone, since the undo can't tell whether the owner or whoever scanned the code made it. A key enrolled after an earlier undo doesn't count. Repeating it changes nothing. Audited on the account as user.app_code_setup_undone with the revoked device key IDs and person key ID, or the ended login session ID and the sessions it let in (ended_login_session_id, ended_approved_session_ids, before), and person_key_replaced (after), never key material. Only a session that may manage keys undoes: an API key, an administrator acting as the account, and a session that may not manage keys (one opened by device sign-in or by another app's key, which revokeAppDeviceKey would let revoke its own key) are 403 permission_denied. Any other session's code, an unknown id, a code nobody redeemed and one the hourly cleanup has deleted (an hour after its redeem) are 404 app_code_invalid; revoke the device from listAppKeys instead. For an app-key redeem the undo removes only the device, and the person key and its devices when the redeem made that key: anything the device set up while it was signed in (another device it introduced or approved, an API key, another app's grant, a code it issued) stays, so review Your Devices and the signed-in sessions. A session signInWithAppCode opened can create none of those, and what it can approve is ended with it, so ending it leaves nothing behind. Refused in demo mode for a caller who is not an administrator." + setupCodeSessionNote
	undo.Errors = []int{http.StatusForbidden, http.StatusNotFound}
	Register(reg, Operation{Operation: undo, RetrySafety: RetrySafetyNaturalIdempotent, Class: ClassAuthenticated, ServiceBacked: true, Audited: true,
		DemoRestricted: true, MaxBodyBytes: 1 << 10, Origins: grantedRefusedSignIn}, reg.undoAppCodeSetup)

	preview := humaOp(http.MethodPost, Prefix+"/auth/app-codes/preview", "previewAppCode", "app-keys",
		"Say which account an app code signs in to, without using it.")
	preview.Description = "So the app can offer \"Continue as <name>\" before it redeems a code from a setup link, an install referrer or a scan code. The code stays good. A session or sign-in link code answers its account's name. Otherwise the answer is 404 app_code_invalid, which means only that there is no name to show: an unknown, used or expired code, a disabled account, a session code whose issuing session ended, a setup or sign-in link code whose account is an administrator's, a code the current sign-in policy refuses, and a join code. Most of these redeemAppCode refuses too, but not all. A join code has no account to name yet, and redeemAppCode accepts it: an app joining through an invitation redeems without a preview. The policy check can be stricter than redeem's for a sign-in link's code: with local password sign-in off it refuses one that redeem would accept with the account's own provider-bound person key, which the preview can't see. So on a 404, an app that holds a sign-in code and no person key opens normal sign-in with the server filled in; an app that holds a person key, or a join code, may still redeem. Name the redeem the app will call in redeem, so the preview applies exactly its refusals; a client may send redeem whenever getAppKeyCapability has setup_code_sign_in, since every such server accepts it. redeem session previews for signInWithAppCode whatever app key enrollment says: only a setup code, under every refusal it applies, a temporary password, an administrator's account and the sign-in policy included. redeem app_key, or none, previews for redeemAppCode: never a setup code (it only ever opens the limited session, so an app always uses signInWithAppCode for it), nothing while new enrollment or app key sign-in is off, and a temporary password doesn't stop it, since that redeem doesn't check it. A provider that can't be reached is 503 provider_unavailable and one whose answer couldn't be applied, or a sign-in state that couldn't be read, 503 dependency_unavailable: not a refusal, the code stays good. 409 capability_disabled in demo mode. Spends the per-address key_sign_in rate-limit budget. The response is no-store."
	preview.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusTooManyRequests, http.StatusServiceUnavailable}
	previewOp := Operation{Operation: preview, RetrySafety: RetrySafetyNonRetryable, Class: ClassPublic, ServiceBacked: true,
		RateLimitBucket: bucketKeySignIn, MaxBodyBytes: 1 << 10}
	Register(reg, previewOp, reg.previewAppCode)

	codeSignIn := humaOp(http.MethodPost, Prefix+"/auth/app-codes/sign-in", "signInWithAppCode", "app-keys",
		"Trade a setup code for a login session.")
	codeSignIn.Description = "For a Silo app that holds a setup code (createAppCode with purpose setup) from a setup link, an install referrer or a scan code: it signs the app in to the code's account and answers the token pair a password login answers (login). setup_code_sign_in in getAppKeyCapability says the server offers it; it needs neither app key enrollment nor the auth.app_key_sign_in switch. An app always signs in with this for a setup code, whether or not it holds app keys: redeemAppCode refuses a setup code. Send the X-Silo-Device-* headers as for login: the session records them, and the panel that showed the code names the device by them. The session continues the provider identity of the session that issued the code and ends when that identity's provider ends it. It is limited as a device sign-in's session is: it sees and ends only itself among the account's sessions (listSessions, deleteSession), and it may not issue app codes, list or manage app keys, approve a device sign-in in advance or by Quick Connect, create an API key, link a sign-in provider account or change the password. It may approve a TV sign-in and a playback handoff for its own account; undoAppCodeSetup ends those sessions with it. The code works once. Every refusal is 404 app_code_invalid, as previewAppCode answers: an unknown, used or expired code, a code that is not a setup code (an Open in Silo, sign-in link or join code), an administrator's or disabled account, an account that must change a temporary password first, a code whose issuing session ended or changed identity, and one the current sign-in policy refuses (local password sign-in off for a password session's code, or the provider refusing the identity). A refusal leaves the code good for its ten minutes. On a 404 the app opens normal sign-in with the server filled in. \"Not you? Remove it\" on the panel that showed the code (undoAppCodeSetup) ends the session. That undo ends this session and every session it let in, so the session may do nothing else that would outlive it: approve a device sign-in in advance or by Quick Connect, issue a code, read or manage app keys, create an API key, link a sign-in provider or change or add a password. A TV or handoff session it approves keeps the same limits. Each of those answers it 403 setup_code_session_not_allowed, which no other session gets (theirs is permission_denied), so the app can tell the person to sign in another way. A failure to reach the sign-in provider (503 provider_unavailable), to apply its answer, or to read the sign-in state (503 dependency_unavailable) is not a refusal: the code stays good, so the app may try again. previewAppCode with redeem session applies exactly these refusals. 409 capability_disabled in demo mode. Spends the per-address key_sign_in rate-limit budget, which previewAppCode and redeemAppCode share. Audited on the account as user.app_code_redeemed with app_code_redeem session. The response is no-store."
	codeSignIn.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusTooManyRequests, http.StatusServiceUnavailable}
	codeSignInOp := Operation{Operation: codeSignIn, RetrySafety: RetrySafetyNonRetryable, Class: ClassPublic, ServiceBacked: true, Audited: true,
		RateLimitBucket: bucketKeySignIn, MaxBodyBytes: 1 << 10}
	Register(reg, codeSignInOp, reg.signInWithAppCode)

	declareRetryAfter(reg, "Seconds to wait before asking again.", sessionOp)
	declareRetryAfter(reg, "Seconds to wait before asking again.", codeSignInOp)
	declareRetryAfter(reg, "Seconds to wait before asking again.", previewOp)
	declareRetryAfter(reg, "Seconds to wait before asking again, on a fresh challenge.", redeemOp)
}

func (reg *Registry) createInvitationAppCode(ctx context.Context, in *InvitationAppCodeInput) (*AppCodeOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if _, err := reg.appKeyEnrollment(ctx); err != nil {
		return nil, err
	}
	svc, p := reg.invitationService()
	if p != nil {
		return nil, p
	}
	issued, err := svc.IssueAppCode(ctx, invitations.AppCodeRequest{Token: in.Body.Token, Username: in.Body.Username, Email: in.Body.Email})
	if err != nil {
		return nil, appCodeIssueProblem(err)
	}
	return reg.appCodeAnswer(ctx, issued)
}

func (reg *Registry) createAppCode(ctx context.Context, in *SessionAppCodeInput) (*AppCodeOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	setup := in.Body.Purpose == auth.AppCodePurposeSetup
	var svc AppKeyService
	var err error
	if setup {
		// A setup code needs neither enrollment nor the app key switch: it
		// can always be traded for a session (signInWithAppCode).
		svc, err = reg.setupCodesOn(ctx)
	} else {
		svc, err = reg.appKeysOn(ctx)
	}
	if err != nil {
		return nil, err
	}
	acting, err := reg.requireVerifiedMainProfile(ctx, svc)
	if err != nil {
		return nil, err
	}
	if !setup && !svc.AppKeyEnrollmentEnabled() {
		return nil, CapabilityProblem(StateDisabled, "app key enrollment")
	}
	// A server of the first release with setup codes accepts them but makes
	// none (setup_codes in getAppKeyCapability).
	if setup && !svc.SetupCodesIssued() {
		return nil, CapabilityProblem(StateDisabled, setupCodeDomain)
	}
	// Read before issuing, so a failed read never leaves a live code behind
	// an error answer.
	linksAllowed := false
	if setup {
		if linksAllowed, err = svc.SetupLinksAllowed(ctx); err != nil {
			return nil, serviceProblem(err)
		}
	}
	issued, err := svc.IssueSessionAppCode(ctx, claimsFrom(ctx), acting, in.Body.Purpose)
	if err != nil {
		return nil, appKeyProblem(err)
	}
	out, err := reg.appCodeAnswer(ctx, issued)
	if err != nil {
		return nil, err
	}
	out.Body.ID = issued.Handle
	if issued.LinkAllowed {
		out.Body.Setup = setupLinksFor(out.Body.ServerAddress, issued.Code, linksAllowed)
	}
	return out, nil
}

func (reg *Registry) getAppCodeStatus(ctx context.Context, in *AppCodeStatusInput) (*AppCodeStatusOutput, error) {
	svc, err := reg.appKeysWired()
	if err != nil {
		return nil, err
	}
	// Demo visitors share one account: whatever a code set up belongs to
	// another visitor. A session that issued a code before demo mode came
	// on reads the same answer as an unknown code.
	if visitor, p := demoVisitorOwnSession(ctx, reg.deps.DemoSettings); p != nil {
		return nil, p
	} else if visitor {
		return nil, appKeyProblem(auth.ErrAppCodeInvalid)
	}
	got, err := svc.ReadSessionAppCode(ctx, claimsFrom(ctx), in.ID)
	if err != nil {
		return nil, appKeyProblem(err)
	}
	out := AppCodeStatus{State: got.State, ExpiresAt: NewInstant(got.ExpiresAt)}
	if got.UsedAt != nil {
		out.UsedAt = new(NewInstant(*got.UsedAt))
	}
	if d := got.Device; d != nil {
		out.Device = &AppCodeDevice{ID: d.ID, Name: d.Name, Platform: d.Platform}
	}
	if session := got.Session; session != nil {
		out.Session = &AppCodeSession{ID: session.ID, DeviceName: session.DeviceName, Platform: session.Platform}
	}
	return &AppCodeStatusOutput{Body: out}, nil
}

// AppCodeUndone is the undoAppCodeSetup response.
type AppCodeUndone struct {
	PersonKeyReplaced bool `json:"person_key_replaced" doc:"True when the account's live person key is no longer the one the device enrolled under, whether this setup made that key or the account already held it, because replacePersonKey replaced it since, once or more; a key enrolled after an earlier undo doesn't count. The undo leaves the live key alone: it can't tell whether the account's owner or whoever scanned the code made it. Show the person their devices and suggest an administrator reset the account key (revokeAdminUserPersonKey) if they don't recognize the change" example:"false"`
}

// AppCodeUndoneOutput is the undoAppCodeSetup response.
type AppCodeUndoneOutput struct {
	Body AppCodeUndone
}

func (reg *Registry) undoAppCodeSetup(ctx context.Context, in *AppCodeStatusInput) (*AppCodeUndoneOutput, error) {
	svc, err := reg.appKeysWired()
	if err != nil {
		return nil, err
	}
	replaced, err := svc.UndoSetupAppCode(ctx, claimsFrom(ctx), in.ID)
	if err != nil {
		return nil, appKeyProblem(err)
	}
	return &AppCodeUndoneOutput{Body: AppCodeUndone{PersonKeyReplaced: replaced}}, nil
}

func (reg *Registry) previewAppCode(ctx context.Context, in *PreviewAppCodeInput) (*AppCodePreviewOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	svc, err := reg.setupCodesOn(ctx)
	if err != nil {
		return nil, err
	}
	previewFor := auth.AppCodePreviewFor{Session: in.Body.Redeem == previewRedeemSession}
	if !previewFor.Session {
		// The app-key redeem works only while app keys enroll, and never
		// takes a setup code (the auth service refuses that below).
		keys, err := reg.appKeySwitch(ctx, svc)
		if err != nil {
			return nil, serviceProblem(err)
		}
		if !keys || !svc.AppKeyEnrollmentEnabled() {
			return nil, appKeyProblem(auth.ErrAppCodeInvalid)
		}
	}
	got, err := svc.PreviewAppCode(ctx, in.Body.Code, previewFor)
	if err != nil {
		return nil, appKeyProblem(err)
	}
	return &AppCodePreviewOutput{Body: AppCodePreview{
		AccountName: got.AccountName, ExpiresIn: max(int(time.Until(got.ExpiresAt)/time.Second), 1),
	}}, nil
}

// SignInWithAppCodeInput is a setup code an app trades for a login session.
type SignInWithAppCodeInput struct {
	SignInDeviceHeaders
	RawBody []byte
	Body    struct {
		Code string `json:"code" minLength:"1" maxLength:"64" doc:"The setup code from a setup link, install referrer or scan code" example:"8bqRFq-gVv5Dxjb61BaVfnDB3-F24muoSMMiatX49VA"`
	}
}

func (reg *Registry) signInWithAppCode(ctx context.Context, in *SignInWithAppCodeInput) (*LoginOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	svc, err := reg.setupCodesOn(ctx)
	if err != nil {
		return nil, err
	}
	signIn := auth.SetupCodeSignIn{Code: in.Body.Code, IP: clientip.FromContext(ctx)}
	if r := requestFrom(ctx); r != nil {
		signIn.DeviceName = r.UserAgent()
	}
	view, err := svc.SignInWithSetupCode(withClientDevice(ctx), signIn)
	if err != nil {
		return nil, appKeyProblem(err)
	}
	return &LoginOutput{Body: tokenPairFromView(view)}, nil
}

// setupCodesOn answers the service for the setup code operations, which
// read neither app key enrollment nor the auth.app_key_sign_in switch: not
// configured without the service, and capability_disabled in demo mode,
// where every visitor shares one account.
func (reg *Registry) setupCodesOn(ctx context.Context) (AppKeyService, error) {
	svc, err := reg.appKeysWired()
	if err != nil {
		return nil, err
	}
	demo, err := demoMode(ctx, reg.deps.DemoSettings)
	if err != nil {
		return nil, serviceProblem(err)
	}
	if demo {
		return nil, CapabilityProblem(StateDisabled, setupCodeDomain)
	}
	return svc, nil
}

// setupCodeDomain names setup codes in their capability problems.
const setupCodeDomain = "setup codes"

func (reg *Registry) redeemAppCode(ctx context.Context, in *RedeemAppCodeInput) (*SealedReplyOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	svc, err := reg.appKeyEnrollment(ctx)
	if err != nil {
		return nil, err
	}
	personKey, env, err := appkeys.ParseKeyBody(in.RawBody, appkeys.PurposeRedeem)
	if err != nil {
		return nil, appKeyProblemAt(err, redeemPayloadLocation)
	}
	req, err := reg.keyRequest(ctx, env)
	if err != nil {
		return nil, err
	}
	answer, err := svc.RedeemAppCode(withClientDevice(ctx), auth.KeyRedeemRequest{KeyRequest: req, PersonKey: personKey})
	if errors.Is(err, auth.ErrAppKeysOff) {
		// The switch went off after appKeysOn admitted the request: the
		// same refusal.
		return nil, CapabilityProblem(StateDisabled, appKeyDomain)
	}
	if p := appCodeConflict(err); p != nil {
		return nil, p
	}
	if err != nil {
		return nil, appKeyProblemAt(err, redeemPayloadLocation)
	}
	return reg.sealAppKeyAnswer(answer)
}

func (reg *Registry) getAppKeySessionAccess(ctx context.Context, _ *struct{}) (*AppKeySessionAccessOutput, error) {
	svc, err := reg.appKeysWired()
	if err != nil {
		return nil, err
	}
	claims := claimsFrom(ctx)
	// A demo visitor's lists answer empty and every key change is closed,
	// whatever the session; signing in again changes neither.
	if visitor, p := demoVisitorOwnSession(ctx, reg.deps.DemoSettings); p != nil {
		return nil, p
	} else if visitor {
		return &AppKeySessionAccessOutput{CacheControl: cachePrivateNoCache, Body: AppKeySessionAccess{List: true}}, nil
	}
	got, err := svc.AppKeySessionAccess(ctx, claims)
	if err != nil {
		return nil, appKeyProblem(err)
	}
	out := AppKeySessionAccess{List: got.List, Manage: got.Manage, SignInAgain: got.SignInAgain}
	if got.Manage {
		acted, _, err := svc.ActsAsVerifiedMainProfile(ctx, claims.UserID, profileFrom(ctx), verifyHouseholdProfile(ctx))
		if err != nil && !errors.Is(err, access.ErrProfileUnverified) {
			return nil, serviceProblem(err)
		}
		out.Approve = acted && err == nil
	}
	return &AppKeySessionAccessOutput{CacheControl: cachePrivateNoCache, Body: out}, nil
}

// appCodeAnswer is the answer of both issuing operations.
func (reg *Registry) appCodeAnswer(ctx context.Context, issued auth.IssuedAppCode) (*AppCodeOutput, error) {
	address, ok := reg.appCodeServerAddress(ctx)
	if !ok {
		return nil, NewProblem(TypeInternalError, "This server could not work out the address it was reached on.")
	}
	return &AppCodeOutput{Body: AppCode{Code: issued.Code, ExpiresIn: issued.ExpiresIn(time.Now()), ServerAddress: address, LinkAllowed: issued.LinkAllowed}}, nil
}

// appCodeServerAddress is the server address a page puts in the link that
// carries an app code: server.public_url in its canonical server address
// form when the request arrived on that address's origin, so a path prefix a
// reverse proxy adds survives, and the request's own origin otherwise. ok is
// false when neither canonicalizes.
func (reg *Registry) appCodeServerAddress(ctx context.Context) (string, bool) {
	r := requestFrom(ctx)
	if r == nil {
		return "", false
	}
	arrived, err := appkeys.CanonicalOrigin(clientip.RequestOrigin(r))
	if err != nil {
		return "", false
	}
	if connections := reg.deps.ServerConnections; connections.PublicURL != nil {
		configured := strings.TrimSpace(connections.PublicURL())
		if origin, err := appkeys.CanonicalOrigin(configured); err == nil && origin == arrived {
			if address, err := appkeys.CanonicalServerAddress(strings.TrimRight(configured, "/")); err == nil {
				return address, true
			}
		}
	}
	return arrived, true
}

// appCodeIssueProblem maps a refusal of createInvitationAppCode.
func appCodeIssueProblem(err error) error {
	switch {
	case errors.Is(err, auth.ErrAppKeySignInDisabled):
		return appKeyProblem(err)
	case errors.Is(err, invitations.ErrUsernameRequired):
		return validationProblem(locationBody+".username", codeRequired, "Choose a username.")
	case errors.Is(err, invitations.ErrInvalidEmail):
		return validationProblem(locationBody+".email", codeInvalid, "Enter a valid email address, like name@example.com.")
	case errors.Is(err, invitations.ErrUsernameIsAddress):
		return validationProblem(locationBody+".username", codeInvalid, "A username with @ must be the email address you give.")
	case errors.Is(err, auth.ErrAppCodeNameTaken):
		return appCodeConflict(err)
	case errors.Is(err, auth.ErrJoinNotAvailable):
		return NewProblem(TypeProviderSignInRequired, joinNotAvailableDetail)
	}
	return invitationProblem(err, true)
}

// appCodeConflict answers the two 409 conflict causes of the app code
// routes so an app tells them apart by errors[].code, never by the detail:
// duplicate is a taken account name or email (the person goes back to the
// page for another), at body.username or body.email when the code is
// requested and at body.message.payload when it is redeemed; key_enrolled is
// a public key this server holds already (the app makes that key again and
// redeems the same code: the refusal rolled the code back), at
// body.person_key or, for the device key, body.message.payload. It answers
// nil for every other error.
func appCodeConflict(err error) *Problem {
	if taken, ok := errors.AsType[*auth.NameTakenError](err); ok {
		location := redeemPayloadLocation
		if taken.Field != "" {
			location = locationBody + "." + taken.Field
		}
		return NewProblem(TypeConflict, "An account already uses this username or email.").
			WithErrors(ProblemError{Location: location, Code: codeDuplicate, Detail: "Choose another username or email."})
	}
	if enrolled, ok := errors.AsType[*auth.KeyEnrolledError](err); ok {
		location := redeemPayloadLocation
		if enrolled.Member == auth.KeyMemberPerson {
			location = locationBody + ".person_key"
		}
		return NewProblem(TypeConflict, "That public key is already enrolled on this server.").
			WithErrors(ProblemError{Location: location, Code: codeKeyEnrolled, Detail: "Make that key again and redeem the same code on a new challenge."})
	}
	return nil
}

const joinNotAvailableDetail = "This server adds people through its sign-in provider. Sign in with it on this server's site, then open Silo from your account settings."
