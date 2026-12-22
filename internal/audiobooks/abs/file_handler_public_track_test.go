package abs

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fakePlaybackSessionStore is an in-memory ABSPlaybackSessionStore for the
// handler tests.
type fakePlaybackSessionStore struct {
	sessions map[string]ABSPlaybackSession
	order    []string          // session ids in insertion order
	reported map[string]string // client session id → open reported play id
}

func (f *fakePlaybackSessionStore) InsertPlaybackSession(_ context.Context, s ABSPlaybackSession) error {
	if f.sessions == nil {
		f.sessions = map[string]ABSPlaybackSession{}
	}
	if _, ok := f.sessions[s.ID]; !ok {
		f.order = append(f.order, s.ID)
	}
	f.sessions[s.ID] = s
	return nil
}
func (f *fakePlaybackSessionStore) GetPlaybackSession(_ context.Context, id string) (ABSPlaybackSession, error) {
	s, ok := f.sessions[id]
	if !ok {
		return ABSPlaybackSession{}, ErrNotFound
	}
	return s, nil
}
func (f *fakePlaybackSessionStore) SyncPlaybackSession(_ context.Context, id string, position float64, listening int) (bool, error) {
	s, ok := f.sessions[id]
	if !ok || s.ClosedAt != nil {
		return false, nil
	}
	s.CurrentPositionSeconds = position
	s.TimeListeningSeconds += listening
	f.sessions[id] = s
	return true, nil
}
func (f *fakePlaybackSessionStore) ClosePlaybackSession(_ context.Context, id string, _ *FinalSync) (bool, error) {
	s, ok := f.sessions[id]
	if !ok || s.ClosedAt != nil {
		return false, nil
	}
	now := time.Now()
	s.ClosedAt = &now
	f.sessions[id] = s
	return true, nil
}
func (f *fakePlaybackSessionStore) CloseOpenSessionsForPrincipal(context.Context, string, string) error {
	return nil
}

// ListListeningSessions lists the sessions with listening in the order the
// test inserted them.
func (f *fakePlaybackSessionStore) ListListeningSessions(_ context.Context, q ListeningSessionQuery) ([]ABSPlaybackSession, int, error) {
	var out []ABSPlaybackSession
	for _, id := range f.order {
		s := f.sessions[id]
		if s.TimeListeningSeconds > 0 && sameABSPrincipal(ctxAuth{UserID: q.UserID, ProfileID: q.ProfileID}, s.UserID, s.ProfileID) &&
			(q.ContentID == "" || s.ContentID == q.ContentID) {
			out = append(out, s)
		}
	}
	total := len(out)
	if q.Limit > 0 {
		out = out[min(q.Offset, total):min(q.Offset+q.Limit, total)]
	}
	return out, total, nil
}

// UpdateReportedPlay and StartReportedPlay keep one open reported play per
// client session; a play counts as announced from its second report.
func (f *fakePlaybackSessionStore) UpdateReportedPlay(_ context.Context, p ReportedPlay) (ReportedPlayState, bool, error) {
	id, ok := f.reported[p.ClientSessionID]
	if !ok || f.sessions[id].ClosedAt != nil {
		return ReportedPlayState{}, false, nil
	}
	s := f.sessions[id]
	s.CurrentPositionSeconds = p.PositionSeconds
	f.sessions[id] = s
	return ReportedPlayState{ID: id, StartedAt: s.StartedAt, Announced: true}, true, nil
}

func (f *fakePlaybackSessionStore) StartReportedPlay(_ context.Context, p ReportedPlay, newID string, _ int) (ReportedPlayState, error) {
	if f.sessions == nil {
		f.sessions = map[string]ABSPlaybackSession{}
	}
	if f.reported == nil {
		f.reported = map[string]string{}
	}
	f.reported[p.ClientSessionID] = newID
	f.sessions[newID] = ABSPlaybackSession{ID: newID, UserID: p.UserID, ProfileID: p.ProfileID, ContentID: p.ContentID,
		MediaFileID: p.MediaFileID, CurrentPositionSeconds: p.PositionSeconds, StartedAt: time.Now(), ReportOnly: true}
	return ReportedPlayState{ID: newID, StartedAt: f.sessions[newID].StartedAt}, nil
}

// RecordLocalSession keeps one row per client session, as the Postgres store
// does: the caller's row with the session's id, else the session's reported
// play, else a new closed row under the id. Another principal's id is
// refused.
func (f *fakePlaybackSessionStore) RecordLocalSession(_ context.Context, ls LocalSession) (bool, error) {
	if f.sessions == nil {
		f.sessions = map[string]ABSPlaybackSession{}
	}
	id := ls.ID
	if s, ok := f.sessions[id]; ok && !sameABSPrincipal(ctxAuth{UserID: ls.UserID, ProfileID: ls.ProfileID}, s.UserID, s.ProfileID) {
		return false, nil
	} else if !ok && f.reported[id] != "" {
		id = f.reported[id]
	}
	s, ok := f.sessions[id]
	if !ok {
		now := time.Now()
		d := ls.Details
		f.order = append(f.order, id)
		s = ABSPlaybackSession{ID: id, UserID: ls.UserID, ProfileID: ls.ProfileID, ContentID: ls.ContentID,
			StartedAt: ls.StartedAt, ClosedAt: &now, ReportOnly: true, LibraryID: d.LibraryID, DeviceInfo: d.DeviceInfo,
			MediaPlayer: d.MediaPlayer, PlayMethod: d.PlayMethod, StartTimeSeconds: d.StartTimeSeconds, DurationSeconds: d.DurationSeconds}
	}
	s.TimeListeningSeconds = max(s.TimeListeningSeconds, int(ls.ListeningSeconds))
	s.CurrentPositionSeconds = ls.PositionSeconds
	s.LastSyncAt = ls.UpdatedAt
	f.sessions[id] = s
	return true, nil
}

// filesMediaStore returns a fixed slice of MediaFile entries for the
// configured contentID, satisfying the MediaStore interface for the
// public-track tests. Unconfigured methods inherit no-op behavior from
// noopMediaStore via embedding.
type filesMediaStore struct {
	noopMediaStore
	contentID string
	files     []*models.MediaFile
}

func (f *filesMediaStore) GetMediaFiles(_ context.Context, contentID string, _ catalog.AccessFilter) ([]*models.MediaFile, error) {
	if contentID != f.contentID {
		return nil, nil
	}
	return f.files, nil
}

// ownersOpenAccess answers ResolveABSAccess for any account, as
// access.Resolver does for a disabled one; ResolveABSOwnerAccess fails closed.
type ownersOpenAccess struct{ *fakeOwnerResolver }

func (ownersOpenAccess) ResolveABSAccess(context.Context, string, string) (catalog.AccessFilter, error) {
	return catalog.AccessFilter{}, nil
}

// An open session's tracks stop once its owner is gone (the account disabled
// or deleted, the profile deleted): the session id alone authorizes the
// route, so it resolves the owner as feeds and shares do, failing closed.
func TestPublicTrackStopsForAGoneOwner(t *testing.T) {
	deps := absPublicTrackDeps(t, "sid-1", "book-1", "42", []byte("audio"))
	owners := ownersOpenAccess{newFakeOwnerResolver()}
	owners.set("42", "profile-1", catalog.AccessFilter{})
	deps.AccessResolver = owners
	server := absTelemetryServer(t, nil, deps)
	get := func() int {
		t.Helper()
		resp, err := server.Client().Get(server.URL + "/public/session/sid-1/track/1")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := get(); code != http.StatusOK {
		t.Fatalf("track of a live owner = %d, want 200", code)
	}
	owners.remove("42", "profile-1")
	if code := get(); code != http.StatusForbidden {
		t.Errorf("track of a gone owner = %d, want 403", code)
	}
}
