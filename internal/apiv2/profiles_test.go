package apiv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestUpdateProfileOmittedVersusNull(t *testing.T) {
	profiles := &fakeProfiles{view: fixtureProfileView()}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	auth := bearer(memberToken)

	// Omitted: nothing about the avatar or PIN reaches the store.
	rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"is_child":true}`, auth)
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if req := profiles.last.Request; req.Avatar != nil || req.PIN != nil || req.MaxContentRating != nil || req.IsChild == nil || !*req.IsChild {
		t.Fatalf("request = %+v", req)
	}
	// The header is optional on this operation: no active profile.
	if profiles.last.ActiveProfileID != "" {
		t.Fatalf("active profile = %q", profiles.last.ActiveProfileID)
	}

	// Explicit null: the clearing form ("" in the v1 request) is sent.
	rec = do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"avatar":null,"pin":null,"max_content_rating":null,"max_playback_quality":null}`, auth)
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	req := profiles.last.Request
	for name, v := range map[string]*string{"avatar": req.Avatar, "pin": req.PIN, "max_content_rating": req.MaxContentRating, fieldMaxPlaybackQuality: req.MaxPlaybackQuality} {
		if v == nil || *v != "" {
			t.Errorf("%s: want clearing form, got %v", name, v)
		}
	}

	// A value.
	rec = do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"pin":"1234","max_playback_quality":"2160p"}`, auth)
	if rec.Code != 200 || *profiles.last.Request.PIN != "1234" || *profiles.last.Request.MaxPlaybackQuality != "2160p" {
		t.Fatalf("%d %+v", rec.Code, profiles.last.Request)
	}

	// Null on a member that does not admit clearing is a type failure.
	p := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"is_child":null}`, auth), TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != "body.is_child" {
		t.Fatalf("errors = %+v", p.Errors)
	}
}

func TestUpdateProfileValidation(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	auth := bearer(memberToken)
	for _, tc := range []struct{ body, location, code string }{
		// quality_preference and subtitle_mode are free-form until their
		// vocabulary is ratified (#135): v1 never validated them and the
		// clients send values outside any inferred enum, so only length is
		// bounded. max_playback_quality has server constants and stays strict.
		{`{"subtitle_mode":"` + strings.Repeat("s", 33) + `"}`, "body.subtitle_mode", codeOutOfRange},
		{`{"quality_preference":"` + strings.Repeat("q", 33) + `"}`, "body.quality_preference", codeOutOfRange},
		{`{"max_playback_quality":"4K"}`, "body.max_playback_quality", codeInvalidEnum},
		{`{"nickname":"x"}`, "body.nickname", codeUnknownField},
		{`{"name":""}`, "body.name", codeOutOfRange},
		{`{"allowed_library_ids":["x"]}`, "body.allowed_library_ids", codeInvalid},
		// A repeated identifier would abort the store's primary-key insert;
		// it is the client's error, answered before the store sees it.
		{`{"allowed_library_ids":["1","1"]}`, "body.allowed_library_ids", codeInvalid},
		// An id no library carries would hit the store's foreign key (a 500
		// on Postgres) or persist dangling where no key is enforced.
		{`{"allowed_library_ids":["1","9"]}`, "body.allowed_library_ids", codeInvalid},
		// Only null clears the PIN: "" must never reach the store as the
		// clearing sentinel, and bcrypt refuses more than 72 bytes.
		{`{"pin":""}`, locationPIN, codeOutOfRange},
		{`{"pin":"` + strings.Repeat("7", 73) + `"}`, locationPIN, codeOutOfRange},
		{`{"pin":"` + strings.Repeat("é", 37) + `"}`, locationPIN, codeOutOfRange}, // 37 runes, 74 bytes
	} {
		p := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", tc.body, auth), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != tc.location || p.Errors[0].Code != tc.code {
			t.Errorf("%s: errors = %+v", tc.body, p.Errors)
		}
	}
	long := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"pin":"`+strings.Repeat("é", 37)+`"}`, auth), TypeValidationFailed)
	if len(long.Errors) != 1 || long.Errors[0].Detail != "PIN must be at most 72 bytes" {
		t.Errorf("long pin detail: errors = %+v", long.Errors)
	}
	// A 72-byte PIN is the longest bcrypt accepts and reaches the store intact.
	profiles := &fakeProfiles{view: fixtureProfileView()}
	h = newTestHandler(t, pilotDeps(nil, profiles))
	// Values the clients send today (web onboarding, Android, Apple) reach
	// the store unchanged.
	if rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"quality_preference":"1080p","subtitle_mode":"forced_only"}`, auth); rec.Code != 200 {
		t.Errorf("client vocabulary: %d %s", rec.Code, rec.Body.String())
	} else if req := profiles.last.Request; req.QualityPreference == nil || *req.QualityPreference != "1080p" || req.SubtitleMode == nil || *req.SubtitleMode != "forced_only" {
		t.Errorf("client vocabulary: request = %+v", req)
	}
	if rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"pin":"`+strings.Repeat("7", 72)+`"}`, auth); rec.Code != 200 || profiles.last.Request.PIN == nil || len(*profiles.last.Request.PIN) != 72 {
		t.Errorf("72-byte pin: %d %s", rec.Code, rec.Body.String())
	}
	dup := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"allowed_library_ids":["2","3","2"]}`, auth), TypeValidationFailed)
	if len(dup.Errors) != 1 || dup.Errors[0].Detail != "duplicate library identifier" {
		t.Errorf("duplicate detail: errors = %+v", dup.Errors)
	}
	unknown := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"allowed_library_ids":["3","9"]}`, auth), TypeValidationFailed)
	if len(unknown.Errors) != 1 || unknown.Errors[0].Detail != "unknown library identifier: 9" {
		t.Errorf("unknown detail: errors = %+v", unknown.Errors)
	}
	// Every id known: the allowlist reaches the store as parsed.
	if rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"allowed_library_ids":["3","1"]}`, auth); rec.Code != 200 || profiles.last.Request.AllowedLibraryIDs == nil || len(*profiles.last.Request.AllowedLibraryIDs) != 2 {
		t.Errorf("known ids: %d %s", rec.Code, rec.Body.String())
	}
	// An empty allowlist has nothing to look up and clears the list without
	// the library service; a non-empty one needs it.
	deps := pilotDeps(nil, nil)
	deps.Libraries = nil
	h = newTestHandler(t, deps)
	if rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"allowed_library_ids":[]}`, auth); rec.Code != 200 {
		t.Errorf("empty allowlist without library service: %d %s", rec.Code, rec.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"allowed_library_ids":["1"]}`, auth), TypeDependencyUnavailable)
	deps.Libraries = fakeLibraries{err: errStore}
	requireProblem(t, do(t, newTestHandler(t, deps), http.MethodPatch, "/api/v2/profiles/p-owner", `{"allowed_library_ids":["1"]}`, auth), TypeInternalError)
	requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"name": "x"`, auth), TypeMalformedRequest)
	requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/", `{}`, auth), TypeNotFound)
}

func TestUpdateProfileDecisions(t *testing.T) {
	auth := bearer(memberToken)
	profiles := &fakeProfiles{}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	for _, tc := range []struct {
		err  error
		want ProblemType
	}{
		{&handlers.APIError{Status: 404, Code: TypeNotFound.ID, Message: "Profile not found"}, TypeNotFound},
		{&handlers.APIError{Status: 409, Code: "name_conflict", Message: "A profile with this name already exists"}, TypeConflict},
		{&handlers.APIError{Status: 403, Code: "forbidden", Message: "You can only update the active profile's playback preferences"}, TypePermissionDenied},
		{&handlers.APIError{Status: 403, Code: codeProfileManagement, Message: "Profile management requires verifying the primary profile PIN"}, TypeProfileVerificationRequired},
		{&handlers.APIError{Status: 400, Code: "bad_request", Message: "Invalid max_playback_quality", Field: fieldMaxPlaybackQuality}, TypeValidationFailed},
		{&handlers.APIError{Status: 500, Code: TypeInternalError.ID, Message: "Failed to store profile preferences"}, TypeInternalError},
		{errStore, TypeInternalError},
	} {
		*profiles = fakeProfiles{err: tc.err}
		p := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"name":"Laura"}`, auth), tc.want)
		if tc.want == TypeValidationFailed && (len(p.Errors) != 1 || p.Errors[0].Location != "body.max_playback_quality") {
			t.Fatalf("errors = %+v", p.Errors)
		}
		if tc.want == TypeInternalError && p.Detail != "An unexpected error occurred." {
			t.Fatalf("detail leaked: %q", p.Detail)
		}
	}

	// A PIN-locked primary profile manages the household only once its PIN
	// is verified. An API key passes the viewer-access gate without the PIN
	// (SkipPINVerification), and v1 verifyProfileToken still refuses it (no
	// login session, no profile token), so the v2 verifier refuses it too.
	*profiles = fakeProfiles{view: fixtureProfileView(), lockedPrimary: "p-primary-locked"}
	requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"name":"Laura"}`, with(bearer(apiKeyToken), "X-Profile-Id", "p-primary-locked")), TypeProfileVerificationRequired)
	if err := profiles.last.VerifyProfile(&userstore.Profile{ID: "p-primary-locked"}); !errors.Is(err, access.ErrProfileUnverified) {
		t.Fatalf("api key stood in for the PIN: %v", err)
	}
	// The same API key on an unlocked primary needs no PIN and manages the
	// household, as in v1.
	if rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"name":"Laura"}`, with(bearer(apiKeyToken), "X-Profile-Id", "p-primary")); rec.Code != 200 {
		t.Fatalf("api key on unlocked primary: %d %s", rec.Code, rec.Body.String())
	}
	if err := profiles.last.VerifyProfile(&userstore.Profile{ID: "p-primary"}); err != nil {
		t.Fatalf("unlocked primary rejected: %v", err)
	}
	// A login session that presented the profile token is verified.
	if rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"name":"Laura"}`, with(with(bearer(memberToken), "X-Profile-Id", "p-primary-locked"), "X-Profile-Token", "t")); rec.Code != 200 {
		t.Fatalf("session with token: %d %s", rec.Code, rec.Body.String())
	}
	if err := profiles.last.VerifyProfile(&userstore.Profile{ID: "p-primary-locked"}); err != nil {
		t.Fatalf("token-verified primary rejected: %v", err)
	}
}

func TestAvatarCatalogBeforeProfileSelection(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, &fakeProfiles{}))
	const route = "/api/v2/profiles/avatar-catalog"
	if rec := do(t, h, http.MethodGet, route, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous catalog: %d", rec.Code)
	}
	for locale, want := range map[string]string{"fr-CA": "Vache", "invalid_tag!": "Cow"} {
		rec := do(t, h, http.MethodGet, route+"?locale="+locale, "", bearer(memberToken))
		var got profileavatar.AvatarCatalog
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("catalog for %s: %d %s", locale, rec.Code, rec.Body)
		}
		cow := got.Categories[0].Presets[0]
		if cow.ID != "farm-cow" || cow.Label != want || cow.URL != "/profile-avatars/farm-cow.png" {
			t.Errorf("catalog for %s: %+v", locale, cow)
		}
	}
}

func TestListProfiles(t *testing.T) {
	profiles := &fakeProfiles{view: fixtureProfileView(), avatarStore: true}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	// No profile header: the picker calls this before one is selected.
	rec := do(t, h, http.MethodGet, "/api/v2/profiles", "", bearer(memberToken))
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	want := `{"items":[{"id":"p-owner","sync_id":null,"name":"Laura","avatar":"preset:farm-cow","avatar_url":"/profile-avatars/farm-cow.png","avatar_source":"preset","has_pin":false,"is_child":false,"is_primary":true,"max_content_rating":"","max_advisory_age":null,"require_advisory_age":false,"requests_allowed":true,"excluded_tags":[],"quality_preference":"auto","language":"en","preferred_metadata_language":"","subtitle_language":"","subtitle_mode":"auto","auto_skip_intro":true,"auto_skip_credits":false,"auto_skip_recap":false,"auto_play_next_preview":false,"show_forced_subtitles":false,"library_restrictions_enabled":false,"allowed_library_ids":["3"],"max_playback_quality":"1080p","created_at":"2026-01-02T03:04:05.000Z","updated_at":"2026-01-02T03:04:05.000Z"}],"avatar_upload_enabled":true,"max_advisory_age_supported":true,"require_advisory_age_supported":true,"requests_allowed_supported":true,"excluded_tags_supported":true,"farm_avatars_supported":true}` + "\n"
	if rec.Body.String() != want {
		t.Fatalf("body = %s", rec.Body.String())
	}
	// A readable household limit is reported; without one (above) the
	// member is omitted.
	*profiles = fakeProfiles{view: fixtureProfileView(), maxProfiles: 1}
	rec = do(t, h, http.MethodGet, "/api/v2/profiles", "", bearer(memberToken))
	var limited struct {
		MaxProfiles *int `json:"max_profiles"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &limited); err != nil || limited.MaxProfiles == nil || *limited.MaxProfiles != 1 {
		t.Fatalf("limited body = %s (%v)", rec.Body.String(), err)
	}
	// A declared profile is still judged; the offset parameter is unknown.
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/profiles", "", with(bearer(memberToken), "X-Profile-Id", "p-other")), TypeNotFound)
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/profiles?offset=1", "", bearer(memberToken)), TypeValidationFailed)
	requireProblem(t, do(t, h, http.MethodGet, "/api/v2/profiles", "", nil), TypeAuthenticationRequired)
	requireProblem(t, do(t, newTestHandler(t, pilotDeps(nil, &fakeProfiles{err: errors.New("boom")})), http.MethodGet, "/api/v2/profiles", "", bearer(memberToken)), TypeInternalError)
}

func TestDeleteProfile(t *testing.T) {
	profiles := &fakeProfiles{view: fixtureProfileView()}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	auth := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	rec := do(t, h, http.MethodDelete, "/api/v2/profiles/p-owner", "", auth)
	if rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	cmd := profiles.lastDelete
	if cmd == nil || cmd.UserID != 1 || cmd.ProfileID != "p-owner" || cmd.ActiveProfileID != "p-owner" {
		t.Fatalf("command = %+v", cmd)
	}
	if err := cmd.VerifyProfile(&userstore.Profile{ID: "p-owner"}); err != nil {
		t.Fatalf("verified profile rejected: %v", err)
	}
	requireProblem(t, do(t, h, http.MethodDelete, "/api/v2/profiles/p-primary", "", auth), TypeConflict)
	requireProblem(t, do(t, h, http.MethodDelete, "/api/v2/profiles/p-missing", "", auth), TypeNotFound)
	// A PIN-locked primary profile manages the household only once the
	// gate verified it by X-Profile-Token.
	*profiles = fakeProfiles{view: fixtureProfileView(), lockedPrimary: "p-primary-locked"}
	requireProblem(t, do(t, h, http.MethodDelete, "/api/v2/profiles/p-owner", "", with(bearer(memberToken), "X-Profile-Id", "p-primary-locked")), TypeProfileVerificationRequired)
	if rec := do(t, h, http.MethodDelete, "/api/v2/profiles/p-owner", "", with(with(bearer(memberToken), "X-Profile-Id", "p-primary-locked"), "X-Profile-Token", "t")); rec.Code != 204 {
		t.Fatalf("verified: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		err  error
		want ProblemType
	}{
		{&handlers.APIError{Status: http.StatusForbidden, Code: "forbidden", Message: "Profile management requires the primary profile or admin access"}, TypePermissionDenied},
		{errors.New("boom"), TypeInternalError},
	} {
		*profiles = fakeProfiles{err: tc.err}
		requireProblem(t, do(t, h, http.MethodDelete, "/api/v2/profiles/p-owner", "", auth), tc.want)
	}
}

func TestVerifyProfilePIN(t *testing.T) {
	profiles := &fakeProfiles{view: fixtureProfileView()}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	rec := do(t, h, http.MethodPost, "/api/v2/profiles/p-owner/verify-pin", `{"pin":"1234"}`, bearer(memberToken))
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if want := `{"valid":true,"profile_token":"pvt_fixture","expires_at":"2026-01-02T15:04:05.678Z"}` + "\n"; rec.Body.String() != want {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	cmd := profiles.lastVerify
	if cmd == nil || cmd.UserID != 1 || cmd.ProfileID != "p-owner" || cmd.PIN != "1234" || cmd.SessionID == "" {
		t.Fatalf("command = %+v", cmd)
	}
	// A wrong PIN is an answer, not an error; nothing is issued.
	if body := do(t, h, http.MethodPost, "/api/v2/profiles/p-owner/verify-pin", `{"pin":"0000"}`, bearer(memberToken)).Body.String(); body != `{"valid":false,"expires_at":null}`+"\n" {
		t.Fatalf("wrong = %s", body)
	}
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/profiles/p-missing/verify-pin", `{"pin":"1234"}`, bearer(memberToken)), TypeNotFound)
	for _, tc := range []struct{ body, location, code string }{
		{`{}`, locationPIN, codeRequired},
		{`{"pin":""}`, locationPIN, codeOutOfRange},
		{`{"pin":null}`, locationPIN, codeInvalidType},
		{`{"pin":"` + strings.Repeat("é", 37) + `"}`, locationPIN, codeOutOfRange},
		{`{"pin":"1234","remember":true}`, "body.remember", codeUnknownField},
	} {
		p := requireProblem(t, do(t, h, http.MethodPost, "/api/v2/profiles/p-owner/verify-pin", tc.body, bearer(memberToken)), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != tc.location || p.Errors[0].Code != tc.code {
			t.Errorf("%s: errors = %+v", tc.body, p.Errors)
		}
	}
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/profiles/p-owner/verify-pin", `{"pin":"1234"}`, nil), TypeAuthenticationRequired)
	// A declared locked profile is judged even though the header is optional.
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/profiles/p-owner/verify-pin", `{"pin":"1234"}`, with(bearer(memberToken), "X-Profile-Id", "p-locked")), TypeProfileVerificationRequired)
	requireProblem(t, do(t, newTestHandler(t, pilotDeps(nil, &fakeProfiles{err: errors.New("boom")})), http.MethodPost, "/api/v2/profiles/p-owner/verify-pin", `{"pin":"1234"}`, bearer(memberToken)), TypeInternalError)
	// A profile locked after too many wrong PINs is rate_limited with the
	// lockout remainder as Retry-After.
	locked := do(t, newTestHandler(t, pilotDeps(nil, &fakeProfiles{err: handlers.PINLockedError(5 * time.Minute)})), http.MethodPost, "/api/v2/profiles/p-owner/verify-pin", `{"pin":"1234"}`, bearer(memberToken))
	requireProblem(t, locked, TypeRateLimited)
	if got := locked.Header().Get("Retry-After"); got != "300" {
		t.Fatalf("Retry-After = %q, want 300", got)
	}
	unwired := pilotDeps(nil, nil)
	unwired.Profiles = nil
	requireProblem(t, do(t, newTestHandler(t, unwired), http.MethodPost, "/api/v2/profiles/p-owner/verify-pin", `{"pin":"1234"}`, bearer(memberToken)), TypeDependencyUnavailable)
}

func avatarForm(contentType, data string) (string, string) {
	return fixtureMultipart("avatar", "me.img", contentType, data), fixtureMultipartType
}

func TestUploadProfileAvatar(t *testing.T) {
	profiles := &fakeProfiles{view: fixtureProfileView(), avatarStore: true}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	body, ct := avatarForm("image/png", "png-bytes")
	rec := do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", body, with(bearer(memberToken), "Content-Type", ct))
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"avatar":"upload:avatars/1/p-owner/original","avatar_url":"https://s3.example.test/avatars/1/p-owner/256.jpg","avatar_source":"upload"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if up := profiles.lastUpload; up == nil || up.ProfileID != "p-owner" || up.ContentType != "image/png" || up.Size != len("png-bytes") || up.SourceSHA256 != "" {
		t.Fatalf("upload = %+v", up)
	}
	// source_sha256 reaches the service as sent; anything but 64 lower-case
	// hex characters is refused at the field before it.
	source := strings.Repeat("ab", 32)
	withSource := func(value string) string {
		return "--silo-fixture-boundary\r\nContent-Disposition: form-data; name=\"source_sha256\"\r\n\r\n" + value + "\r\n" + body
	}
	if rec := do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", withSource(source), with(bearer(memberToken), "Content-Type", ct)); rec.Code != 200 || profiles.lastUpload.SourceSHA256 != source {
		t.Fatalf("with source_sha256: %d %s, upload = %+v", rec.Code, rec.Body.String(), profiles.lastUpload)
	}
	for _, bad := range []string{strings.ToUpper(source), source[:63], source + "a", strings.Repeat("g", 64)} {
		profiles.lastUpload = nil
		p := requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", withSource(bad), with(bearer(memberToken), "Content-Type", ct)), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != locationBody+".source_sha256" || profiles.lastUpload != nil {
			t.Fatalf("source_sha256 %q: errors = %+v, upload = %+v", bad, p.Errors, profiles.lastUpload)
		}
	}
	// The part's media type is judged by the framework against the declared
	// list; the service's own rejection of an undecodable image lands at the
	// same location.
	gif, _ := avatarForm("image/gif", "gif-bytes")
	p := requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", gif, with(bearer(memberToken), "Content-Type", ct)), TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != locationAvatarPart {
		t.Fatalf("errors = %+v", p.Errors)
	}
	bad, _ := avatarForm("image/png", "not-an-image")
	p = requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", bad, with(bearer(memberToken), "Content-Type", ct)), TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != locationAvatarPart || p.Errors[0].Code != codeInvalid {
		t.Fatalf("errors = %+v", p.Errors)
	}
	// A form without the part, and a form field of another name.
	empty := "--silo-fixture-boundary--\r\n"
	p = requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", empty, with(bearer(memberToken), "Content-Type", ct)), TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != locationAvatarPart || p.Errors[0].Code != codeRequired {
		t.Fatalf("errors = %+v", p.Errors)
	}
	// JSON and a bare multipart type without a boundary are refused before
	// the operation.
	requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", `{"avatar":"x"}`, bearer(memberToken)), TypeUnsupportedMediaType)
	requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", "", bearer(memberToken)), TypeUnsupportedMediaType)
	requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", body, with(bearer(memberToken), "Content-Type", "multipart/form-data")), TypeMalformedRequest)
	// The request limit is the avatar limit plus framing: a form over it is
	// refused before parsing, one under it with a file over the avatar
	// limit is the service's own 413.
	huge, _ := avatarForm("image/png", strings.Repeat("x", maxAvatarFormBytes))
	requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", huge, with(bearer(memberToken), "Content-Type", ct)), TypePayloadTooLarge)
	large, _ := avatarForm("image/png", strings.Repeat("x", maxAvatarBytes+1))
	requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", large, with(bearer(memberToken), "Content-Type", ct)), TypePayloadTooLarge)
	// An avatar exactly at the file limit is accepted even when the client
	// spends most of the framing allowance on its own part headers (a long
	// filename): the request cap covers the documented file limit plus
	// framing, so the file limit is the only limit a valid upload meets.
	atLimit := fixtureMultipart("avatar", strings.Repeat("n", 200<<10)+".png", "image/png", strings.Repeat("x", maxAvatarBytes))
	if rec := do(t, h, http.MethodPut, "/api/v2/profiles/p-owner/avatar", atLimit, with(bearer(memberToken), "Content-Type", ct)); rec.Code != 200 {
		t.Fatalf("avatar at the file limit with 200 KiB of framing: %d %s", rec.Code, rec.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodPut, "/api/v2/profiles/p-missing/avatar", body, with(bearer(memberToken), "Content-Type", ct)), TypeNotFound)
	requireProblem(t, do(t, newTestHandler(t, pilotDeps(nil, &fakeProfiles{view: fixtureProfileView(), noAvatarStore: true})), http.MethodPut, "/api/v2/profiles/p-owner/avatar", body, with(bearer(memberToken), "Content-Type", ct)), TypeDependencyUnavailable)
	requireProblem(t, do(t, newTestHandler(t, pilotDeps(nil, &fakeProfiles{err: errors.New("boom")})), http.MethodPut, "/api/v2/profiles/p-owner/avatar", body, with(bearer(memberToken), "Content-Type", ct)), TypeInternalError)
	// The household check's refusals keep updateProfile's problem types.
	refused := &handlers.APIError{Status: http.StatusForbidden, Code: "forbidden", Message: "You can only change the active profile's avatar"}
	requireProblem(t, do(t, newTestHandler(t, pilotDeps(nil, &fakeProfiles{err: refused})), http.MethodPut, "/api/v2/profiles/p-owner/avatar", body, with(bearer(memberToken), "Content-Type", ct)), TypePermissionDenied)
	unverified := &handlers.APIError{Status: http.StatusForbidden, Code: codeProfileManagement, Message: "Profile management requires verifying the primary profile PIN"}
	requireProblem(t, do(t, newTestHandler(t, pilotDeps(nil, &fakeProfiles{err: unverified})), http.MethodPut, "/api/v2/profiles/p-owner/avatar", body, with(bearer(memberToken), "Content-Type", ct)), TypeProfileVerificationRequired)
}

// TestAvatarWritesActAsTheGatedProfile drives the avatar writes through the
// real viewer gate and profile service: the acting profile is the one the gate
// verified, not the profile in the path. A kids profile may not change a
// PIN-protected member's avatar; before the household check it could.
func TestAvatarWritesActAsTheGatedProfile(t *testing.T) {
	const ref = userstore.AvatarUploadPrefix + "avatars/1/bob/r1/original"
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	form, formType := avatarForm("image/png", img.String())
	// An upload needs an avatar store, whose lock needs Postgres, so an
	// admitted upload would stop at a 503 here; a removal runs without one.
	for _, tc := range []struct{ method, body, contentType string }{
		{http.MethodDelete, "", ""},
		{http.MethodPut, form, formType},
	} {
		t.Run(tc.method, func(t *testing.T) {
			ctx := t.Context()
			db, err := userdb.NewUserDB(filepath.Join(t.TempDir(), "user.db"), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			store := userdb.NewSQLiteUserStore(db.DB)
			for _, p := range []userstore.Profile{
				{ID: "parent", Name: "Parent"},
				{ID: "bob", Name: "Bob", PINHash: hashPIN(t, "1234"), Avatar: ref},
				{ID: "kid", Name: "Kid", MaxContentRating: "PG"},
			} {
				if err := store.CreateProfile(ctx, p); err != nil {
					t.Fatal(err)
				}
			}
			users := &revisionUsers{user: &models.User{ID: 1, Role: "user", Enabled: true, MaxProfiles: new(5)}}
			stores := singleStoreProvider{store: store}
			tokens := access.NewProfileTokenService("avatar-household-test-secret", 0)
			profiles := handlers.NewProfileHandler(stores)
			profiles.UserRepo, profiles.ProfileTokens = users, tokens
			if tc.method == http.MethodPut {
				profiles.Avatars = profileavatar.New(profileavatar.Config{Store: blobstoretest.New()})
			}
			deps := pilotDeps(nil, nil)
			deps.Profiles = profiles
			deps.ViewerAccess = apimw.NewViewerAccessMiddleware(access.NewResolver(users, stores, tokens))
			h := newTestHandler(t, deps)

			headers := with(bearer(memberToken), "X-Profile-Id", "kid")
			if tc.contentType != "" {
				headers = with(headers, "Content-Type", tc.contentType)
			}
			requireProblem(t, do(t, h, tc.method, "/api/v2/profiles/bob/avatar", tc.body, headers), TypePermissionDenied)
			bob, err := store.GetProfile(ctx, "bob")
			if err != nil || bob == nil || bob.Avatar != ref {
				t.Fatalf("bob = %+v, %v; want avatar %q unchanged", bob, err, ref)
			}
		})
	}
}

// TestUploadProfileAvatarChunkedTooLarge sends an oversized form without a
// Content-Length (chunked transfer), so the multipart guard cannot refuse it
// up front and the body cap trips inside the form parser instead. The result
// is still the documented 413, not a malformed-form 400.
func TestUploadProfileAvatarChunkedTooLarge(t *testing.T) {
	profiles := &fakeProfiles{view: fixtureProfileView(), avatarStore: true}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	huge, ct := avatarForm("image/png", strings.Repeat("x", maxAvatarFormBytes))
	// io.MultiReader hides the length from httptest.NewRequest, which only
	// sets ContentLength for the in-memory reader types.
	r := httptest.NewRequest(http.MethodPut, "/api/v2/profiles/p-owner/avatar", io.MultiReader(strings.NewReader(huge)))
	r.TransferEncoding = []string{"chunked"}
	r.Header.Set("Content-Type", ct)
	r.Header.Set("Authorization", "Bearer "+memberToken)
	if r.ContentLength != -1 {
		t.Fatalf("ContentLength = %d, want -1 (unknown length)", r.ContentLength)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	p := requireProblem(t, rec, TypePayloadTooLarge)
	if len(p.Errors) != 0 {
		t.Fatalf("errors = %+v, want none", p.Errors)
	}
	if profiles.lastUpload != nil {
		t.Fatalf("upload = %+v, want none", profiles.lastUpload)
	}
}

// max_advisory_age follows the Patch contract: omitted leaves the limit alone,
// null clears it (0 in the v1 request), and a value sets it. The response
// renders a stored limit as a number and "no limit" as null.
func TestProfileAdvisoryAgeLimit(t *testing.T) {
	view := fixtureProfileView()
	view.MaxAdvisoryAge = 12
	profiles := &fakeProfiles{view: view}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	auth := bearer(memberToken)

	rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"is_child":true}`, auth)
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if got := profiles.last.Request.MaxAdvisoryAge; got != nil {
		t.Fatalf("omitted max_advisory_age reached the store as %d", *got)
	}
	if !strings.Contains(rec.Body.String(), `"max_advisory_age":12,`) {
		t.Fatalf("stored limit not rendered: %s", rec.Body.String())
	}

	rec = do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"max_advisory_age":null}`, auth)
	if got := profiles.last.Request.MaxAdvisoryAge; rec.Code != 200 || got == nil || *got != 0 {
		t.Fatalf("null: %d, request %v", rec.Code, got)
	}

	rec = do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"max_advisory_age":10}`, auth)
	if got := profiles.last.Request.MaxAdvisoryAge; rec.Code != 200 || got == nil || *got != 10 {
		t.Fatalf("value: %d, request %v", rec.Code, got)
	}

	for _, body := range []string{`{"max_advisory_age":0}`, `{"max_advisory_age":22}`, `{"max_advisory_age":"12"}`, `{"max_advisory_age":12.5}`} {
		p := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", body, auth), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != "body.max_advisory_age" {
			t.Errorf("%s: errors = %+v", body, p.Errors)
		}
	}

	rec = do(t, h, http.MethodPost, "/api/v2/profiles", `{"name":"Kid","max_advisory_age":9}`, with(auth, "X-Profile-Id", "p-owner"))
	if rec.Code != 201 || profiles.lastCreate.Request.MaxAdvisoryAge != 9 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	for _, body := range []string{`{"name":"Kid","max_advisory_age":null}`, `{"name":"Kid","max_advisory_age":0}`} {
		p := requireProblem(t, do(t, h, http.MethodPost, "/api/v2/profiles", body, auth), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != "body.max_advisory_age" {
			t.Errorf("%s: errors = %+v", body, p.Errors)
		}
	}
}

// requests_allowed is the wire form of the stored requests block: omitted
// leaves it alone (and creates an allowed profile), a value sets its inverse,
// and null is rejected rather than read as false. The response always
// carries it.
func TestProfileRequestsAllowed(t *testing.T) {
	view := fixtureProfileView()
	view.RequestsBlocked = true
	profiles := &fakeProfiles{view: view}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	auth := bearer(memberToken)

	rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"is_child":true}`, auth)
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	if got := profiles.last.Request.RequestsBlocked; got != nil {
		t.Fatalf("omitted requests_allowed reached the store as %v", *got)
	}
	if !strings.Contains(rec.Body.String(), `"requests_allowed":false,`) {
		t.Fatalf("stored block not rendered: %s", rec.Body.String())
	}

	for _, allowed := range []bool{false, true} {
		body := `{"requests_allowed":false}`
		if allowed {
			body = `{"requests_allowed":true}`
		}
		rec = do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", body, auth)
		if got := profiles.last.Request.RequestsBlocked; rec.Code != 200 || got == nil || *got == allowed {
			t.Fatalf("%s: %d, blocked %v", body, rec.Code, got)
		}
	}

	for _, body := range []string{`{"requests_allowed":null}`, `{"requests_allowed":"false"}`} {
		p := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", body, auth), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != "body.requests_allowed" {
			t.Errorf("%s: errors = %+v", body, p.Errors)
		}
	}

	rec = do(t, h, http.MethodPost, "/api/v2/profiles", `{"name":"Kid"}`, with(auth, "X-Profile-Id", "p-owner"))
	if rec.Code != 201 || profiles.lastCreate.Request.RequestsBlocked {
		t.Fatalf("create without requests_allowed: %d blocked=%v", rec.Code, profiles.lastCreate.Request.RequestsBlocked)
	}
	rec = do(t, h, http.MethodPost, "/api/v2/profiles", `{"name":"Kid","requests_allowed":false}`, with(auth, "X-Profile-Id", "p-owner"))
	if rec.Code != 201 || !profiles.lastCreate.Request.RequestsBlocked {
		t.Fatalf("create with requests_allowed false: %d %s", rec.Code, rec.Body.String())
	}
}

// excluded_tags always renders as an array; on update omitted leaves the
// tags alone, an array replaces them, [] clears them, and null is rejected.
// listProfiles reports the capability.
func TestProfileExcludedTags(t *testing.T) {
	view := fixtureProfileView()
	view.ExcludedTags = []string{"Gore"}
	profiles := &fakeProfiles{view: view}
	h := newTestHandler(t, pilotDeps(nil, profiles))
	auth := bearer(memberToken)

	rec := do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", `{"is_child":true}`, auth)
	if rec.Code != 200 || profiles.last.Request.ExcludedTags != nil {
		t.Fatalf("omitted excluded_tags: %d, request %v", rec.Code, profiles.last.Request.ExcludedTags)
	}
	if !strings.Contains(rec.Body.String(), `"excluded_tags":["Gore"],`) {
		t.Fatalf("stored tags not rendered: %s", rec.Body.String())
	}
	for body, want := range map[string][]string{`{"excluded_tags":["Gore","Late night"]}`: {"Gore", "Late night"}, `{"excluded_tags":[]}`: {}} {
		rec = do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", body, auth)
		if got := profiles.last.Request.ExcludedTags; rec.Code != 200 || got == nil || !slices.Equal(*got, want) {
			t.Fatalf("%s: %d, request %v", body, rec.Code, got)
		}
	}
	for _, body := range []string{`{"excluded_tags":null}`, `{"excluded_tags":"Gore"}`} {
		p := requireProblem(t, do(t, h, http.MethodPatch, "/api/v2/profiles/p-owner", body, auth), TypeValidationFailed)
		if len(p.Errors) != 1 || p.Errors[0].Location != "body.excluded_tags" {
			t.Errorf("%s: errors = %+v", body, p.Errors)
		}
	}

	rec = do(t, h, http.MethodPost, "/api/v2/profiles", `{"name":"Kid","excluded_tags":["Gore"]}`, with(auth, "X-Profile-Id", "p-owner"))
	if rec.Code != 201 || !slices.Equal(profiles.lastCreate.Request.ExcludedTags, []string{"Gore"}) {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}

	view.ExcludedTags = nil
	profiles.view = view
	rec = do(t, h, http.MethodGet, "/api/v2/profiles", "", auth)
	if !strings.Contains(rec.Body.String(), `"excluded_tags":[],`) || !strings.Contains(rec.Body.String(), `"excluded_tags_supported":true`) {
		t.Fatalf("list: %s", rec.Body.String())
	}
}
