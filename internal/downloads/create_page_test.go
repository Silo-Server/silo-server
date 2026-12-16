package downloads

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

type createEpisodePager struct {
	EpisodeResolver
	rows   []*models.Episode
	more   bool
	season *int
	after  *catalog.EpisodePagePosition
	limit  int
}

func (p *createEpisodePager) ListDownloadEpisodesPage(_ context.Context, _ string, season *int, after *catalog.EpisodePagePosition, limit int) ([]*models.Episode, bool, error) {
	p.season = season
	p.after = after
	p.limit = limit
	return p.rows, p.more, nil
}

type createItemResolver struct{}

func (createItemResolver) GetByID(context.Context, string) (*models.MediaItem, error) {
	return &models.MediaItem{ContentID: "series", Type: "series"}, nil
}

type createFileResolver struct {
	FileResolver
	rows   map[string][]*models.MediaFile
	single *models.MediaFile
}

func (f *createFileResolver) ListByEpisodeIDs(context.Context, []string) (map[string][]*models.MediaFile, error) {
	return f.rows, nil
}
func (f *createFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	return f.single, nil
}

func TestDownloadCreatePagesPostgres(t *testing.T) {
	// Managed creates clear monitor exclusions, so the schema needs the
	// subscription tables too.
	repo := NewRepository(subscriptionMutationTestRepo(t).pool)
	_, err := repo.pool.Exec(t.Context(), `CREATE UNIQUE INDEX managed_identity ON downloads(user_id,profile_id,device_id,content_id,COALESCE(episode_id,'')) WHERE device_id IS NOT NULL;
 CREATE TABLE user_devices(user_id integer,profile_id text,device_id text,device_name text,device_platform text,last_seen_at timestamptz,PRIMARY KEY(user_id,profile_id,device_id))`)
	if err != nil {
		t.Fatal(err)
	}
	pager := &createEpisodePager{rows: []*models.Episode{{ContentID: "missing", SeasonNumber: 0, EpisodeNumber: 1}}, more: true}
	files := &createFileResolver{rows: map[string][]*models.MediaFile{}}
	access := &syncAccess{}
	svc := NewService(repo, nil, nil, files, createItemResolver{}, pager, fakeUserRepo{&models.User{ID: 1, DownloadAllowed: new(true)}}, access, nil, &config.DownloadConfig{Enabled: true})
	req := CreateRequest{ContentID: "series", ProfileID: "profile", DeviceID: "device", BatchID: "intent", StrictIdentity: true}
	page, err := svc.CreateSeriesPage(t.Context(), 1, req, new(0), nil, 1, catalog.AccessFilter{})
	if err != nil || len(page.Items) != 0 || len(page.Skipped) != 1 || page.Next == nil || page.Next.ContentID != "missing" || pager.season == nil || *pager.season != 0 || pager.limit != 1 {
		t.Fatalf("empty page %+v %v", page, err)
	}
	pager.rows = []*models.Episode{{ContentID: "special", SeasonNumber: 0, EpisodeNumber: 2}}
	pager.more = false
	files.rows = map[string][]*models.MediaFile{"special": {{ID: 42, ContentID: "series", EpisodeID: "special", FileSize: 10}}}
	seedSchemaFiles(t, repo, files.rows["special"][0])
	page, err = svc.CreateSeriesPage(t.Context(), 1, req, new(0), page.Next, 1, catalog.AccessFilter{})
	if err != nil || len(page.Items) != 1 || page.Items[0].Status != StatusReady || page.Items[0].BatchID != "intent" || pager.after == nil {
		t.Fatalf("managed %+v %v", page, err)
	}
	id := page.Items[0].ID
	if _, err := repo.pool.Exec(t.Context(), `UPDATE downloads SET status='failed',revision=2,batch_id='newer' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	page, err = svc.CreateSeriesPage(t.Context(), 1, req, new(0), nil, 1, catalog.AccessFilter{})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != id || page.Items[0].Status != StatusFailed || page.Items[0].BatchID != "newer" || page.Items[0].Revision != 2 {
		t.Fatalf("overwrote winner %+v %v", page, err)
	}
	req.ExpectedEntries = map[string]ManagedCreateExpectation{"special": {ID: id, Revision: 2}}
	page, err = svc.CreateSeriesPage(t.Context(), 1, req, new(0), nil, 1, catalog.AccessFilter{})
	if err != nil || page.Items[0].Revision != 3 || page.Items[0].Status != StatusReady || page.Items[0].BatchID != "intent" {
		t.Fatalf("explicit revival %+v %v", page, err)
	}
	if _, err := svc.CreateSeriesPage(t.Context(), 1, req, new(0), nil, 1, catalog.AccessFilter{}); !errors.Is(err, ErrStatusConflict) {
		t.Fatalf("stale guard %v", err)
	}
	req.DeviceID = ""
	req.ExpectedEntries = nil
	page, err = svc.CreateSeriesPage(t.Context(), 1, req, nil, nil, 1, catalog.AccessFilter{})
	if err != nil || len(page.Items) != 1 || page.Items[0].DeviceID != "" || page.Items[0].Status != StatusQueued || page.Items[0].BatchID != "intent" {
		t.Fatalf("ephemeral %+v %v", page, err)
	}
	// Single ephemeral registration uses the same policy and queued lifecycle.
	files.single = &models.MediaFile{ID: 43, ContentID: "movie", FileSize: 12, Container: "mp4", CodecVideo: "h264", CodecAudio: "aac"}
	seedSchemaFiles(t, repo, files.single)
	single, err := svc.Create(t.Context(), 1, CreateRequest{ContentID: "movie", FileID: 43, StrictIdentity: true}, catalog.AccessFilter{})
	if err != nil || single.DeviceID != "" || single.Status != StatusQueued || single.MediaFileID != 43 {
		t.Fatalf("single ephemeral %+v %v", single, err)
	}
	managed, err := svc.Create(t.Context(), 1, CreateRequest{ContentID: "movie", FileID: 43, StrictIdentity: true, ProfileID: "profile", DeviceID: "device", ExpectedRevision: new(0)}, catalog.AccessFilter{})
	if err != nil || managed.Status != StatusReady || managed.MediaFileID != 43 {
		t.Fatalf("single managed %+v %v", managed, err)
	}
	access.err = catalog.ErrItemNotFound
	if _, err := svc.CreateSeriesPage(t.Context(), 1, req, nil, nil, 1, catalog.AccessFilter{}); !errors.Is(err, catalog.ErrItemNotFound) {
		t.Fatal(err)
	}
	// Native file selection binds the requested catalog identity before policy
	// or artifact admission, even if the supplied file itself exists.
	access.err = nil
	files.single = &models.MediaFile{ID: 42, ContentID: "other"}
	if _, err := svc.Create(t.Context(), 1, CreateRequest{ContentID: "series", FileID: 42, StrictIdentity: true}, catalog.AccessFilter{}); !errors.Is(err, catalog.ErrItemNotFound) {
		t.Fatal(err)
	}
}

func TestSeriesPageFollowsTheVersionTemplatePostgres(t *testing.T) {
	repo := NewRepository(subscriptionMutationTestRepo(t).pool)
	pager := &createEpisodePager{rows: []*models.Episode{{ContentID: "ep-1", SeasonNumber: 1, EpisodeNumber: 1}, {ContentID: "ep-2", SeasonNumber: 1, EpisodeNumber: 2}}}
	uhd := func(id int, ep string) *models.MediaFile {
		return &models.MediaFile{ID: id, ContentID: "series", EpisodeID: ep, Resolution: "2160p", HDR: true, CodecVideo: "hevc", FileSize: 20}
	}
	hd := func(id int, ep string) *models.MediaFile {
		return &models.MediaFile{ID: id, ContentID: "series", EpisodeID: ep, Resolution: "1080p", CodecVideo: "h264", FileSize: 10}
	}
	template := hd(11, "ep-1")
	files := &createFileResolver{rows: map[string][]*models.MediaFile{"ep-1": {uhd(10, "ep-1"), template}, "ep-2": {uhd(20, "ep-2"), hd(21, "ep-2")}}, single: template}
	for _, episodeFiles := range files.rows {
		seedSchemaFiles(t, repo, episodeFiles...)
	}
	svc := NewService(repo, nil, nil, files, createItemResolver{}, pager, fakeUserRepo{&models.User{ID: 1, DownloadAllowed: new(true)}}, &syncAccess{}, nil, &config.DownloadConfig{Enabled: true})
	req := CreateRequest{ContentID: "series", ProfileID: "profile", BatchID: "intent", StrictIdentity: true}

	// Without a template the batch takes the highest resolution.
	page, err := svc.CreateSeriesPage(t.Context(), 1, req, new(1), nil, 10, catalog.AccessFilter{})
	if err != nil || len(page.Items) != 2 || page.Items[0].MediaFileID != 10 || page.Items[1].MediaFileID != 20 {
		t.Fatalf("default %+v %v", page.Items, err)
	}
	// With the 1080p SDR file of episode 1 as the template, every episode
	// takes its own 1080p SDR version.
	req.BatchID = "templated"
	req.VersionTemplateFileID = 11
	page, err = svc.CreateSeriesPage(t.Context(), 1, req, new(1), nil, 10, catalog.AccessFilter{})
	if err != nil || len(page.Items) != 2 || page.Items[0].MediaFileID != 11 || page.Items[1].MediaFileID != 21 {
		t.Fatalf("template %+v %v", page.Items, err)
	}

	// When episodes have two versions with the same edition, resolution, HDR
	// and video codec (a 6 GB remux with a lower ID and a 1 GB encode with a
	// higher ID), templating on the 1 GB encode picks the 1 GB encode for the
	// other episode instead of falling back to the lower-ID remux.
	t.Run("same traits tie-break picks closer bitrate encode over lower-ID remux", func(t *testing.T) {
		remux := func(id int, ep string) *models.MediaFile {
			return &models.MediaFile{ID: id, ContentID: "series", EpisodeID: ep, Resolution: "1080p", CodecVideo: "h264", Bitrate: 18000, Duration: 2700, FileSize: 6_000_000_000}
		}
		encode := func(id int, ep string) *models.MediaFile {
			return &models.MediaFile{ID: id, ContentID: "series", EpisodeID: ep, Resolution: "1080p", CodecVideo: "h264", Bitrate: 3000, Duration: 2700, FileSize: 1_000_000_000}
		}
		encodeTemplate := encode(31, "ep-1")
		files.rows = map[string][]*models.MediaFile{
			"ep-1": {remux(30, "ep-1"), encodeTemplate},
			"ep-2": {remux(40, "ep-2"), encode(41, "ep-2")},
		}
		files.single = encodeTemplate
		for _, episodeFiles := range files.rows {
			seedSchemaFiles(t, repo, episodeFiles...)
		}
		tieReq := CreateRequest{ContentID: "series", ProfileID: "profile", BatchID: "templated-encode", StrictIdentity: true, VersionTemplateFileID: 31}
		tiePage, err := svc.CreateSeriesPage(t.Context(), 1, tieReq, new(1), nil, 10, catalog.AccessFilter{})
		if err != nil || len(tiePage.Items) != 2 || tiePage.Items[0].MediaFileID != 31 || tiePage.Items[1].MediaFileID != 41 {
			var gotIDs []int
			for _, it := range tiePage.Items {
				gotIDs = append(gotIDs, it.MediaFileID)
			}
			t.Fatalf("template tie-break file IDs = %v, want [31 41] (err=%v)", gotIDs, err)
		}
	})
}

func TestSeriesPageRejectsAVersionTemplateFromAnotherSeries(t *testing.T) {
	for name, template := range map[string]*models.MediaFile{
		"other series":       {ID: 11, ContentID: "other", EpisodeID: "ep-x"},
		"movie file":         {ID: 11, ContentID: "series"},
		"unreadable library": {ID: 11, ContentID: "series", EpisodeID: "ep-1", MediaFolderID: 2},
	} {
		t.Run(name, func(t *testing.T) {
			pager := &createEpisodePager{rows: []*models.Episode{{ContentID: "ep-1", SeasonNumber: 1, EpisodeNumber: 1}}}
			files := &createFileResolver{rows: map[string][]*models.MediaFile{"ep-1": {{ID: 10, ContentID: "series", EpisodeID: "ep-1"}}}, single: template}
			svc := NewService(nil, nil, nil, files, createItemResolver{}, pager, fakeUserRepo{&models.User{ID: 1, DownloadAllowed: new(true)}}, &syncAccess{}, nil, &config.DownloadConfig{Enabled: true})
			req := CreateRequest{ContentID: "series", ProfileID: "profile", BatchID: "intent", StrictIdentity: true, VersionTemplateFileID: 11}
			filter := catalog.AccessFilter{AllowedLibraryIDs: []int{0, 1}}
			if _, err := svc.CreateSeriesPage(t.Context(), 1, req, new(1), nil, 10, filter); !errors.Is(err, catalog.ErrItemNotFound) {
				t.Fatalf("err = %v, want ErrItemNotFound", err)
			}
		})
	}
}
