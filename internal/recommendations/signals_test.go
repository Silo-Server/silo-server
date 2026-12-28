package recommendations

import (
	"context"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakeSignalRepo answers the signal reads the kept tests reach; any other call
// panics on the nil embedded interface.
type fakeSignalRepo struct{ signalRepo }

func (r *fakeSignalRepo) GetWatchedItemIDSet(context.Context, int, string) (map[string]struct{}, error) {
	return nil, nil
}

func (r *fakeSignalRepo) GetFavoriteItemIDs(context.Context, int, string) ([]string, error) {
	return nil, nil
}

func (r *fakeSignalRepo) GetNotInterestedMarks(context.Context, int, string) ([]NotInterestedMark, error) {
	return nil, nil
}

func (r *fakeSignalRepo) ResolveCanonicalItemIDs(_ context.Context, contentIDs []string) (map[string]string, error) {
	resolved := make(map[string]string, len(contentIDs))
	for _, id := range contentIDs {
		resolved[id] = id
	}
	return resolved, nil
}

func (r *fakeSignalRepo) ResolveCanonicalItemIDSet(ctx context.Context, contentIDs []string) (map[string]struct{}, error) {
	resolved, err := r.ResolveCanonicalItemIDs(ctx, contentIDs)
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(resolved))
	for _, id := range resolved {
		set[id] = struct{}{}
	}
	return set, nil
}

type fakeSignalProvider struct {
	store userstore.UserStore
}

func (p fakeSignalProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}

func (p fakeSignalProvider) Close() error {
	return nil
}

type fakeSignalStore struct {
	userstore.UserStore

	profile *userstore.Profile
}

func (s *fakeSignalStore) GetProfile(context.Context, string) (*userstore.Profile, error) {
	return s.profile, nil
}

// profileSignalRepo answers each read with what only that profile has.
type profileSignalRepo struct{ fakeSignalRepo }

func (*profileSignalRepo) GetWatchedItemIDSet(_ context.Context, userID int, profileID string) (map[string]struct{}, error) {
	return map[string]struct{}{fmt.Sprintf("watched-%d-%s", userID, profileID): {}}, nil
}

func (*profileSignalRepo) GetNotInterestedMarks(_ context.Context, userID int, profileID string) ([]NotInterestedMark, error) {
	return []NotInterestedMark{{MediaItemID: fmt.Sprintf("marked-%d-%s", userID, profileID)}}, nil
}

// What one profile watched or marked never filters another's rows, on the same
// account or a different one, when one request reads for both.
func TestSignalMemoKeepsProfilesApart(t *testing.T) {
	ctx := WithSignalMemo(t.Context())
	reader := NewSignalReader(&profileSignalRepo{}, nil)
	for range 2 { // The second round is answered from the memo.
		for _, viewer := range []struct {
			userID    int
			profileID string
		}{{1, "a"}, {1, "b"}, {2, "a"}} {
			own := fmt.Sprintf("%d-%s", viewer.userID, viewer.profileID)
			watched, err := reader.WatchedItemIDSet(ctx, viewer.userID, viewer.profileID)
			if _, ok := watched["watched-"+own]; err != nil || !ok || len(watched) != 1 {
				t.Errorf("profile %s: watched = %v, %v, want its own", own, watched, err)
			}
			marks, err := reader.NotInterestedMarks(ctx, viewer.userID, viewer.profileID)
			if err != nil || len(marks) != 1 || marks[0].MediaItemID != "marked-"+own {
				t.Errorf("profile %s: marks = %v, %v, want its own", own, marks, err)
			}
		}
	}
}
