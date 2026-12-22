package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// documentedDecision reads an operation's published decision for a session
// another app's key opened, or nil.
func documentedDecision(t *testing.T, op documentOperation) *SessionDecision {
	t.Helper()
	raw, ok := op.Raw[extOriginDecisions]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var d OriginDecisions
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("%s: %s: %v", op.ID, extOriginDecisions, err)
	}
	return d.GrantedApp
}

// judgedClass reports whether a session another app's key opened reaches
// an operation of the class through a gate that reads its decision.
func judgedClass(c Class) bool {
	return c == ClassAuthenticated || c == ClassProfileScoped || c == ClassPermissionGated
}

// TestEveryOperationDecidesForGrantedApps fails by name on an operation a
// session another app's key opened can reach, read or write, that states no
// decision for it, on a decision without its reason, and on an own-only
// decision that does not name the handler check enforcing it. Catches a new
// operation that ships without anyone deciding what such a session may do
// with it.
func TestEveryOperationDecidesForGrantedApps(t *testing.T) {
	for _, op := range documentOperations(t) {
		d := documentedDecision(t, op)
		if !judgedClass(op.Class) {
			if d != nil {
				t.Errorf("%s (%s) states a decision no gate reads", op.ID, op.Class)
			}
			continue
		}
		switch {
		case d == nil:
			t.Errorf("%s %s (%s) states no decision for a session another app's key opened: set Operation.Origins", op.Method, op.Path, op.ID)
		case strings.TrimSpace(d.Reason) == "":
			t.Errorf("%s: %s decision without a reason", op.ID, d.Verdict)
		case d.Verdict == VerdictOwnOnly && strings.TrimSpace(d.Check) == "":
			t.Errorf("%s: own-only decision names no handler check", op.ID)
		}
	}
}

// pendingWording matches a published reason or check that reads as work
// still to do rather than a decision.
// "once" and "when" alone describe behavior ("at once", "when one is due"),
// so only "once the server" and "when the server" count.
var pendingWording = regexp.MustCompile(`(?i)\b(for now|until|not yet|to do|to-do|todo|later|pending|not decided|undecided|tbd|next change|awaiting|temporarily|for the moment|deferred|in a future release|yet to be|unresolved|open question|once the server|when the server)\b`)

func TestPublishedReasonsReadAsDecisions(t *testing.T) {
	for _, op := range documentOperations(t) {
		kinds, _ := op.Raw[extOriginDecisions].(map[string]any)
		for kind, v := range kinds {
			d, _ := v.(map[string]any)
			for _, field := range []string{"reason", "check"} {
				text, _ := d[field].(string)
				if m := pendingWording.FindString(text); m != "" {
					t.Errorf("%s (%s): the %s reads as pending (%q): %q", op.ID, kind, field, m, text)
				}
			}
		}
	}

}

// pathParam matches a path template parameter.
var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// TestRefusedOperationsAnswerGrantedAppsFirst: for every operation the
// document says a session another app's key opened is refused, a request
// from such a session answers 403 permission_denied with the refusal's
// detail, and the same request from the account's password session does not
// (it may answer anything else: 400, 404, 503). The requests are built from
// the document alone, so a refusal that is declared but not enforced, or one
// that leaks onto the person's own sessions, fails here by name.
func TestRefusedOperationsAnswerGrantedAppsFirst(t *testing.T) {
	deps := parityDeps(false)
	pass := func(next http.Handler) http.Handler { return next }
	deps.PermissionGates[policy.PermissionMetadataCuration] = pass
	deps.PermissionLibraryGates = map[string]func(http.Handler) http.Handler{policy.PermissionMetadataCuration: pass}
	h := newTestHandler(t, deps)
	refused := 0
	for _, op := range documentOperations(t) {
		d := documentedDecision(t, op)
		if !judgedClass(op.Class) || d == nil || d.Verdict != VerdictRefused {
			continue
		}
		refused++
		t.Run(op.ID, func(t *testing.T) {
			path := pathParam.ReplaceAllString(op.Path, "1")
			body := ""
			if _, ok := op.Raw["requestBody"]; ok {
				body = "{}"
			}
			headers := func(token string) map[string]string {
				return with(bearer(token), "X-Profile-Id", "p-owner")
			}
			p := requireProblem(t, do(t, h, op.Method, path, body, headers(grantedAppToken)), TypePermissionDenied)
			if p.Detail != handlers.SessionNotAllowedDetail {
				t.Fatalf("another app's session: detail %q", p.Detail)
			}
			rec := do(t, h, op.Method, path, body, headers(memberToken))
			var own problemDoc
			if rec.Code == http.StatusForbidden && json.Unmarshal(rec.Body.Bytes(), &own) == nil && own.Detail == handlers.SessionNotAllowedDetail {
				t.Fatalf("password session refused as another app: %s", rec.Body.String())
			}
		})
	}
	if refused == 0 {
		t.Fatal("no refused operation in the document")
	}
}

// TestOriginDecisionDeclarations: Register refuses a decision without its
// reason, an own-only decision that names no check, a check on another
// verdict, and a decision on a class no such session reaches through a gate.
// Catches a mark that publishes a verdict nobody can audit or that no gate
// ever reads.
func TestOriginDecisionDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   Operation
	}{
		{"no reason", Operation{Class: ClassProfileScoped, Origins: grantedApp(decideAllowed(""))}},
		{"own only without check", Operation{Class: ClassProfileScoped, Origins: grantedApp(decideOwnOnly("", "its own"))}},
		{"check on refusal", Operation{Class: ClassProfileScoped, Origins: grantedApp(&SessionDecision{Verdict: VerdictRefused, Reason: "r", Check: "c"})}},
		{"unknown verdict", Operation{Class: ClassProfileScoped, Origins: grantedApp(&SessionDecision{Verdict: "maybe", Reason: "r"})}},
		{"public", Operation{Class: ClassPublic, Origins: grantedApp(decideAllowed("r"))}},
		{"acting admin", Operation{Class: ClassActingAdmin, Origins: grantedApp(decideRefused("r"))}},
	} {
		if checkOriginDecisions(tc.op) == nil {
			t.Errorf("%s: accepted", tc.name)
		}
	}
	if err := checkOriginDecisions(Operation{Class: ClassAuthenticated, Origins: grantedApp(decideOwnOnly("check", "its own"))}); err != nil {
		t.Errorf("own only with check: %v", err)
	}
}

// TestRefusedFamiliesNeverReachTheirService: one refused operation or more
// per family, sent by a session another app's key opened, is answered 403
// permission_denied and the family's service is never called; the same
// request from the account's password session reaches it. Each service is a
// tripwire (an interface value with no implementation) that panics when
// called, which the router answers 500. Catches a refusal that moves into, or
// behind, the handler, so the service runs before the session is judged.
func TestRefusedFamiliesNeverReachTheirService(t *testing.T) {
	for _, tc := range []struct {
		family, method, path, body string
		wire                       func(*Dependencies)
	}{
		{"webhook sync", http.MethodPost, "/webhook-sync/connections", `{"provider":"plex","server_name":"Plex","default_profile_id":"p-owner"}`, func(d *Dependencies) {
			d.WebhookSync = struct{ WebhookSyncService }{}
			d.WebhookSyncManagement = struct{ WebhookSyncManagementService }{}
		}},
		{"webhook sync list", http.MethodGet, "/webhook-sync/connections", "", func(d *Dependencies) {
			d.WebhookSync = struct{ WebhookSyncService }{}
			d.WebhookSyncManagement = struct{ WebhookSyncManagementService }{}
		}},
		{"notification webhooks", http.MethodPost, "/notifications/webhooks", `{"name":"hook","url":"https://example.test/hook"}`, func(d *Dependencies) {
			d.NotificationDestinationCreate = struct {
				NotificationDestinationCreateService
			}{}
		}},
		{"notification webhook list", http.MethodGet, "/notifications/webhooks", "", func(d *Dependencies) {
			d.NotificationDestinations = struct{ NotificationDestinationService }{}
		}},
		{"plugin notification destinations", http.MethodPost, "/notifications/plugin-destinations", `{"plugin_id":"p","capability_id":"c","name":"n"}`, func(d *Dependencies) {
			d.NotificationPluginDestinations = struct {
				NotificationPluginDestinationService
			}{}
		}},
		{"notification email address", http.MethodPut, "/notifications/email-preferences/address", `{"verification_id":"6f1c2a1e-8d3b-4f0e-9a7c-2b5d8e1f3a4c","email":"a@example.test"}`, func(d *Dependencies) {
			d.NotificationEmailVerification = struct {
				NotificationEmailVerificationService
			}{}
		}},
		{"discord link", http.MethodPost, "/notifications/discord/link/init", `{}`, func(d *Dependencies) {
			d.NotificationDiscordManagement = struct {
				NotificationDiscordManagementService
			}{}
		}},
		{"MDBList account lists", http.MethodGet, "/collections/import/mdblist/mine", "", func(d *Dependencies) {
			d.CollectionImports = struct {
				CollectionImportService
				profileMDBListAccountLists
			}{}
		}},
		{"watch-provider link", http.MethodPost, "/watch-providers/trakt/auth/api-key", `{"api_key":"synthetic-token"}`, func(d *Dependencies) {
			d.WatchProviders = struct{ WatchProviderService }{}
		}},
		{"history-import link", http.MethodPost, "/history-imports/plex/auth/pin", "", func(d *Dependencies) {
			d.HistoryImports = struct{ HistoryImportService }{}
		}},
		{"sign-in provider unlink", http.MethodDelete, "/account/identities/4", "", func(d *Dependencies) {
			d.ExternalSignIn = struct{ ExternalSignInService }{}
		}},
		{"password change", http.MethodPost, "/account/password", `{"current_password":"pw","new_password":"margin fossil quench hollow"}`, func(d *Dependencies) {
			d.Accounts = struct{ AccountService }{}
		}},
		{"personal API key list", http.MethodGet, "/api-keys", "", func(d *Dependencies) {
			d.PersonalAPIKeys = struct{ PersonalAPIKeyService }{}
		}},
		{"personal API key revoke", http.MethodDelete, "/api-keys/1", "", func(d *Dependencies) {
			d.PersonalAPIKeys = struct{ PersonalAPIKeyService }{}
		}},
		{"profile create", http.MethodPost, "/profiles", `{"name":"Kid"}`, func(d *Dependencies) { d.Profiles = struct{ ProfileService }{} }},
		{"profile change", http.MethodPatch, "/profiles/p-kid", `{}`, func(d *Dependencies) { d.Profiles = struct{ ProfileService }{} }},
		{"profile delete", http.MethodDelete, "/profiles/p-kid", "", func(d *Dependencies) { d.Profiles = struct{ ProfileService }{} }},
		{"device registry", http.MethodGet, "/devices", "", func(d *Dependencies) { d.DeviceSettings = struct{ DeviceSettingsService }{} }},
	} {
		t.Run(tc.family, func(t *testing.T) {
			deps := parityDeps(false)
			tc.wire(&deps)
			h := newTestHandler(t, deps)
			headers := func(token string) map[string]string { return with(bearer(token), "X-Profile-Id", "p-owner") }
			p := requireProblem(t, do(t, h, tc.method, Prefix+tc.path, tc.body, headers(grantedAppToken)), TypePermissionDenied)
			if p.Detail != handlers.SessionNotAllowedDetail {
				t.Fatalf("another app's session: detail %q", p.Detail)
			}
			if rec := do(t, h, tc.method, Prefix+tc.path, tc.body, headers(memberToken)); rec.Code != http.StatusInternalServerError {
				t.Fatalf("password session did not reach the service: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestGrantedAppPlayerStateWritesStayOnTheActingProfile: the playback, audio
// and subtitle preference writes and the ebook reader settings are a player's
// own state, so a session another app's key opened may make them, and each
// lands on the profile the request acts as and on no other profile. Catches
// one of them being refused again, or a write that reaches past the acting
// profile (another profile's row, or none keyed by profile at all).
func TestGrantedAppPlayerStateWritesStayOnTheActingProfile(t *testing.T) {
	const other = "p-kid"
	audio := &fakeAudioPreferences{prefs: map[string]userstore.AudioPreference{other + "/series-8f2c1a": fixtureAudioPreference()}}
	library := &fakeLibraryPlaybackPreferences{known: map[int]bool{1: true}, prefs: []userstore.LibraryPlaybackPreference{{ProfileID: other, LibraryID: 1}}}
	deps := preferenceDeps(audio, library)
	subtitles := &fakeSubtitlePreferences{prefs: map[string]userstore.SubtitlePreference{other + "/series-8f2c1a": fixtureSubtitlePreference()}}
	deps.SubtitlePreferences = subtitles
	ebook := &fakeEbookConfig{}
	deps.EbookConfig = ebook
	h := newTestHandler(t, deps)
	app := with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")
	for _, tc := range []struct {
		name, method, path, body string
		headers                  map[string]string
		landed                   func() bool
	}{
		{"audio preference", http.MethodPut, "/audio-prefs/series-8f2c1a", `{"audio_track_index":3}`, app, func() bool {
			return audio.prefs["p-owner/series-8f2c1a"].AudioTrackIndex == 3 && audio.prefs[other+"/series-8f2c1a"].AudioTrackIndex == fixtureAudioPreference().AudioTrackIndex
		}},
		{"audio preference delete", http.MethodDelete, "/audio-prefs/series-8f2c1a", "", app, func() bool {
			_, own := audio.prefs["p-owner/series-8f2c1a"]
			_, kept := audio.prefs[other+"/series-8f2c1a"]
			return !own && kept
		}},
		{"subtitle preference", http.MethodPut, "/subtitle-prefs/series-8f2c1a", `{"subtitle_language":"eng","subtitle_track_index":0,"subtitle_mode":"always"}`, app, func() bool {
			return subtitles.last != nil && subtitles.last.ProfileID == "p-owner" && subtitles.prefs[other+"/series-8f2c1a"].SubtitleMode == fixtureSubtitlePreference().SubtitleMode
		}},
		{"subtitle preference delete", http.MethodDelete, "/subtitle-prefs/series-8f2c1a", "", app, func() bool {
			_, own := subtitles.prefs["p-owner/series-8f2c1a"]
			_, kept := subtitles.prefs[other+"/series-8f2c1a"]
			return !own && kept
		}},
		{"library playback preference", http.MethodPatch, "/library-playback-prefs/1", `{"audio_language":"eng"}`, app, func() bool {
			return slices.ContainsFunc(library.prefs, func(p userstore.LibraryPlaybackPreference) bool { return p.ProfileID == "p-owner" && p.LibraryID == 1 }) &&
				slices.ContainsFunc(library.prefs, func(p userstore.LibraryPlaybackPreference) bool { return p.ProfileID == other && p.AudioLanguage == "" })
		}},
		{"library playback preference delete", http.MethodDelete, "/library-playback-prefs/1", "", app, func() bool {
			return !slices.ContainsFunc(library.prefs, func(p userstore.LibraryPlaybackPreference) bool { return p.ProfileID == "p-owner" }) &&
				slices.ContainsFunc(library.prefs, func(p userstore.LibraryPlaybackPreference) bool { return p.ProfileID == other })
		}},
		{"ebook reader settings", http.MethodPut, "/ebooks/book/reader-config", `{"config":{"settings":{"theme":"dark"}}}`,
			with(app, "If-Match", ebookConfigTag(1, "p-owner", "book", nil).String()), func() bool {
				return ebook.current != nil && ebook.current.ProfileID == "p-owner" && ebook.current.UserID == 1
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, tc.method, Prefix+tc.path, tc.body, tc.headers)
			if rec.Code < 200 || rec.Code > 299 {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			if !tc.landed() {
				t.Fatal("the write did not land on the acting profile alone")
			}
		})
	}
}

// TestCurrentUserLeavesTheEmailOutForAnotherApp: who the account is stays an
// app's to read, its email does not, so a session another app's key opened
// gets the email member as the shape's "none" (the empty string), and the
// person's own session gets it as before. Catches the email reaching such a
// session again, or leaving the person's own answer.
func TestCurrentUserLeavesTheEmailOutForAnotherApp(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	for token, want := range map[string]string{grantedAppToken: "", memberToken: "laura@example.test"} {
		rec := do(t, h, http.MethodGet, Prefix+"/account/me", "", bearer(token))
		var body Account
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: %d %s", token, rec.Code, rec.Body.String())
		}
		if body.Email != want || body.Username != "laura" {
			t.Fatalf("%s: email %q, username %q", token, body.Email, body.Username)
		}
	}
}

// TestOriginDecisionsTakeAnotherKind: a second kind of session is one more
// OriginDecisions member and its row in originMembers; the gate, the
// registration check and the published extension then judge it without
// changing. This adds a scratch kind in the test only and checks the gate
// refuses it where its decision says so, passes the granted app as before,
// validates the scratch decision and publishes it. Catches any of the four
// reading the granted app's member alone.
func TestOriginDecisionsTakeAnotherKind(t *testing.T) {
	const scratch auth.SessionKind = "scratch_kind"
	scratchDecision := decideRefused("scratch reason")
	saved := originMembers
	t.Cleanup(func() { originMembers = saved })
	originMembers = append(slices.Clone(saved), originMember{scratch, func(OriginDecisions) *SessionDecision { return scratchDecision }})

	decisions := grantedApp(decideAllowed("r"))
	passed := false
	gate := originGate(decisions)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { passed = true }))
	for kind, wantPass := range map[auth.SessionKind]bool{scratch: false, auth.SessionKindGrantedApp: true, "": true} {
		passed = false
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r = r.WithContext(apimw.SetClaims(r.Context(), &auth.Claims{UserID: 1, SessionID: "s", TokenType: auth.TokenTypeAccess, SessionKind: kind}))
		rec := httptest.NewRecorder()
		gate.ServeHTTP(rec, r)
		if passed != wantPass || !wantPass && rec.Code != http.StatusForbidden {
			t.Fatalf("kind %q: passed %v, status %d", kind, passed, rec.Code)
		}
	}
	if got := decisions.byKind()[scratch]; got != scratchDecision {
		t.Fatalf("published decisions lack the scratch kind: %v", decisions.byKind())
	}
	scratchDecision = &SessionDecision{Verdict: VerdictRefused}
	if checkOriginDecisions(Operation{Class: ClassProfileScoped, Origins: decisions}) == nil {
		t.Fatal("a scratch decision without its reason was accepted")
	}
}

// TestDeviceLoginLookupRefusesAnotherApp: the lookup is public, so the origin
// gate does not run on it, and an attached session would let a session
// another app's key opened look up the account's Quick Connect codes and mark
// requests opened. The handler refuses such a session; a caller with no
// session and the person's own session get the lookup as before. Catches the
// handler refusal going missing on an operation no gate covers.
func TestDeviceLoginLookupRefusesAnotherApp(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	const path = Prefix + "/auth/device?code=4821-7730"
	p := requireProblem(t, do(t, h, http.MethodGet, path, "", bearer(grantedAppToken)), TypePermissionDenied)
	if p.Detail != handlers.SessionNotAllowedDetail {
		t.Fatalf("detail %q", p.Detail)
	}
	for name, headers := range map[string]map[string]string{"no session": nil, "password session": bearer(memberToken)} {
		if rec := do(t, h, http.MethodGet, path, "", headers); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// TestDisplayTokenOperationsStayAllowed: the Apple push display-token path
// builds claims with no session kind and runs no origin gate, so an operation
// served through notificationDisplayGateChain must stay allowed for a session
// another app's key opened; a refusal marked there would not be enforced on
// that path. Catches such an operation being marked refused, or own-only,
// without the chain learning to enforce it.
func TestDisplayTokenOperationsStayAllowed(t *testing.T) {
	for _, op := range documentOperations(t) {
		if op.ID != notificationApplePushDisplayOperation {
			continue
		}
		if d := documentedDecision(t, op); d == nil || d.Verdict != VerdictAllowed {
			t.Fatalf("%s is served on the display-token path, which enforces no origin decision; it must stay allowed, got %+v", op.ID, d)
		}
		return
	}
	t.Fatalf("%s is not in the document", notificationApplePushDisplayOperation)
}

// capabilityAllowed reads a capability response's permission answer.
func capabilityAllowed(t *testing.T, h http.Handler, path, token string) (allowed, ok bool) {
	t.Helper()
	rec := do(t, h, http.MethodGet, path, "", with(bearer(token), "X-Profile-Id", "p-owner"))
	var body struct {
		Allowed *bool `json:"allowed"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Allowed == nil {
		return false, false
	}
	return *body.Allowed, true
}

// TestCapabilitiesDoNotOfferRefusedActions: a capability read never reports
// as allowed an action every one of whose operations is refused to the
// session asking. For every capability the document lists with
// x-silo-capability-for, each named operation exists, and where the
// person's own session is told allowed, a session another app's key opened
// is told not allowed when the decisions refuse it all of them. Catches a
// capability that offers such a session a form the gate will refuse, and one
// that names an operation that does not exist.
func TestCapabilitiesDoNotOfferRefusedActions(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.Accounts = passwordChanger{deps.Accounts.(fakeAccounts)}
	wireCapabilityServices(&deps)
	h := newTestHandler(t, deps)
	ops := documentOperations(t)
	byID := map[string]documentOperation{}
	for _, op := range ops {
		byID[op.ID] = op
	}
	exercised := []string{}
	for _, op := range ops {
		raw, ok := op.Raw[extCapabilityFor].([]any)
		if !ok {
			continue
		}
		allRefused := true
		for _, v := range raw {
			id, _ := v.(string)
			governed, ok := byID[id]
			if !ok {
				t.Fatalf("%s names %s, which is not an operation", op.ID, id)
			}
			if d := documentedDecision(t, governed); d == nil || d.Verdict != VerdictRefused {
				allRefused = false
			}
		}
		member, ok := capabilityAllowed(t, h, op.Path, memberToken)
		if !ok || !member {
			continue
		}
		exercised = append(exercised, op.ID)
		app, ok := capabilityAllowed(t, h, op.Path, grantedAppToken)
		if !ok || app == allRefused {
			t.Errorf("%s: another app's session told allowed=%v (ok %v); every named operation refused: %v", op.ID, app, ok, allRefused)
		}
	}
	t.Logf("exercised: %v", exercised)
	for _, want := range []string{"getAccountPasswordCapability", "getNotificationEmailVerificationCapabilities", "getProgressBootstrapCapabilities"} {
		if !slices.Contains(exercised, want) {
			t.Errorf("%s was not exercised: the person's own session was not told allowed", want)
		}
	}
}

// wireCapabilityServices gives the capability reads the services they ask,
// so the person's own session is told allowed where the server offers it.
func wireCapabilityServices(deps *Dependencies) {
	deps.NotificationEmailVerification = &fakeEmailVerification{current: true, dispatch: true}
	deps.ProgressBootstrap = &fakeBootstrap{}
	deps.CursorSecret = []byte("synthetic-shared-bootstrap-secret")
	deps.Downloads = availableDownloads{}
	deps.SubtitleSync = availableSubtitleSync{}
	deps.SubtitleAI = availableSubtitleAI{}
	deps.SubtitleProviders = availableSubtitleProviders{}
}

// The services below report themselves available and the caller permitted,
// so a permission member that answers for them is true for the person's own
// session and the rule alone can make it false for another app's.
type availableDownloads struct{ DownloadRegistryService }

func (availableDownloads) Capability(context.Context, int) (downloads.Capability, error) {
	return downloads.Capability{Enabled: true, DownloadAllowed: true, TranscodeUserAllowed: true}, nil
}

func (availableDownloads) ListPage(context.Context, int, string, string, *downloads.RegistryPosition, int, catalogpkg.AccessFilter) (downloads.RegistryPage, error) {
	return downloads.RegistryPage{}, nil
}

type availableSubtitleSync struct{ SubtitleSyncAPI }

func (availableSubtitleSync) SyncAvailable() bool                  { return true }
func (availableSubtitleSync) AutoSyncEnabled(context.Context) bool { return true }
func (availableSubtitleSync) ExternalSyncAvailable() bool          { return true }

type availableSubtitleAI struct{}

func (availableSubtitleAI) SubtitleAIStatus(context.Context) handlers.SubtitleAIStatusView {
	return handlers.SubtitleAIStatusView{Enabled: true}
}

type availableSubtitleProviders struct{}

func (availableSubtitleProviders) SubtitleProviderStatus() handlers.SubtitleProviderStatusView {
	return handlers.SubtitleProviderStatusView{SchemaVersion: 1, Enabled: true, Providers: []string{"example"}}
}

// TestRefusedOperationsDeclareTheir403: an operation that refuses, or limits
// to its own things, some judged kind of session answers that session 403,
// so the document declares 403 for it, whatever else it declares. Catches a
// refusal the gate enforces but the contract does not document, as on an
// authenticated operation with no demo restriction and no profile.
func TestRefusedOperationsDeclareTheir403(t *testing.T) {
	for _, op := range documentOperations(t) {
		d := documentedDecision(t, op)
		if d == nil || (d.Verdict != VerdictRefused && d.Verdict != VerdictOwnOnly) {
			continue
		}
		responses, _ := op.Raw["responses"].(map[string]any)
		if _, ok := responses["403"]; !ok {
			t.Errorf("%s %s (%s) is %s for another app's session but declares no 403", op.Method, op.Path, op.ID, d.Verdict)
		}
	}
}

// recordingPluginContent records the requests the plugin-content mounts hand
// to the content handler.
type recordingPluginContent struct{ served []string }

func (r *recordingPluginContent) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.served = append(r.served, req.Method+" "+req.URL.Path)
	w.WriteHeader(http.StatusNoContent)
}
func (*recordingPluginContent) ContentAvailable() bool { return true }

// TestPluginContentMountsAllReachTheContentHandler: the plugin-content mounts
// sit outside the operation registry, so no origin gate runs on them; what
// holds a session another app's key opened there is the content handler's
// access resolver, which answers it as no session. Every mount pattern and
// method in the closed list reaches that one handler (which resolves access
// before the proxy for pages and assets, TestContentHandlerResolvesEveryRequest
// in internal/plugins). Catches a mount added that serves without it.
func TestPluginContentMountsAllReachTheContentHandler(t *testing.T) {
	content := &recordingPluginContent{}
	deps := parityDeps(false)
	deps.PluginContent = content
	h := newTestHandler(t, deps)
	for _, mount := range describePluginContent().Mounts {
		path := strings.ReplaceAll(strings.ReplaceAll(mount.Path, "{installation_id}", "1"), "*", "asset.txt")
		for _, method := range mount.Methods {
			before := len(content.served)
			req := httptest.NewRequest(method, path, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if len(content.served) != before+1 {
				t.Errorf("%s %s did not reach the content handler: %d", method, mount.Path, rec.Code)
			}
		}
	}
}

// attachedRoomRead answers a room whose member, the account and profile
// asking, has the person's own device's stream attached.
type attachedRoomRead struct{}

func (attachedRoomRead) ReadWatchTogetherRoom(context.Context, string, int, string, string) (watchtogether.Snapshot, string, error) {
	return watchtogether.Snapshot{RoomID: "room", Code: "ABCD", AnchorUpdatedAt: "2026-01-02T03:04:05Z", AttachedSessionID: "phone-stream",
		SelfRole: watchtogether.MemberRoleHost, SelfCanManageRoom: true, SelfCanControlTransport: true, InvitePath: "/rooms/join?token=T"}, "proof", nil
}

func (r attachedRoomRead) JoinWatchTogetherRoom(ctx context.Context, user int, profile string, _ watchtogether.JoinInput) (watchtogether.Snapshot, string, error) {
	return r.ReadWatchTogetherRoom(ctx, "room", user, profile, "")
}

// TestRoomReadLeavesOutAnotherDevicesStream: a Watch Together member is the
// account and profile, so the room read and join name the stream attached to it,
// which may be the person's own device's, and the powers of the profile's
// seat (the host's controls and invite link, transport control). A session
// another app's key opened is told neither that playback session id nor
// powers it is refused; the role still names the seat. The person's own
// session is told all of it.
// Catches another device's id reaching such a session through the room read.
func TestRoomReadLeavesOutAnotherDevicesStream(t *testing.T) {
	deps := parityDeps(false)
	deps.WatchTogetherRoomRead = attachedRoomRead{}
	deps.WatchTogetherJoin = attachedRoomRead{}
	h := newTestHandler(t, deps)
	for _, tc := range []struct{ route, token, want string }{
		{"read", grantedAppToken, ""}, {"read", memberToken, "phone-stream"},
		{"join", grantedAppToken, ""}, {"join", memberToken, "phone-stream"},
	} {
		token, want := tc.route+" "+tc.token, tc.want
		headers := with(bearer(tc.token), "X-Profile-Id", "p-owner")
		var rec *httptest.ResponseRecorder
		if tc.route == "read" {
			rec = do(t, h, http.MethodGet, Prefix+"/watch-together/rooms/room", "", with(headers, "X-Room-Token", "proof"))
		} else {
			rec = do(t, h, http.MethodPost, Prefix+"/watch-together/join", `{"code":"ABCD"}`, headers)
		}
		var body struct {
			Room struct {
				AttachedSessionID string `json:"attached_session_id"`
				SelfRole          string `json:"self_role"`
				Manage            bool   `json:"self_can_manage_room"`
				Control           bool   `json:"self_can_control_transport"`
				InvitePath        string `json:"invite_path"`
			} `json:"room"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: %d %s", token, rec.Code, rec.Body.String())
		}
		powers := want != ""
		if body.Room.AttachedSessionID != want || body.Room.Manage != powers || body.Room.Control != powers || (body.Room.InvitePath != "") != powers {
			t.Fatalf("%s: %+v", token, body.Room)
		}
		if body.Room.SelfRole != string(watchtogether.MemberRoleHost) {
			t.Fatalf("%s: role %q, want the seat's host", token, body.Room.SelfRole)
		}
	}
}

// TestPermissionGatingNothingIsLeftOutForAnotherApp: an account's permissions
// are listed for a session another app's key opened only while an operation
// the permission gates is open to it. A permission registered against no
// operation is a power checked only by hand, so such a session is not told of
// it; the person's own session is. Catches the account view telling such a
// session of a power nothing in the decisions covers.
func TestPermissionGatingNothingIsLeftOutForAnotherApp(t *testing.T) {
	reg := &Registry{}
	reg.recordOrigins("openOperation", grantedApp(decideAllowed("r")))
	reg.permissionOps = map[string][]string{"gates_an_open_operation": {"openOperation"}}
	view := handlers.UserView{PolicyPermissions: []string{"gates_an_open_operation", "gates_nothing"}}
	for kind, want := range map[auth.SessionKind][]Permission{
		auth.SessionKindGrantedApp: {"gates_an_open_operation"},
		"":                         {"gates_an_open_operation", "gates_nothing"},
	} {
		if got := reg.accountForSession(view, kind).Permissions; !slices.Equal(got, want) {
			t.Errorf("kind %q: permissions %v, want %v", kind, got, want)
		}
	}
}

func TestGrantedAppViewerPermissions(t *testing.T) {
	decisions := map[string]Verdict{}
	for _, op := range documentOperations(t) {
		if d := documentedDecision(t, op); d != nil {
			decisions[op.ID] = d.Verdict
		}
	}
	for verdict, operations := range map[Verdict][]string{
		VerdictAllowed: {"createRequest", "getRequestStatus", "searchRequestMedia", "getRequest",
			"searchSubtitles", "downloadSubtitle", "uploadSubtitle", "createCollection", "reorderCollectionItems",
			"uploadCollectionPoster", "importMDBListCollection", "importTMDBCollection", "importTMDBListCollection",
			"refreshCatalogItemTrailers", "refreshPerson", "markNotificationRead"},
		VerdictOwnOnly: {"createDownloads", "listDownloads", "deleteDownload", "createDownloadSubscription", "cancelRequest"},
		VerdictRefused: {"setFileMarkers", "setItemMarkers", "clearFileMarkerSegment", "deleteStoredSubtitle", "setSubtitleTiming", "createSubtitleAIJob", "translateCatalogItemDescription", "registerPushDevice", "listMyMDBListLists", "listDevices"},
	} {
		for _, id := range operations {
			if decisions[id] != verdict {
				t.Errorf("%s: got %q, want %q", id, decisions[id], verdict)
			}
		}
	}
}

func TestGrantedAppDownloadsUseTheInstallation(t *testing.T) {
	deps := pilotDeps(nil, nil)
	service := &fakeDownloadRegistry{}
	deps.Downloads = service
	deps.DownloadProxyDelivery = func() bool { return true }
	create := &fakeDownloadCreation{row: &downloads.Download{ID: "entry", ContentID: "movie", MediaFileID: 42, Revision: 1, CreatedAt: fixedTime()}}
	deps.DownloadCreation = create
	h := newTestHandler(t, deps)
	app := with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")
	for _, device := range []string{"", "phone", "silo-app-81935ff8-8ffb-45b4-9bd0-0ed2718e726f"} {
		rec := do(t, h, http.MethodGet, Prefix+"/downloads", "", with(app, "X-Silo-Device-Id", device))
		if rec.Code != http.StatusOK || service.device != "silo-app-c4204763-b629-4e49-82b3-e7a472ad4f78" || service.profile != "p-owner" {
			t.Errorf("device %q: status %d, profile %q, device %q", device, rec.Code, service.profile, service.device)
		}
	}
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/downloads", "", with(bearer(keylessAppToken), "X-Profile-Id", "p-owner")), TypePermissionDenied)
	rec := do(t, h, http.MethodPost, Prefix+"/downloads", `{"content_id":"movie","media_file_id":"42","expected_revision":0}`, with(app, "X-Silo-Device-Name", "Living Room TV"))
	if rec.Code != http.StatusAccepted || create.req.DeviceID != service.device || create.req.DeviceName != "Third-party · Example Player" {
		t.Errorf("create: %d, device %q %q", rec.Code, create.req.DeviceID, create.req.DeviceName)
	}
	rec = do(t, h, http.MethodGet, Prefix+"/capabilities/downloads", "", app)
	var capability DownloadCapability
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &capability) != nil || !capability.DownloadAllowed || capability.ProxyDelivery {
		t.Fatalf("download capability %d: %s", rec.Code, rec.Body.String())
	}
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/downloads", "", with(owner, "X-Silo-Device-Id", service.device)), TypePermissionDenied)
}
