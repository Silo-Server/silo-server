package requests

import (
	"context"
)

type fakeNotifier struct {
	requestIDs []string
	contentIDs []string
	followers  [][]Follower
	announced  []string
	err        error
}

func (f *fakeNotifier) AnnounceFulfilled(_ context.Context, req Request) {
	f.announced = append(f.announced, req.ID)
}

func (f *fakeNotifier) NotifyFulfilled(_ context.Context, req Request, contentID string) error {
	if f.err != nil {
		return f.err
	}
	f.requestIDs = append(f.requestIDs, req.ID)
	f.contentIDs = append(f.contentIDs, contentID)
	f.followers = append(f.followers, req.Followers)
	return nil
}

func completedRequestFixture(id string, tmdbID int) *Request {
	return &Request{
		ID:                   id,
		MediaType:            MediaTypeMovie,
		TMDBID:               tmdbID,
		Title:                "Fixture Movie",
		Status:               StatusCompleted,
		Outcome:              OutcomeActive,
		RequestedByUserID:    7,
		RequestedByProfileID: "profile-1",
	}
}
