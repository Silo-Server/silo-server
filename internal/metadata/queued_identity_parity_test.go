package metadata

import (
	"context"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestQueuedMovieIdentityRequiresRescanBeforeUsingStaleGroup(t *testing.T) {
	for _, tt := range []struct {
		name, path, oldTitle string
		oldYear              int
	}{
		{"numeric title", "/movies/Blade Runner 2049/Blade Runner 2049.mkv", "Blade Runner", 2049},
		{"new release suffix", "/movies/loose/Example.Movie.UHD.mkv", "Example Movie UHD", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHarness()
			file := &models.MediaFile{
				ID:              1,
				MediaFolderID:   10,
				FilePath:        tt.path,
				GroupKeyVersion: 1,
				ContentGroupKey: "old-scanner-group",
				BaseType:        "movie",
				BaseTitle:       tt.oldTitle,
				BaseYear:        tt.oldYear,
			}
			h.scannedGroupRepo.setGroup(&models.ScannedMediaGroup{
				MediaFolderID:   10,
				GroupKeyVersion: 1,
				ContentGroupKey: file.ContentGroupKey,
				BaseTitle:       tt.oldTitle,
				BaseYear:        tt.oldYear,
				InferredType:    "movie",
				State:           "resolved",
				OverrideSource:  "none",
			})
			worker := NewMatchWorker(h.service, h.fileRepo, 1, 1, 0)
			skeleton, _, err := worker.queuedMovieSkeleton(t.Context(), file, false)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), "rescan") {
				t.Fatalf("stale scan identity needs a rescan before matching: skeleton=%+v, error=%v", skeleton, err)
			}
			if len(h.itemRepo.items) != 0 || len(h.fileRepo.contentIDs) != 0 {
				t.Fatal("stale identity created or linked a catalog item before rescan")
			}
		})
	}
}

type queuedIdentityGroupOverrideRepo struct {
	override *models.MediaGroupOverride
}

func (r queuedIdentityGroupOverrideRepo) Get(context.Context, int, int, string) (*models.MediaGroupOverride, error) {
	return r.override, nil
}

// keyedGroupOverrideRepo holds one override and returns it only for its own
// folder, group key version and content group key.
type keyedGroupOverrideRepo struct {
	folderID, version int
	key               string
	override          *models.MediaGroupOverride
}

func (r keyedGroupOverrideRepo) Get(_ context.Context, folderID, version int, key string) (*models.MediaGroupOverride, error) {
	if folderID != r.folderID || version != r.version || key != r.key {
		return nil, nil
	}
	return r.override, nil
}

// A file already linked to a provisional item is re-evaluated from that item,
// not through createOrFindSkeleton, and must get the same override. An item
// that is already matched keeps its own identity.
func TestQueuedIdentityAppliesGroupOverrideToLinkedProvisionalItem(t *testing.T) {
	for _, tt := range []struct {
		status, wantStatus string
		wantOverride       bool
	}{
		{"unmatched", "unmatched", true},
		{"pending", "pending", true},
		{"ambiguous", "pending", true},
		{"matched", "matched", false},
	} {
		t.Run(tt.status, func(t *testing.T) {
			h := newTestHarness()
			file := &models.MediaFile{
				ID: 1, MediaFolderID: 10, FilePath: "/movies/Old Name (1999)/Old Name (1999).mkv",
				GroupKeyVersion: 1, ContentGroupKey: "linked-group", ContentID: "local-linked",
				BaseType: "movie", BaseTitle: "Old Name", BaseYear: 1999,
			}
			h.itemRepo.items[file.ContentID] = &models.MediaItem{
				ContentID: file.ContentID, Type: "movie", Title: "Old Name", Year: 1999, Status: tt.status,
			}
			h.scannedGroupRepo.setGroup(&models.ScannedMediaGroup{
				MediaFolderID: 10, GroupKeyVersion: 1, ContentGroupKey: file.ContentGroupKey,
				BaseTitle: file.BaseTitle, BaseYear: file.BaseYear, InferredType: "movie", State: "resolved", OverrideSource: "none",
			})
			h.service.groupOverrideRepo = keyedGroupOverrideRepo{folderID: 10, version: 1, key: file.ContentGroupKey, override: &models.MediaGroupOverride{
				ForcedTitle: "Manual selection", ForcedYear: 1987, ForcedType: "movie", ForcedTmdbID: "335984",
			}}
			worker := NewMatchWorker(h.service, h.fileRepo, 1, 1, 0)
			// A rerun also reuses a matched item.
			skeleton, reused, err := worker.queuedMovieSkeleton(t.Context(), file, true)
			if err != nil || !reused || skeleton == nil {
				t.Fatalf("linked item was not reused: skeleton=%+v reused=%t error=%v", skeleton, reused, err)
			}
			wantTitle, wantYear, wantTmdbID := "Old Name", 1999, ""
			if tt.wantOverride {
				wantTitle, wantYear, wantTmdbID = "Manual selection", 1987, "335984"
			}
			if skeleton.ContentID != file.ContentID || skeleton.Title != wantTitle || skeleton.Year != wantYear ||
				skeleton.TmdbID != wantTmdbID || skeleton.ItemStatus != tt.wantStatus {
				t.Fatalf("skeleton = %+v, want title %q year %d tmdb %q status %q", skeleton, wantTitle, wantYear, wantTmdbID, tt.wantStatus)
			}
			// The match merges into the stored item, so a settled status is stored too.
			if got := h.itemRepo.items[file.ContentID].Status; got != tt.wantStatus {
				t.Fatalf("stored item status = %q, want %q", got, tt.wantStatus)
			}
		})
	}
}

// Another writer can match or delete the ambiguous item between the worker's
// read and its status write. The worker must then fail the queued file rather
// than match it with the override.
func TestQueuedIdentityOverrideFailsWhenItemChangesBeforeSettling(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(items map[string]*models.MediaItem, contentID string)
	}{
		{"matched meanwhile", func(items map[string]*models.MediaItem, contentID string) { items[contentID].Status = "matched" }},
		{"deleted meanwhile", func(items map[string]*models.MediaItem, contentID string) { delete(items, contentID) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHarness()
			file := &models.MediaFile{
				ID: 1, MediaFolderID: 10, FilePath: "/movies/Old Name/Old Name.mkv",
				GroupKeyVersion: 1, ContentGroupKey: "linked-group", ContentID: "local-linked",
				BaseType: "movie", BaseTitle: "Old Name",
			}
			h.itemRepo.items[file.ContentID] = &models.MediaItem{ContentID: file.ContentID, Type: "movie", Title: "Old Name", Status: "ambiguous"}
			h.service.groupOverrideRepo = keyedGroupOverrideRepo{folderID: 10, version: 1, key: file.ContentGroupKey, override: &models.MediaGroupOverride{
				ForcedType: "movie", ForcedTmdbID: "335984",
			}}
			h.service.hooks.updateItemStatus = func(ctx context.Context, contentID, status string) (bool, error) {
				h.itemRepo.mu.Lock()
				tt.change(h.itemRepo.items, contentID)
				h.itemRepo.mu.Unlock()
				return h.itemRepo.SetStatusUnlessMatched(ctx, contentID, status)
			}
			worker := NewMatchWorker(h.service, h.fileRepo, 1, 1, 0)
			if skeleton, _, err := worker.queuedMovieSkeleton(t.Context(), file, false); err == nil {
				t.Fatalf("queuedMovieSkeleton() = %+v, want an error", skeleton)
			}
			if item := h.itemRepo.items[file.ContentID]; item != nil && item.Status != "matched" {
				t.Fatalf("stored item status = %q, want the concurrent match kept", item.Status)
			}
		})
	}
}

// A movie group key can also be shared by items that are different films, and
// the override does not name a root, so a movie item gets it only when the item
// and the group hold the same files.
func TestQueuedMovieOverrideRequiresItemToOwnGroup(t *testing.T) {
	const groupKey = "v1|movie|halloween|0000"
	for _, tt := range []struct {
		name  string
		other *models.MediaFile
		want  bool
	}{
		{name: "item holds the whole group", want: true},
		{name: "group shared with another item", other: &models.MediaFile{
			ID: 2, MediaFolderID: 10, FilePath: "/movies/Halloween (copy)/Halloween.mkv", GroupKeyVersion: 1, ContentGroupKey: groupKey, ContentID: "local-other",
		}},
		{name: "item also holds another group", other: &models.MediaFile{
			ID: 2, MediaFolderID: 10, FilePath: "/movies/Other/Other.mkv", GroupKeyVersion: 1, ContentGroupKey: "v1|movie|other|0000", ContentID: "local-linked",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHarness()
			file := &models.MediaFile{
				ID: 1, MediaFolderID: 10, FilePath: "/movies/Halloween/Halloween.mkv",
				GroupKeyVersion: 1, ContentGroupKey: groupKey, ContentID: "local-linked", BaseType: "movie", BaseTitle: "Halloween",
			}
			byGroup := map[string][]*models.MediaFile{groupKey: {file}}
			for _, f := range []*models.MediaFile{file, tt.other} {
				if f == nil {
					continue
				}
				if f != file {
					byGroup[f.ContentGroupKey] = append(byGroup[f.ContentGroupKey], f)
				}
				if err := h.fileRepo.UpdateContentID(t.Context(), f.ID, f.FilePath, f.ContentID); err != nil {
					t.Fatal(err)
				}
			}
			for key, files := range byGroup {
				h.fileRepo.setGroupFiles(10, 1, key, files...)
			}
			h.itemRepo.items[file.ContentID] = &models.MediaItem{ContentID: file.ContentID, Type: "movie", Title: "Halloween", Status: "unmatched"}
			h.service.groupOverrideRepo = keyedGroupOverrideRepo{folderID: 10, version: 1, key: groupKey, override: &models.MediaGroupOverride{
				ForcedType: "movie", ForcedTitle: "Halloween", ForcedYear: 1978, ForcedTmdbID: "948",
			}}
			worker := NewMatchWorker(h.service, h.fileRepo, 1, 1, 0)
			skeleton, reused, err := worker.queuedMovieSkeleton(t.Context(), file, false)
			if err != nil || !reused {
				t.Fatalf("linked item was not reused: skeleton=%+v reused=%t err=%v", skeleton, reused, err)
			}
			if got := skeleton.TmdbID == "948"; got != tt.want {
				t.Fatalf("override applied = %t, want %t: skeleton=%+v", got, tt.want, skeleton)
			}
		})
	}
}
