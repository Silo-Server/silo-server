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

// The title can disappear before the next poll. A history write failure
// must not cost the requester or followers their only chance at a notice.
func TestNotifyFulfilledDespiteHistoryWriteFailure(t *testing.T) {
	store := newFakeStore()
	store.requests["ready"] = completedRequestFixture("ready", 42)
	store.requests["missing"] = completedRequestFixture("missing", 43)
	store.unnotified = []string{"ready", "missing"}
	store.seedFollowForLocked(MediaTypeMovie, 42, testViewer(8), "ready")
	store.saveErr = errors.New("history unavailable")
	presence := presentMovie(42)
	svc := NewService(store, nil, presence)
	notifier := &fakeNotifier{err: errors.New("dispatch unavailable")}
	svc.SetFulfillmentNotifier(notifier)

	svc.notifyFulfilledPending(t.Context())
	if len(store.notified) != 0 || len(notifier.announced) != 0 || len(store.follows) != 1 {
		t.Fatal("failed dispatch should leave the request and follower pending")
	}
	notifier.err = nil
	svc.notifyFulfilledPending(t.Context())
	delete(presence.available, MediaTypeMovie)
	store.saveErr = nil
	svc.notifyFulfilledPending(t.Context())

	want := []string{"ready"}
	if !slices.Equal(notifier.requestIDs, want) || !slices.Equal(notifier.announced, want) || !slices.Equal(store.notified, want) {
		t.Fatalf("delivered %v, announced %v, stamped %v, want only ready once", notifier.requestIDs, notifier.announced, store.notified)
	}
	if !slices.Equal(notifier.followers[0], []Follower{{UserID: 8, ProfileID: "profile-1"}}) || len(store.follows) != 0 {
		t.Fatalf("followers delivered %v, left %v", notifier.followers, store.follows)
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
