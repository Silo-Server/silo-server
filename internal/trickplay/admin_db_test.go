package trickplay

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestAdminRetryKeepsPublishedPreviewsDB(t *testing.T) {
	f := newFixture(t)
	for _, retry := range []struct {
		name     string
		outcome  Outcome
		state    string
		failures int
	}{{"failed", Failed, statePending, 1}, {"unusable", Damaged, stateUnusable, damagedAttempts}} {
		t.Run(retry.name, func(t *testing.T) {
			folder := f.library(t, "movies", true)
			fileID := f.file(t, folder, retry.name)
			contentID := fmt.Sprintf("movie:admin-retry-%d", fileID)
			f.exec(t, `UPDATE public.media_files SET content_id=$1 WHERE id=$2`, contentID, fileID)
			f.reconcile(t)
			revision := f.generate(t, fileID, "server-a")
			if _, err := f.repo.Regenerate(t.Context(), []int{fileID}); err != nil {
				t.Fatal(err)
			}
			f.exec(t, `UPDATE public.media_file_trickplay SET failure_count=$2-1, damaged_failures=$2-1 WHERE media_file_id=$1`, fileID, retry.failures)
			job, err := f.repo.ClaimFile(t.Context(), fileID, "server-b", time.Minute)
			if err != nil || job == nil {
				t.Fatalf("claim: %+v %v", job, err)
			}
			if finished, err := f.repo.Finish(t.Context(), fileID, job.LeaseToken, retry.outcome, "ffmpeg sampling failed (no_stream)", 0); err != nil || !finished {
				t.Fatalf("finish: %v %v", finished, err)
			}
			reader := NewReader(f.pool, identityStore(testStore), fakeURLs{})
			manifest, ok, err := reader.SignedManifest(t.Context(), fileID)
			if err != nil || !ok || manifest.Revision != revision {
				t.Fatalf("retained manifest: %+v %v %v", manifest, ok, err)
			}
			status, err := NewAdmin(f.pool, identityStore(testStore), nil).ItemStatus(t.Context(), contentID)
			if err != nil || len(status) != 1 || status[0].State != retry.state || !status[0].Servable || status[0].Failures != retry.failures || status[0].LastError == "" {
				t.Fatalf("retained publication status: %+v %v", status, err)
			}
		})
	}
}

func TestAdminReclassifiesTrackedIneligibleFilesDB(t *testing.T) {
	for _, change := range []struct {
		name string
		sql  string
		// state is what the item status reports. A missing file left the
		// library, so it reports missing and leaves the library's counts
		// (#5749); its retained sheets still take storage.
		state string
	}{
		{"missing", "missing_since=now()", stateMissing},
		{"unprobed", "probe_updated_at=NULL", stateUnusable},
		{"zero-duration", "duration=0", stateUnusable},
		{"audio-only", "video_tracks='[]'::jsonb", stateUnusable},
	} {
		for _, state := range []string{stateReady, statePending, stateRunning, stateUnusable} {
			t.Run(change.name+"/"+state, func(t *testing.T) {
				f := newFixture(t)
				folder := f.library(t, "movies", true)
				file := f.file(t, folder, "tracked")
				content := fmt.Sprintf("movie:tracked-ineligible-%d", file)
				f.exec(t, `UPDATE public.media_files SET content_id=$1 WHERE id=$2`, content, file)
				f.reconcile(t)
				revision := f.generate(t, file, "server-a")
				if state != stateReady {
					if count, err := f.repo.Regenerate(t.Context(), []int{file}); err != nil || count != 1 {
						t.Fatalf("requeue publication: %d %v", count, err)
					}
					if state != statePending {
						job, err := f.repo.ClaimFile(t.Context(), file, "server-b", time.Minute)
						if err != nil || job == nil {
							t.Fatalf("claim regeneration: %+v %v", job, err)
						}
						if state == stateUnusable {
							f.exec(t, `UPDATE public.media_file_trickplay SET failure_count=$2, damaged_failures=$2 WHERE media_file_id=$1`, file, damagedAttempts-1)
							if finished, err := f.repo.Finish(t.Context(), file, job.LeaseToken, Damaged, "no video stream", 0); err != nil || !finished {
								t.Fatalf("finish regeneration: %v %v", finished, err)
							}
						}
					}
				}

				// An ineligible file that was never tracked remains outside the
				// aggregate, unlike a tracked file whose eligibility changes.
				untracked := f.file(t, folder, "untracked")
				f.exec(t, `UPDATE public.media_files SET `+change.sql+` WHERE id=$1`, untracked)
				admin := NewAdmin(f.pool, identityStore(testStore), nil)
				readLibrary := func() LibraryStatus {
					t.Helper()
					libraries, err := admin.LibraryStatuses(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					for _, library := range libraries {
						if library.LibraryID == folder {
							return library
						}
					}
					t.Fatal("opted-in library absent")
					return LibraryStatus{}
				}
				before := readLibrary()
				if before.Pending+before.Running+before.Ready+before.Unusable != 1 || before.SheetBytes != 620_000 {
					t.Fatalf("eligible tracked publication: %+v", before)
				}
				if state == stateReady && before.Ready != 1 {
					t.Fatalf("ready publication: %+v", before)
				}
				f.exec(t, `UPDATE public.media_files SET `+change.sql+` WHERE id=$1`, file)
				assertCurrentStatus := func() {
					t.Helper()
					files, err := admin.ItemStatus(t.Context(), content)
					if err != nil || len(files) != 1 || files[0].State != change.state {
						t.Fatalf("current ineligible item status: %+v %v", files, err)
					}
					wantUnusable := 1
					if change.state == stateMissing {
						wantUnusable = 0
					}
					library := readLibrary()
					if library.Pending != 0 || library.Running != 0 || library.Ready != 0 || library.Unusable != wantUnusable || library.SheetBytes != before.SheetBytes {
						t.Fatalf("current ineligible library status: %+v; item status: %+v", library, files[0])
					}
				}
				assertCurrentStatus()
				if row, ok := f.row(t, file); !ok || row.state != state || row.revision == nil || *row.revision != revision {
					t.Fatalf("status read altered persisted generation state: %+v %v", row, ok)
				}
				f.reconcile(t)
				assertCurrentStatus()
				if _, ok := f.row(t, untracked); ok {
					t.Fatal("never-tracked ineligible file entered the queue")
				}
			})
		}
	}
}

func TestAdminRejectsUnsupportedLibraryTypesDB(t *testing.T) {
	for _, libraryType := range []string{"audiobooks", " ebooks ", "podcasts", "unknown"} {
		t.Run(libraryType, func(t *testing.T) {
			f := newFixture(t)
			folder := f.library(t, "movies", true)
			file := f.file(t, folder, "changed-library-type")
			content := fmt.Sprintf("movie:admin-library-type-%d", file)
			f.exec(t, `UPDATE public.media_files SET content_id=$1 WHERE id=$2`, content, file)
			f.reconcile(t)
			f.generate(t, file, "server-a")
			f.exec(t, `UPDATE public.media_folders SET type=$1 WHERE id=$2`, libraryType, folder)
			admin := NewAdmin(f.pool, identityStore(testStore), nil)
			files, err := admin.ItemStatus(t.Context(), content)
			if err != nil || len(files) != 1 || files[0].State != "off" {
				t.Errorf("unsupported library item status: %+v %v", files, err)
			}
			if _, err := admin.Regenerate(t.Context(), content); !errors.Is(err, ErrNotOptedIn) {
				t.Errorf("unsupported library regenerate: %v", err)
			}
			libraries, err := admin.LibraryStatuses(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, library := range libraries {
				if library.LibraryID == folder {
					t.Errorf("unsupported library listed: %+v", library)
				}
			}
		})
	}
}

func TestAdminResolvesMultiEpisodeFileDB(t *testing.T) {
	f := newFixture(t)
	folder := f.library(t, "tv", true)
	fileID := f.file(t, folder, "multi-episode")
	seriesID := fmt.Sprintf("series:admin-range-%d", fileID)
	f.exec(t, `INSERT INTO public.media_items(content_id,type,title,genres) VALUES($1,'series','Range test','{}')`, seriesID)
	first, second, outside := seriesID+":e1", seriesID+":e2", seriesID+":e3"
	for i, episode := range []string{first, second, outside} {
		f.exec(t, `INSERT INTO public.episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,$3,'Episode')`, episode, seriesID, i+1)
	}
	t.Cleanup(func() {
		if _, err := f.pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM public.media_items WHERE content_id=$1`, seriesID); err != nil {
			t.Error(err)
		}
	})
	f.exec(t, `UPDATE public.media_files SET content_id=$1,episode_id=$2,multi_episode_start=1,multi_episode_end=2 WHERE id=$3`, seriesID, first, fileID)
	admin := NewAdmin(f.pool, identityStore(testStore), nil)
	status, err := admin.ItemStatus(t.Context(), second)
	if err != nil || len(status) != 1 || status[0].FileID != fileID {
		t.Fatalf("covered episode: %+v %v", status, err)
	}
	if count, err := admin.Regenerate(t.Context(), second); err != nil || count != 1 {
		t.Fatalf("covered episode regenerate: %d %v", count, err)
	}
	if _, err := admin.ItemStatus(t.Context(), outside); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("outside range: %v", err)
	}
	// Shown in another order, the range spans episodes by the numbers files
	// are named with: the covered episode shown at E3 is filed at E2, and the
	// one shown at E2 is filed at E3.
	f.exec(t, `UPDATE public.episodes SET episode_number=99, file_season_number=1, file_episode_number=3 WHERE content_id=$1`, outside)
	f.exec(t, `UPDATE public.episodes SET episode_number=3, file_season_number=1, file_episode_number=2 WHERE content_id=$1`, second)
	f.exec(t, `UPDATE public.episodes SET episode_number=2 WHERE content_id=$1`, outside)
	if status, err := admin.ItemStatus(t.Context(), second); err != nil || len(status) != 1 || status[0].FileID != fileID {
		t.Fatalf("covered episode shown at E3: %+v %v", status, err)
	}
	if _, err := admin.ItemStatus(t.Context(), outside); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("episode shown at E2 outside the range: %v", err)
	}
	f.exec(t, `UPDATE public.media_files SET missing_since=now() WHERE id=$1`, fileID)
	for _, episode := range []string{first, second} {
		status, err := admin.ItemStatus(t.Context(), episode)
		if err != nil || len(status) != 1 || status[0].FileID != fileID || status[0].State != stateMissing || status[0].Servable {
			t.Errorf("missing covered episode %s: %+v %v", episode, status, err)
		}
		if count, err := admin.Regenerate(t.Context(), episode); err != nil || count != 0 {
			t.Errorf("missing covered episode regenerate %s: %d %v", episode, count, err)
		}
	}
	if _, err := admin.ItemStatus(t.Context(), outside); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("outside missing range: %v", err)
	}
}

func TestAdminClassifiesIneligibleFilesDB(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		change    string
		previewOn bool
		want      string
	}{
		{"missing_since=now()", true, stateMissing},
		// A missing file in a library with previews off still reports missing,
		// so the dialog hides a replaced file there too (#5749).
		{"missing_since=now()", false, stateMissing},
		{"probe_updated_at=NULL", true, stateUnusable},
		{"duration=0", true, stateUnusable},
		{"video_tracks='[]'::jsonb", true, stateUnusable},
	} {
		folder := f.library(t, "movies", c.previewOn)
		file := f.file(t, folder, c.change)
		content := fmt.Sprintf("movie:ineligible-%d", file)
		f.exec(t, `UPDATE media_files SET content_id=$1, `+c.change+` WHERE id=$2`, content, file)
		status, err := NewAdmin(f.pool, identityStore(testStore), nil).ItemStatus(t.Context(), content)
		if err != nil || len(status) != 1 || status[0].State != c.want {
			t.Fatalf("%s (previews on: %v): %+v %v", c.change, c.previewOn, status, err)
		}
	}
}
