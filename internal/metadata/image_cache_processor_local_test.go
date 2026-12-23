package metadata

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// fakeByteImageCacher supports both remote and byte caching. CacheImageBytes
// builds the base path the way the real cacher does so key assertions hold.
type fakeByteImageCacher struct {
	fakeImageCacher
	byteReqs  [][]byte
	bytesReq  []CacheImageRequest
	thumbhash string
}

func (f *fakeByteImageCacher) CacheImageBytes(_ context.Context, data []byte, req CacheImageRequest) (*CacheImageResult, error) {
	f.byteReqs = append(f.byteReqs, data)
	f.bytesReq = append(f.bytesReq, req)
	if f.err != nil {
		return nil, f.err
	}
	return &CacheImageResult{
		BasePath:  fmt.Sprintf("%s/%s/%s/%s/%s", req.ProviderID, req.ContentType, req.ContentID, req.KeyDiscriminator, ImageTypeToString(req.ImageType)),
		Thumbhash: f.thumbhash,
		Ext:       ".webp",
	}, nil
}

type fakeLibraryRootResolver struct {
	roots []string
	err   error
}

func (f *fakeLibraryRootResolver) LibraryRootsForContent(context.Context, string) ([]string, error) {
	return f.roots, f.err
}

func localArtworkJob(sourcePath string) *models.MetadataImageCacheJob {
	return &models.MetadataImageCacheJob{
		ID:                7,
		TargetType:        ImageCacheTargetItem,
		TargetContentID:   "movie-1",
		SeriesID:          "movie-1",
		SourcePath:        sourcePath,
		ProviderID:        "local",
		ProviderContentID: "movie-1",
		ContentType:       "movies",
		ImageType:         ImageCacheImagePoster,
	}
}

func newLocalProcessorForTest(
	job *models.MetadataImageCacheJob,
	roots []string,
) (*ImageCacheProcessor, *fakeImageCacheJobs, *fakeByteImageCacher, *fakeItemArtworkUpdater) {
	jobs := &fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{job}}
	cacher := &fakeByteImageCacher{thumbhash: "th-new"}
	items := &fakeItemArtworkUpdater{updated: true}
	p := NewImageCacheProcessorWithTargets(jobs, cacher, nil, ImageCacheProcessorTargets{Items: items})
	p.SetLibraryRootResolver(&fakeLibraryRootResolver{roots: roots})
	return p, jobs, cacher, items
}

func writeLocalPoster(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "poster.jpg")
	if err := os.WriteFile(path, []byte("poster-bytes"), 0o644); err != nil {
		t.Fatalf("writing poster: %v", err)
	}
	return path
}

// A local source outside the library roots, through a ".." or a symlinked
// leaf, or missing on disk is never read or cached; all but the symlink fail
// as stable failures, fingerprinted sources included.
func TestProcessLocalImageRejectsUnreadableSources(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source func(t *testing.T, root, outside string) string
		stable bool
	}{
		{name: "outside roots", stable: true, source: func(t *testing.T, _, outside string) string {
			return "file://" + writeLocalPoster(t, outside)
		}},
		{name: "dot-dot traversal", stable: true, source: func(t *testing.T, root, outside string) string {
			posterPath := writeLocalPoster(t, outside)
			return "file://" + root + "/../" + filepath.Base(outside) + "/" + filepath.Base(posterPath)
		}},
		{name: "missing file", stable: true, source: func(_ *testing.T, root, _ string) string {
			return "file://" + filepath.Join(root, "poster.jpg")
		}},
		{name: "symlinked leaf", source: func(t *testing.T, root, _ string) string {
			target := writeLocalPoster(t, root)
			link := filepath.Join(root, "linked.jpg")
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			return "file://" + link
		}},
		{name: "fingerprinted, outside root", stable: true, source: func(t *testing.T, _, outside string) string {
			return fingerprintedSource(t, writeLocalPoster(t, outside))
		}},
		{name: "fingerprinted, dot-dot", stable: true, source: func(t *testing.T, root, outside string) string {
			rel, err := filepath.Rel(root, writeLocalPoster(t, outside))
			if err != nil {
				t.Fatalf("rel: %v", err)
			}
			return "file://" + root + string(filepath.Separator) + rel + "?v=12-1"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			job := localArtworkJob(tc.source(t, root, t.TempDir()))
			p, jobs, cacher, _ := newLocalProcessorForTest(job, []string{root})

			stats, err := p.RunOnce(context.Background(), "w1", 10, 1)
			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if stats.Failed != 1 || len(cacher.bytesReq) != 0 {
				t.Fatalf("stats = %+v, reads = %d; want 1 failed and nothing read or cached", stats, len(cacher.bytesReq))
			}
			if tc.stable && !isStableProviderImageFailure(jobs.failedText) {
				t.Fatalf("failure %q must be a stable failure", jobs.failedText)
			}
		})
	}
}

func TestProcessLocalImageAcceptsLogicalPathUnderSymlinkedRoot(t *testing.T) {
	// The scanner records logical paths under symlinked roots; confinement is
	// deliberately lexical-on-logical (no EvalSymlinks).
	realRoot := t.TempDir()
	writeLocalPoster(t, realRoot)
	linkParent := t.TempDir()
	linkedRoot := filepath.Join(linkParent, "library")
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	job := localArtworkJob("file://" + filepath.Join(linkedRoot, "poster.jpg"))
	p, jobs, cacher, _ := newLocalProcessorForTest(job, []string{linkedRoot})

	stats, err := p.RunOnce(context.Background(), "w1", 10, 1)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.Succeeded != 1 {
		t.Fatalf("stats = %+v (failed text %q), want success under symlinked root", stats, jobs.failedText)
	}
	if len(cacher.bytesReq) != 1 {
		t.Fatal("expected the logical path to be read and cached")
	}
}

func TestProcessLocalImageFailsWithoutRootResolver(t *testing.T) {
	root := t.TempDir()
	posterPath := writeLocalPoster(t, root)
	job := localArtworkJob("file://" + posterPath)
	jobs := &fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{job}}
	cacher := &fakeByteImageCacher{thumbhash: "th"}
	p := NewImageCacheProcessorWithTargets(jobs, cacher, nil, ImageCacheProcessorTargets{Items: &fakeItemArtworkUpdater{updated: true}})

	stats, err := p.RunOnce(context.Background(), "w1", 10, 1)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.Failed != 1 {
		t.Fatalf("stats = %+v, want failure without a library root resolver", stats)
	}
	if len(cacher.bytesReq) != 0 {
		t.Fatal("must not cache without confinement roots")
	}
}

func fingerprintedSource(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	return LocalImageSourceURL(path, info.Size(), info.ModTime())
}

// recordingRootResolver records which content the processor asked roots for.
type recordingRootResolver struct {
	roots []string
	asked []string
}

func (r *recordingRootResolver) LibraryRootsForContent(_ context.Context, contentID string) ([]string, error) {
	r.asked = append(r.asked, contentID)
	return r.roots, nil
}

// An NFO actor photo is a person job whose SeriesID names the title that
// credited it, so the read is confined to that title's library roots. Its
// source carries discovery's fingerprint, and the person's photo is set only
// while the stored source is that fingerprinted source.
func TestProcessLocalPersonPhotoConfinedToTitleRoots(t *testing.T) {
	root := t.TempDir()
	photo := filepath.Join(root, ".actors", "Lead.jpg")
	if err := os.MkdirAll(filepath.Dir(photo), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(photo, []byte("photo-bytes"), 0o644); err != nil {
		t.Fatalf("writing photo: %v", err)
	}
	source := fingerprintedSource(t, photo)
	job := &models.MetadataImageCacheJob{
		ID:                9,
		TargetType:        ImageCacheTargetPerson,
		TargetContentID:   "287",
		SeriesID:          "movie-1",
		SourcePath:        source,
		ProviderID:        imageCacheLocalProviderID,
		ProviderContentID: "287",
		ContentType:       personImageContentType,
		ImageType:         ImageCacheImageProfile,
	}
	jobs := &fakeImageCacheJobs{claimed: []*models.MetadataImageCacheJob{job}}
	cacher := &fakeByteImageCacher{thumbhash: "th"}
	people := &fakePersonPhotoUpdater{updated: true}
	roots := &recordingRootResolver{roots: []string{root}}
	p := NewImageCacheProcessorWithTargets(jobs, cacher, nil, ImageCacheProcessorTargets{People: people})
	p.SetLibraryRootResolver(roots)

	stats, err := p.RunOnce(context.Background(), "w1", 10, 1)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.Succeeded != 1 || len(cacher.byteReqs) != 1 || string(cacher.byteReqs[0]) != "photo-bytes" {
		t.Fatalf("stats = %+v, reads = %d (failed text %q)", stats, len(cacher.byteReqs), jobs.failedText)
	}
	if !reflect.DeepEqual(roots.asked, []string{"movie-1"}) {
		t.Errorf("roots asked for %v, want the crediting title", roots.asked)
	}
	if people.personID != 287 || people.sourcePath != source || !strings.HasPrefix(people.cachedPath, "local/people/287/") {
		t.Errorf("person update = %+v", people)
	}
}

// A directory swapped for a symlink to outside the library after the path was
// resolved must not let the read follow it out: the open goes through the
// root handle taken before resolution.
func TestReadLocalImageFileRefusesDirectorySwappedAfterResolution(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	showDir := filepath.Join(root, "Show")
	if err := os.Mkdir(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	posterPath := writeLocalPoster(t, showDir)
	if err := os.WriteFile(filepath.Join(outside, "poster.jpg"), []byte("outside-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	opened := openLibraryRoots([]string{root})
	defer closeLibraryRoots(opened)
	resolvedPath, resolvedRoot, err := localImagePathResolvedWithinRoots(posterPath, []string{root})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	handle, _ := openedLibraryRootFor(opened, resolvedRoot)
	rel, err := filepath.Rel(resolvedRoot, resolvedPath)
	if handle == nil || err != nil {
		t.Fatalf("pinned root %v, rel error %v", handle, err)
	}
	// Swap the show directory for a link out of the library.
	if err := os.Rename(showDir, filepath.Join(root, "Show.moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, showDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	data, err := readLocalImageFileContext(t.Context(), posterPath, handle, rel)
	if err == nil || strings.Contains(string(data), "outside") {
		t.Fatalf("read %q (err %v) through a swapped directory, want an error", data, err)
	}
}

// A library root replaced by a link out of the library after Silo opened it
// cannot redirect the read, whether the swap lands before or after the image
// path is resolved.
func TestReadConfinedLocalImageRefusesRootSwappedAfterOpening(t *testing.T) {
	setup := func(t *testing.T) (root, posterPath, outside string) {
		t.Helper()
		base := t.TempDir()
		root = filepath.Join(base, "library")
		outside = filepath.Join(base, "outside")
		for dir, content := range map[string]string{root: "poster-bytes", outside: "outside-bytes"} {
			if err := os.MkdirAll(filepath.Join(dir, "Show"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "Show", "poster.jpg"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root, filepath.Join(root, "Show", "poster.jpg"), outside
	}
	swapRoot := func(t *testing.T, root, outside string) {
		t.Helper()
		if err := os.Rename(root, root+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, root); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}

	t.Run("swapped before resolution", func(t *testing.T) {
		root, posterPath, outside := setup(t)
		opened := openLibraryRoots([]string{root})
		defer closeLibraryRoots(opened)
		swapRoot(t, root, outside)

		_, resolvedRoot, err := localImagePathResolvedWithinRoots(posterPath, []string{root})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if handle, _ := openedLibraryRootFor(opened, resolvedRoot); handle != nil {
			t.Fatal("the replacement root matched the root opened before the swap")
		}
	})

	t.Run("swapped after resolution", func(t *testing.T) {
		root, posterPath, outside := setup(t)
		opened := openLibraryRoots([]string{root})
		defer closeLibraryRoots(opened)
		resolvedPath, resolvedRoot, err := localImagePathResolvedWithinRoots(posterPath, []string{root})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		handle, _ := openedLibraryRootFor(opened, resolvedRoot)
		rel, err := filepath.Rel(resolvedRoot, resolvedPath)
		if handle == nil || err != nil {
			t.Fatalf("pinned root %v, rel error %v", handle, err)
		}
		swapRoot(t, root, outside)

		data, err := readLocalImageFileContext(t.Context(), posterPath, handle, rel)
		if err == nil || strings.Contains(string(data), "outside") {
			t.Fatalf("read %q (err %v) after the root was swapped, want an error", data, err)
		}
	})
}

// A root the process cannot open is a read failure, not a path outside the
// library, so it never gets the stable out-of-roots classification.
func TestReadConfinedLocalImageReportsUnopenableRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := filepath.Join(t.TempDir(), "library")
	showDir := filepath.Join(root, "Show")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	posterPath := writeLocalPoster(t, showDir)
	// Traverse-only: the poster is reachable, but the root cannot be opened.
	if err := os.Chmod(root, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })

	_, err := readConfinedLocalImageContext(t.Context(), posterPath, []string{root})
	if err == nil || !strings.Contains(err.Error(), "local image forbidden") {
		t.Fatalf("err = %v, want the forbidden failure", err)
	}
}

// A library root that cannot be stat'ed after the path resolved says nothing
// about confinement, so it is a retryable read failure, not the stable
// out-of-roots one; a resolved root that is none of the opened roots is.
func TestOpenedLibraryRootForSeparatesStatFailuresFromEscapes(t *testing.T) {
	root := t.TempDir()
	opened := openLibraryRoots([]string{root})
	defer closeLibraryRoots(opened)

	if handle, err := openedLibraryRootFor(opened, filepath.Join(root, "gone")); handle != nil || err == nil {
		t.Fatalf("missing resolved root = (%v, %v), want an error", handle, err)
	}
	if handle, err := openedLibraryRootFor(opened, t.TempDir()); handle != nil || err != nil {
		t.Fatalf("other directory = (%v, %v), want no root and no error", handle, err)
	}
	if handle, err := openedLibraryRootFor(opened, root); handle == nil || err != nil {
		t.Fatalf("the root itself = (%v, %v), want its handle", handle, err)
	}
}

// A network file system can give a file a new inode number between the Lstat
// and the open while nothing changed, and that must not refuse the artwork.
// A leaf that is really another file still is refused, as a failure that
// retries rather than parks, and the open never waits on a pipe.
func TestReadLocalImageFileSurvivesInodeOnlyChange(t *testing.T) {
	setup := func(t *testing.T) (dir, path string, root *os.Root, mtime time.Time) {
		t.Helper()
		dir = t.TempDir()
		path = writeLocalPoster(t, dir)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		root, err = os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		t.Cleanup(func() { testHookBeforeLocalImageOpen = nil })
		return dir, path, root, info.ModTime()
	}

	t.Run("same bytes under a new inode", func(t *testing.T) {
		dir, path, root, mtime := setup(t)
		testHookBeforeLocalImageOpen = func(string) {
			copyPath := filepath.Join(dir, "poster.copy")
			if err := os.WriteFile(copyPath, []byte("poster-bytes"), 0o644); err != nil {
				t.Error(err)
				return
			}
			if err := os.Chtimes(copyPath, mtime, mtime); err != nil {
				t.Error(err)
			}
			if err := os.Rename(copyPath, path); err != nil {
				t.Error(err)
			}
		}
		data, err := readLocalImageFileContext(t.Context(), path, root, "poster.jpg")
		if err != nil || string(data) != "poster-bytes" {
			t.Fatalf("read %q, %v; want the poster after an inode-only change", data, err)
		}
	})

	for _, tc := range []struct {
		name string
		swap func(t *testing.T, dir, path string)
	}{
		{"link to a file of another size", func(t *testing.T, dir, path string) {
			other := filepath.Join(dir, "other.jpg")
			if err := os.WriteFile(other, []byte("a different, longer body"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("other.jpg", path); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
		{"pipe", func(t *testing.T, _, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0o644); err != nil {
				t.Skipf("pipes unavailable: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, path, root, _ := setup(t)
			testHookBeforeLocalImageOpen = func(string) { tc.swap(t, dir, path) }
			// An open that waits on a pipe never returns by itself: after a
			// bound, a writer opens the pipe so the read ends and the test can
			// say what went wrong.
			var waited atomic.Bool
			release := time.AfterFunc(10*time.Second, func() {
				waited.Store(true)
				if f, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
					_ = f.Close()
				}
			})
			data, err := readLocalImageFileContext(t.Context(), path, root, "poster.jpg")
			release.Stop()
			if waited.Load() {
				t.Fatal("the open waited on the swapped-in leaf")
			}
			if err == nil || len(data) != 0 {
				t.Fatalf("read %q, %v; want a refusal", data, err)
			}
			if !strings.Contains(err.Error(), "local image read failed: file changed while it was opened") {
				t.Fatalf("err = %v, want the changed-file failure", err)
			}
			if isStableProviderImageFailure(err.Error()) {
				t.Fatalf("%q parks the job for good; a swapped leaf must retry", err)
			}
		})
	}
}

// replayingJobs is a job store that also replays refused local artwork: it
// answers each call from replays, then reports done.
type replayingJobs struct {
	fakeImageCacheJobs
	replays []replayResult
	calls   int
}

type replayResult struct {
	done bool
	err  error
}

func (r *replayingJobs) ReplayRefusedLocalArtwork(context.Context) (bool, error) {
	r.calls++
	if r.calls > len(r.replays) {
		return true, nil
	}
	got := r.replays[r.calls-1]
	return got.done, got.err
}

// A drain asks for the one-time replay before it claims, keeps asking until
// the store says it ran, and goes on draining when the replay fails.
func TestDrainUntilIdleReplaysRefusedLocalArtworkUntilDone(t *testing.T) {
	jobs := &replayingJobs{replays: []replayResult{
		{err: errors.New("database unavailable")},
		{done: false},
		{done: true},
	}}
	p := NewImageCacheProcessorWithTargets(jobs, &fakeByteImageCacher{}, nil, ImageCacheProcessorTargets{})
	for drain, wantCalls := range []int{1, 2, 3, 3, 3} {
		if _, err := p.DrainUntilIdle(context.Background(), "w1", 10, 1, 0, nil); err != nil {
			t.Fatalf("drain %d: %v", drain+1, err)
		}
		if jobs.calls != wantCalls {
			t.Fatalf("after drain %d the replay was asked %d times, want %d", drain+1, jobs.calls, wantCalls)
		}
	}
}

// dueJobs always has a due job, and has replayed.
type dueJobs struct{ replayingJobs }

func (*dueJobs) HasDrainWork(context.Context, time.Time) (bool, error) { return true, nil }

// A job left in the queue when caching was turned off is no reason to run: a
// drain leaves it there, and would record an empty run every minute. The replay
// of refused artwork still has to run.
func TestHasDrainWorkWithCachingOff(t *testing.T) {
	p := NewImageCacheProcessorWithTargets(&dueJobs{}, &fakeByteImageCacher{}, nil, ImageCacheProcessorTargets{})
	p.SetEnabled(false)
	expect := func(step string, want bool) {
		t.Helper()
		if got, err := p.HasDrainWork(t.Context()); err != nil || got != want {
			t.Fatalf("%s: HasDrainWork = %v, %v; want %v", step, got, err, want)
		}
	}
	expect("caching off, replay not done", true)
	if _, err := p.DrainUntilIdle(t.Context(), "w1", 10, 1, 0, nil); err != nil {
		t.Fatal(err)
	}
	expect("caching off, replay done", false)
	p.SetEnabled(true)
	expect("caching on again", true)
}
