package requests

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// activeRequestFor seeds an active request for the title, owned by another
// account's profile.
func activeRequestFor(store *fakeStore, tmdbID int) *Request {
	req := &Request{
		ID: "req-owner", MediaType: MediaTypeMovie, TMDBID: tmdbID, Title: "Heat",
		Status: StatusPending, Outcome: OutcomeActive,
		RequestedByUserID: 2, RequestedByProfileID: "owner-profile",
	}
	store.requests[req.ID] = req
	store.active[MediaTypeMovie][tmdbID] = req
	return req
}

// Profile ids repeat across accounts (every account from before profiles has
// a "default" one), so a profile on another account with the requester's
// profile id is a follower, not the requester.
func TestFollowSameProfileIDOnAnotherAccount(t *testing.T) {
	store := newFakeStore()
	req := activeRequestFor(store, 949)
	req.RequestedByProfileID = "default"
	svc := newTestService(store)
	viewer := Viewer{UserID: 1, ProfileID: "default"}

	state, err := svc.Follow(context.Background(), viewer, FollowTarget{MediaType: MediaTypeMovie, TMDBID: 949})
	if err != nil {
		t.Fatalf("Follow: %v", err)
	}
	if !state.Following || state.RequestedByViewer {
		t.Fatalf("state = %+v, want following and not requested by the viewer", state)
	}
	followers, _ := store.titleFollowers(MediaTypeMovie, 949)
	if len(followers) != 1 || followers[0] != (Follower{UserID: 1, ProfileID: "default"}) {
		t.Fatalf("followers = %+v, want the other account's default profile", followers)
	}
}

// The server-wide announcement has no per-recipient dedupe, so it goes out
// once, from the pass whose stamp took, and not from a pass whose stamp failed
// and is retried.
func TestNotifyFulfilledAnnouncesOnceAfterTheStamp(t *testing.T) {
	store := newFakeStore()
	store.requests["req1"] = completedRequestFixture("req1", 42)
	store.unnotified = []string{"req1"}
	store.markErr = errors.New("stamp failed")
	notifier := &fakeNotifier{}
	svc := NewService(store, &fakeTMDBClient{}, presentMovie(42))
	svc.SetFulfillmentNotifier(notifier)

	svc.notifyFulfilledPending(context.Background())
	if !store.requests["req1"].WasAvailable {
		t.Fatal("a failed notification stamp lost the confirmed library match")
	}
	if len(notifier.requestIDs) != 1 || len(notifier.announced) != 0 {
		t.Fatalf("after a failed stamp: delivered %v, announced %v; want delivered and not announced", notifier.requestIDs, notifier.announced)
	}

	store.markErr = nil
	svc.notifyFulfilledPending(context.Background())
	svc.notifyFulfilledPending(context.Background())
	if !slices.Equal(notifier.announced, []string{"req1"}) {
		t.Fatalf("announced = %v, want req1 once", notifier.announced)
	}
}
