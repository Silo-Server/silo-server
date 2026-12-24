package apiv2

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"net/http"
	"path/filepath"
	"testing"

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

func avatarForm(contentType, data string) (string, string) {
	return fixtureMultipart("avatar", "me.img", contentType, data), fixtureMultipartType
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
