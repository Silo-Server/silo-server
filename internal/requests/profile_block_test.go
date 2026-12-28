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
		"request": func(s *Service, v Viewer) error { return s.CheckTitleAccess(ctx, v, MediaTypeMovie, 550) },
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
			if err := run(service, parentViewer); err != nil {
				t.Fatalf("allowed profile on the same account: %v", err)
			}
		})
	}
}

func TestBlockedProfileCanOnlySeeOwnRequests(t *testing.T) {
	service := newProfileBlockService(newFakeStore())
	for _, v := range []Viewer{parentViewer, kidViewer} {
		all, err := service.SeesHousehold(t.Context(), v)
		if err != nil || all != (v == parentViewer) {
			t.Fatalf("profile %s: SeesHousehold = %v, %v", v.ProfileID, all, err)
		}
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
