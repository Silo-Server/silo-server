package apiv2

import "testing"

// An admin-on-user capability flag is true only when every service its
// operations call is wired: with no avatar store an upload is 503, so
// profile_avatar_writes turns off rather than promise a 503.
func TestAdminProfileCapabilitiesFollowTheirDependencies(t *testing.T) {
	flags := func(deps Dependencies) AdminAccountCapabilitiesOutputBody {
		var out AdminAccountCapabilitiesOutputBody
		(&Registry{deps: deps}).adminProfileCapabilities(&out)
		return out
	}
	if got := flags(fixtureDeps()); !got.ProfileAvatarWrites {
		t.Fatal("fixture deps: profile_avatar_writes false, want true")
	}

	noAvatars := fixtureDeps()
	noAvatars.Profiles = &fakeProfiles{noAvatarStore: true}
	if got := flags(noAvatars); got.ProfileAvatarWrites {
		t.Error("no avatar store: profile_avatar_writes true, want false")
	}
}
