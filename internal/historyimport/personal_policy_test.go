package historyimport

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type policySettings map[string]string

func (s policySettings) Get(_ context.Context, key string) (string, error) {
	if value, ok := s["error"]; ok {
		return "", errors.New(value)
	}
	return s[key], nil
}

func policyService(mode string) *Service {
	return &Service{personalPolicy: NewPersonalPolicyReader(policySettings{SettingPersonalImports: mode})}
}

// Each personal run shape is admitted or refused by the policy alone: only
// the predefined Emby and Plex sources count as sources an admin set up.
func TestPersonalPolicyAdmitsRunsByMode(t *testing.T) {
	requests := map[string]struct {
		input       CreateRunInput
		adminSource bool
	}{
		"emby saved source":                  {CreateRunInput{Source: SourceTypeEmby, SourceID: 3, Username: "u"}, true},
		"plex saved source":                  {CreateRunInput{Source: SourceTypePlex, SourceID: 3, PlexToken: "t"}, true},
		"emby connect":                       {CreateRunInput{Source: SourceTypeEmby, ConnectSessionID: "s", ServerID: "x"}, false},
		"emby server address":                {CreateRunInput{Source: SourceTypeEmby, ServerURL: "https://emby.example.test", Username: "u"}, false},
		"jellyfin":                           {CreateRunInput{Source: SourceTypeJellyfin, JellyfinBaseURL: "https://jf.example.test", JellyfinUsername: "u", JellyfinPassword: "p"}, false},
		"plex own address":                   {CreateRunInput{Source: SourceTypePlex, PlexBaseURL: "https://8.8.8.8", PlexToken: "t"}, false},
		"plex address and source":            {CreateRunInput{Source: SourceTypePlex, SourceID: 3, PlexBaseURLs: []string{"https://8.8.8.8"}, PlexToken: "t"}, false},
		"plex sign-in session":               {CreateRunInput{Source: SourceTypePlex, PlexSessionID: "s", PlexServerID: "x"}, false},
		"plex saved source, sign-in session": {CreateRunInput{Source: SourceTypePlex, SourceID: 3, PlexSessionID: "s"}, true},
	}
	for _, mode := range []string{"", PersonalImportsOwnServers, PersonalImportsAdminSources, PersonalImportsOff} {
		for name, request := range requests {
			err := policyService(mode).admitPersonalRun(t.Context(), request.input)
			var want error
			switch {
			case mode == PersonalImportsOff:
				want = ErrPersonalImportsOff
			case mode == PersonalImportsAdminSources && !request.adminSource:
				want = ErrPersonalSourceNotAllowed
			}
			if !errors.Is(err, want) || (want == nil && err != nil) {
				t.Errorf("mode %q, %s: err = %v, want %v", mode, name, err, want)
			}
		}
	}
}

// A refused run never reaches the server the person named, nor the
// database.
func TestCreateRunRefusedByPolicyContactsNothing(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.NotFound(w, nil)
	}))
	defer upstream.Close()
	for _, mode := range []string{PersonalImportsAdminSources, PersonalImportsOff} {
		svc := policyService(mode)
		svc.jellyfin = NewJellyfinClient()
		svc.localNetwork = allowLocalNetworkForEveryone()
		_, err := svc.CreateRun(t.Context(), 1, CreateRunInput{ProfileID: "p", Source: SourceTypeJellyfin, JellyfinBaseURL: upstream.URL, JellyfinUsername: "u", JellyfinPassword: "p"})
		if _, refused := PersonalPolicyMessage(err); !refused {
			t.Errorf("mode %q: err = %v, want a policy refusal", mode, err)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("refused runs sent %d requests to the named server", n)
	}
}

// Emby Connect and plex.tv sign-ins list the person's own servers, so they
// need own servers allowed; the admin's source list needs personal imports
// on.
func TestPersonalSignInsAndSourcesFollowPolicy(t *testing.T) {
	ctx := t.Context()
	for _, mode := range []string{PersonalImportsAdminSources, PersonalImportsOff} {
		svc := policyService(mode)
		checks := map[string]error{}
		_, checks["emby connect"] = svc.LoginConnect(ctx, 1, LoginConnectInput{Username: "u", Password: "p"})
		_, checks["plex pin"] = svc.CreatePlexPin(ctx, 1)
		_, checks["plex check"] = svc.CheckPlexPin(ctx, 1, "session")
		for name, err := range checks {
			if _, refused := PersonalPolicyMessage(err); !refused {
				t.Errorf("mode %q, %s: err = %v, want a policy refusal", mode, name, err)
			}
		}
	}
	if _, err := policyService(PersonalImportsOff).ListUserSources(ctx); !errors.Is(err, ErrPersonalImportsOff) {
		t.Fatalf("sources with personal imports off: err = %v, want ErrPersonalImportsOff", err)
	}
}

// A stored value the setting would refuse, or a failed read, allows nothing
// it governs.
func TestPersonalPolicyFailsClosed(t *testing.T) {
	policy := ParsePersonalPolicy("everything", "not json")
	if policy.AdminSourcesAllowed() || policy.WatchProviderAllowed("simkl") {
		t.Fatalf("unreadable stored policy allowed imports: %+v", policy)
	}
	svc := &Service{personalPolicy: NewPersonalPolicyReader(policySettings{"error": "settings down"})}
	if err := svc.admitPersonalRun(t.Context(), CreateRunInput{Source: SourceTypeEmby, SourceID: 1, Username: "u"}); !errors.Is(err, ErrPersonalPolicyUnavailable) {
		t.Fatalf("failed policy read: err = %v, want ErrPersonalPolicyUnavailable", err)
	}
	if got := ParsePersonalPolicy("", ""); !got.OwnServersAllowed() || !got.WatchProviderAllowed("simkl") {
		t.Fatalf("unset policy is not today's behavior: %+v", got)
	}
}
