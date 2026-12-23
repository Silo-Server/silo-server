package downloads

import (
	"context"
	"errors"
	"slices"
	"sort"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type hintProgressStore struct {
	userstore.UserStore
	rows map[string]userstore.WatchProgress
	err  error
	// itemLookups and pageLimits record what each read asked for.
	itemLookups [][]string
	pageLimits  []int
}

func (s *hintProgressStore) ListProgressByMediaItems(_ context.Context, _ string, ids []string) (map[string]userstore.WatchProgress, error) {
	s.itemLookups = append(s.itemLookups, ids)
	if s.err != nil {
		return nil, s.err
	}
	out := map[string]userstore.WatchProgress{}
	for _, id := range ids {
		if row, ok := s.rows[id]; ok {
			row.MediaItemID = id
			out[id] = row
		}
	}
	return out, nil
}

// ListProgressPage returns the newest rows first, as the stores do.
func (s *hintProgressStore) ListProgressPage(_ context.Context, _ string, _ string, _ *userstore.ProgressKey, limit int) ([]userstore.WatchProgress, error) {
	s.pageLimits = append(s.pageLimits, limit)
	if s.err != nil {
		return nil, s.err
	}
	out := make([]userstore.WatchProgress, 0, len(s.rows))
	for id, row := range s.rows {
		row.MediaItemID = id
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return newerProgress(out[i], out[j]) })
	return out[:min(limit, len(out))], nil
}

type hintProgressStores struct{ store *hintProgressStore }

func (p hintProgressStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}

type episodeFiles map[string][]*models.MediaFile

func (r episodeFiles) GetByID(context.Context, int) (*models.MediaFile, error) {
	return nil, errors.New("unused")
}

func (r episodeFiles) GetByContentID(_ context.Context, id string) ([]*models.MediaFile, error) {
	return r[id], nil
}

func (r episodeFiles) GetByEpisodeID(_ context.Context, id string) ([]*models.MediaFile, error) {
	return r[id], nil
}

func (r episodeFiles) ListByEpisodeIDs(_ context.Context, ids []string) (map[string][]*models.MediaFile, error) {
	out := map[string][]*models.MediaFile{}
	for _, id := range ids {
		out[id] = r[id]
	}
	return out, nil
}

func TestAutomaticPickSkipsVersionsTheProfileCannotPlay(t *testing.T) {
	// The profile last played the 2160p file but is now capped at 1080p; the
	// pick must not register a version serving would refuse.
	store := &hintProgressStore{rows: map[string]userstore.WatchProgress{
		"movie": {UpdatedAt: "2026-09-20T10:00:00Z", LastFileID: new(2)},
	}}
	svc := &Service{
		fileRepo:       episodeFiles{"movie": {{ID: 1, Resolution: "1080p"}, {ID: 2, Resolution: "2160p"}}},
		progressStores: hintProgressStores{store},
	}

	file, err := svc.resolveFile(context.Background(), 7, CreateRequest{ContentID: "movie", ProfileID: "p1", VersionFromHistory: true}, catalog.AccessFilter{MaxPlaybackQuality: "1080p"})
	if err != nil {
		t.Fatal(err)
	}
	if file.ID != 1 {
		t.Fatalf("resolveFile = file %d, want the allowed 1080p file 1", file.ID)
	}
}

func TestTemplatePreferenceTieBreaksByBitrateAndSize(t *testing.T) {
	const gb = int64(1_000_000_000)
	tests := []struct {
		name     string
		template *models.MediaFile
		files    []*models.MediaFile
		wantID   int
	}{
		{
			name:     "prefers 1 GB encode over lower-ID 6 GB remux at equal traits",
			template: &models.MediaFile{ID: 11, EpisodeID: "ep-1", Resolution: "1080p", CodecVideo: "h264", Bitrate: 3000, Duration: 2700, FileSize: 1 * gb},
			files: []*models.MediaFile{
				{ID: 20, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Bitrate: 18000, Duration: 2700, FileSize: 6 * gb},
				{ID: 21, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Bitrate: 3200, Duration: 2700, FileSize: 1_080_000_000},
			},
			wantID: 21,
		},
		{
			name:     "prefers high-grain remux over lower-ID encode by multiplicative ratio",
			template: &models.MediaFile{ID: 10, EpisodeID: "ep-1", Resolution: "1080p", CodecVideo: "h264", Bitrate: 18000, Duration: 2700, FileSize: 6 * gb},
			files: []*models.MediaFile{
				{ID: 20, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Bitrate: 3000, Duration: 2700, FileSize: 1 * gb},
				{ID: 21, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Bitrate: 35000, Duration: 2700, FileSize: 11_800_000_000},
			},
			wantID: 21,
		},
		{
			name:     "derives bitrate from size and duration when bitrate is missing across episode lengths",
			template: &models.MediaFile{ID: 11, EpisodeID: "ep-1", Resolution: "1080p", CodecVideo: "h264", Duration: 5400, FileSize: 2 * gb},
			files: []*models.MediaFile{
				// 22-minute remux is closer in raw bytes (2.5 GB vs 2 GB) but ~5x higher bitrate.
				{ID: 20, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Duration: 1320, FileSize: 2_500_000_000},
				{ID: 21, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Duration: 1320, FileSize: 500_000_000},
			},
			wantID: 21,
		},
		{
			name:     "unmeasured third candidate does not reverse measured bitrate ranking",
			template: &models.MediaFile{ID: 11, EpisodeID: "ep-1", Resolution: "1080p", CodecVideo: "h264", Duration: 5400, FileSize: 2 * gb},
			files: []*models.MediaFile{
				{ID: 19, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", FileSize: 2 * gb},
				{ID: 20, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Duration: 1320, FileSize: 2_500_000_000},
				{ID: 21, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Duration: 1320, FileSize: 500_000_000},
			},
			wantID: 21,
		},
		{
			name:     "falls back to file size ratio when bitrate and duration are absent",
			template: &models.MediaFile{ID: 11, EpisodeID: "ep-1", Resolution: "1080p", CodecVideo: "h264", FileSize: 1 * gb},
			files: []*models.MediaFile{
				{ID: 20, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", FileSize: 6 * gb},
				{ID: 21, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", FileSize: 1_050_000_000},
			},
			wantID: 21,
		},
		{
			name:     "normalizes legacy bps bitrate values against kbps template",
			template: &models.MediaFile{ID: 10, EpisodeID: "ep-1", Resolution: "1080p", CodecVideo: "h264", Bitrate: 18000, FileSize: 6 * gb},
			files: []*models.MediaFile{
				{ID: 20, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Bitrate: 3000, FileSize: 1 * gb},
				{ID: 21, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Bitrate: 17_000_000, FileSize: 5_700_000_000},
			},
			wantID: 21,
		},
		{
			name:     "preserves seriesScore priority over closer bitrate",
			template: &models.MediaFile{ID: 11, EpisodeID: "ep-1", EditionKey: "extended", Resolution: "1080p", HDR: true, CodecVideo: "hevc", Bitrate: 3000, FileSize: 1 * gb},
			files: []*models.MediaFile{
				{ID: 20, EpisodeID: "ep-2", EditionKey: "", Resolution: "1080p", HDR: true, CodecVideo: "hevc", Bitrate: 3000, FileSize: 1 * gb},
				{ID: 21, EpisodeID: "ep-2", EditionKey: "extended", Resolution: "1080p", HDR: true, CodecVideo: "hevc", Bitrate: 18000, FileSize: 6 * gb},
			},
			wantID: 21,
		},
		{
			name:     "preserves codec priority over closer bitrate",
			template: &models.MediaFile{ID: 11, EpisodeID: "ep-1", Resolution: "1080p", CodecVideo: "hevc", Bitrate: 3000, FileSize: 1 * gb},
			files: []*models.MediaFile{
				{ID: 20, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "h264", Bitrate: 3000, FileSize: 1 * gb},
				{ID: 21, EpisodeID: "ep-2", Resolution: "1080p", CodecVideo: "hevc", Bitrate: 18000, FileSize: 6 * gb},
			},
			wantID: 21,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pref := templatePreference(tt.template)
			if got := pref.pick("ep-2", tt.files); got == nil || got.ID != tt.wantID {
				t.Fatalf("pick(forward) = %v, want ID %d", fileIDOrZero(got), tt.wantID)
			}
			rev := slices.Clone(tt.files)
			slices.Reverse(rev)
			if got := pref.pick("ep-2", rev); got == nil || got.ID != tt.wantID {
				t.Fatalf("pick(reverse) = %v, want ID %d", fileIDOrZero(got), tt.wantID)
			}
		})
	}
}

func fileIDOrZero(f *models.MediaFile) int {
	if f == nil {
		return 0
	}
	return f.ID
}
