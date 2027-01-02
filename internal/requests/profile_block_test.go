package requests

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/requests/discoverrows"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// profileBlockStores serves the household's profiles to the request service.
// Only GetProfile is implemented; the gate reads nothing else.
type profileBlockStores struct {
	profiles map[string]*userstore.Profile
	err      error
}

func (p profileBlockStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	return profileBlockStore{stores: p}, nil
}

func (profileBlockStores) Close() error { return nil }

type profileBlockStore struct {
	userstore.UserStore
	stores profileBlockStores
}

func (s profileBlockStore) GetProfile(_ context.Context, id string) (*userstore.Profile, error) {
	if s.stores.err != nil {
		return nil, s.stores.err
	}
	return s.stores.profiles[id], nil
}

// One account, two profiles: the parent may request, the kid is blocked.
func newProfileBlockService(store *fakeStore) *Service {
	service := newTestServiceWithTMDB(store, &fakeTMDBClient{
		page:         &tmdb.MediaPage{Page: 1, TotalPages: 1},
		discoverPage: &tmdb.MediaPage{Page: 1, TotalPages: 1},
		detail:       &tmdb.MediaDetail{ID: 550},
	})
	service.SetGroupPolicyProvider(requestGroupProvider{group: &access.GroupPolicy{RequestsAllowed: true}})
	service.SetProfileStores(profileBlockStores{profiles: map[string]*userstore.Profile{
		"parent": {ID: "parent"},
		"kid":    {ID: "kid", RequestsBlocked: true},
	}})
	return service
}

var (
	parentViewer = Viewer{UserID: 1, ProfileID: "parent"}
	kidViewer    = Viewer{UserID: 1, ProfileID: "kid"}
)

// A blocked profile is refused by every request and discovery operation,
// while another profile on the same account keeps them.
func TestBlockedProfileIsKeptOutOfRequestsAndDiscovery(t *testing.T) {
	ctx := context.Background()
	operations := map[string]func(*Service, Viewer) error{
		"capability": func(s *Service, v Viewer) error {
			allowed, err := s.RequestCapabilityAllowed(ctx, v)
			if err == nil && !allowed {
				return ErrForbidden
			}
			return err
		},
		"create": func(s *Service, v Viewer) error {
			_, err := s.CreateRequest(ctx, v, CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 550, Title: "Fight Club"})
			return err
		},
		"follow": func(s *Service, v Viewer) error {
			_, err := s.Follow(ctx, v, FollowTarget{MediaType: MediaTypeMovie, TMDBID: 550})
			if errors.Is(err, ErrNotRequested) {
				// Nothing to follow is past the gate.
				return nil
			}
			return err
		},
		"search": func(s *Service, v Viewer) error {
			_, err := s.Search(ctx, v, "fight", MediaTypeMovie, 1)
			return err
		},
		"discover rows": func(s *Service, v Viewer) error {
			_, err := s.DiscoverRows(ctx, v)
			return err
		},
		"discover row": func(s *Service, v Viewer) error {
			_, err := s.DiscoverRow(ctx, v, discoverrows.DefaultRows()[0].ID, 1)
			return err
		},
		"detail": func(s *Service, v Viewer) error {
			_, err := s.GetDetail(ctx, v, MediaTypeMovie, 550)
			return err
		},
		"studios": func(s *Service, v Viewer) error {
			_, err := s.ListStudios(ctx, v)
			return err
		},
		"networks": func(s *Service, v Viewer) error {
			_, err := s.ListNetworks(ctx, v)
			return err
		},
		"genres": func(s *Service, v Viewer) error {
			_, err := s.ListGenres(ctx, v)
			return err
		},
		"browse studio": func(s *Service, v Viewer) error {
			_, err := s.BrowseStudio(ctx, v, BundledStudios[0].Slug, "", 1)
			return err
		},
		"browse network": func(s *Service, v Viewer) error {
			_, err := s.BrowseNetwork(ctx, v, BundledNetworks[0].Slug, "", 1)
			return err
		},
		"browse genre": func(s *Service, v Viewer) error {
			_, err := s.BrowseGenre(ctx, v, BundledGenres[0].Slug, MediaTypeMovie, "", 1)
			return err
		},
	}
	for name, run := range operations {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			service := newProfileBlockService(store)
			if err := run(service, kidViewer); !errors.Is(err, ErrForbidden) {
				t.Fatalf("blocked profile: err = %v, want ErrForbidden", err)
			}
			if len(store.created) != 0 {
				t.Fatalf("blocked profile created %d requests", len(store.created))
			}
			if err := run(service, parentViewer); err != nil {
				t.Fatalf("allowed profile on the same account: %v", err)
			}
		})
	}
}

// The status and the capability together tell a blocked profile, which loses
// discovery, from an account that may not request, which keeps it: neither
// may request, and only the first reports the profile's block.
func TestFeatureStatusTellsProfileBlockFromAccountRefusal(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name             string
		viewer           Viewer
		group            access.GroupPolicy
		limit            *UserLimit
		allowed, blocked bool
	}{
		{name: "allowed", viewer: parentViewer, group: access.GroupPolicy{RequestsAllowed: true}, allowed: true},
		{name: "account refused by policy", viewer: parentViewer},
		{name: "account refused by limit", viewer: parentViewer, group: access.GroupPolicy{RequestsAllowed: true}, limit: &UserLimit{LimitMode: LimitModeBlocked}},
		{name: "account refused by approval", viewer: parentViewer, group: access.GroupPolicy{RequestsAllowed: true}, limit: &UserLimit{ApprovalMode: ApprovalModeBlocked}},
		{name: "profile blocked", viewer: kidViewer, group: access.GroupPolicy{RequestsAllowed: true}, blocked: true},
		{name: "profile blocked on a refused account", viewer: kidViewer, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.limit = tc.limit
			service := newProfileBlockService(store)
			service.SetGroupPolicyProvider(requestGroupProvider{group: &tc.group})
			status, err := service.GetFeatureStatus(ctx, tc.viewer)
			if err != nil {
				t.Fatalf("GetFeatureStatus: %v", err)
			}
			allowed, err := service.RequestCapabilityAllowed(ctx, tc.viewer)
			if err != nil {
				t.Fatalf("RequestCapabilityAllowed: %v", err)
			}
			if !status.RequestsEnabled || allowed != tc.allowed || status.ProfileRequestsBlocked != tc.blocked {
				t.Fatalf("enabled=%v allowed=%v blocked=%v, want true, %v, %v", status.RequestsEnabled, allowed, status.ProfileRequestsBlocked, tc.allowed, tc.blocked)
			}
		})
	}
}

// A blocked profile still reads the requests it made before the block, and
// only those: the account's other profiles' requests are TMDB titles the
// block keeps it out of. An allowed profile keeps the account's list.
func TestBlockedProfileKeepsItsRequestList(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	service := newProfileBlockService(store)
	own := &Request{ID: "req-1", MediaType: MediaTypeMovie, TMDBID: 550, RequestedByUserID: 1, RequestedByProfileID: "kid", Status: StatusPending, Outcome: OutcomeActive}
	parents := &Request{ID: "req-2", MediaType: MediaTypeMovie, TMDBID: 603, RequestedByUserID: 1, RequestedByProfileID: "parent", Status: StatusPending, Outcome: OutcomeActive}
	store.requests[own.ID] = own
	store.requests[parents.ID] = parents
	store.mine = []*Request{parents, own}

	ids := func(reqs []*Request) []string {
		out := make([]string, 0, len(reqs))
		for _, req := range reqs {
			out = append(out, req.ID)
		}
		return out
	}
	listed, err := service.ListMine(ctx, kidViewer, ListFilter{RequestedByProfileID: "parent"})
	if err != nil || len(listed) != 1 || listed[0].ID != own.ID {
		t.Fatalf("blocked ListMine = %v, %v; want only req-1", ids(listed), err)
	}
	if listed, err = service.ListMine(ctx, parentViewer, ListFilter{}); err != nil || len(listed) != 2 {
		t.Fatalf("allowed ListMine = %v, %v; want the account's two", ids(listed), err)
	}

	if _, err := service.GetRequest(ctx, kidViewer, own.ID); err != nil {
		t.Fatalf("GetRequest own: %v", err)
	}
	if _, err := service.GetRequest(ctx, kidViewer, parents.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("GetRequest another profile's: err = %v, want ErrForbidden", err)
	}
	if _, err := service.Cancel(ctx, kidViewer, parents.ID, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Cancel another profile's: err = %v, want ErrForbidden", err)
	}
	if _, err := service.GetRequest(ctx, parentViewer, own.ID); err != nil {
		t.Fatalf("allowed profile GetRequest another profile's: %v", err)
	}
}

// A profile that no longer exists fails closed, and a store error is
// reported rather than read as allowed.
func TestProfileBlockFailsClosed(t *testing.T) {
	ctx := context.Background()
	service := newProfileBlockService(newFakeStore())
	if _, err := service.Search(ctx, Viewer{UserID: 1, ProfileID: "gone"}, "fight", MediaTypeMovie, 1); !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing profile: err = %v, want ErrForbidden", err)
	}

	broken := errors.New("store down")
	service.SetProfileStores(profileBlockStores{err: broken})
	if _, err := service.Search(ctx, parentViewer, "fight", MediaTypeMovie, 1); !errors.Is(err, broken) {
		t.Fatalf("store error: err = %v, want it reported", err)
	}
	if allowed, err := service.RequestCapabilityAllowed(ctx, parentViewer); !errors.Is(err, broken) || allowed {
		t.Fatalf("capability on a store error: allowed=%v err=%v", allowed, err)
	}
}
