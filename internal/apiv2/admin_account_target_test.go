package apiv2

import "testing"

// An admin-on-user capability flag is true only when every service its
// operations call is wired: with no cursor secret the catalog and collection
// pages could not mint a cursor, and with no avatar store an upload is 503,
// so those flags turn off rather than promise a 503.
func TestAdminProfileCapabilitiesFollowTheirDependencies(t *testing.T) {
	flags := func(deps Dependencies) AdminAccountCapabilitiesOutputBody {
		var out AdminAccountCapabilitiesOutputBody
		(&Registry{deps: deps}).adminProfileCapabilities(&out)
		return out
	}
	deps := fixtureDeps()
	if got := flags(deps); !got.ProfileCatalog || !got.ProfileAvatarWrites {
		t.Fatalf("fixture deps: profile_catalog %v, profile_avatar_writes %v; want both true", got.ProfileCatalog, got.ProfileAvatarWrites)
	}

	noSecret := fixtureDeps()
	noSecret.CursorSecret = nil
	if got := flags(noSecret); got.ProfileCatalog || got.ProfileCollections || got.ProfileSectionBaseline {
		t.Errorf("no cursor secret: profile_catalog %v, profile_collections %v, profile_section_baseline %v; want all false",
			got.ProfileCatalog, got.ProfileCollections, got.ProfileSectionBaseline)
	}

	noAvatars := fixtureDeps()
	noAvatars.Profiles = &fakeProfiles{noAvatarStore: true}
	if got := flags(noAvatars); got.ProfileAvatarWrites {
		t.Error("no avatar store: profile_avatar_writes true, want false")
	}
}
