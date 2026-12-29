package scanbench

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
)

// libraryVersion changes whenever the same configuration generates different
// files, so a kept library from an older harness is not reused.
const libraryVersion = 3

// LibraryConfig describes a generated library. The same configuration always
// generates the same names, bytes, sizes and modification times.
type LibraryConfig struct {
	Movies   int    `json:"movies"`
	Episodes int    `json:"episodes"`
	Seed     uint64 `json:"seed"`
	// LargeTails includes clips whose last seconds are too large for the Go
	// reader. They are 16 MB each, so large libraries leave them out.
	LargeTails bool `json:"large_tails,omitempty"`
	// Folders spreads each library over this many root folders, as servers with
	// several drives have. Silo matches the root folders side by side.
	Folders int `json:"folders,omitempty"`
	// LocalPercent is how many titles in a hundred have NFO files and artwork
	// next to their media, 33 when it is zero.
	LocalPercent int `json:"local_percent,omitempty"`
}

func (c LibraryConfig) localShare() float64 { return float64(cmp.Or(c.LocalPercent, 33)) / 100 }

// stubTitle is what the stub providers know about one title.
type stubTitle struct {
	Kind    string  `json:"kind"`
	Title   string  `json:"title"`
	Year    int     `json:"year"`
	TMDB    int     `json:"tmdb"`
	TVDB    int     `json:"tvdb,omitempty"`
	Seasons []int   `json:"seasons,omitempty"` // episodes in season 1, 2, ...
	Weight  float64 `json:"weight"`            // popularity, sizes the replies
	Foreign bool    `json:"foreign,omitempty"` // original language isn't the library's
	Tie     bool    `json:"tie,omitempty"`     // another title shares the name and year
}

// libraryFile is one file of a title, with its path relative to the root.
type libraryFile struct {
	Path    string
	Clip    clipKind // empty for a sidecar
	Data    []byte   // a sidecar's content
	Season  int
	Episode int
	Last    int // the last episode in a file that holds several, else 0
	// Catalog reports that a scan must attach the file to its title. Extras,
	// samples, themes and ignored files are false.
	Catalog bool
}

// libraryTitle is one generated movie or series.
type libraryTitle struct {
	stubTitle
	Folder string
	Known  bool // the providers know it
	Named  bool // its folder or NFO file gives an ID, which is a match by itself
	Files  []libraryFile
}

// Library is a generated movie or series tree. It holds no list of its files:
// titles are generated again when needed, so a pass's memory is Silo's own.
type Library struct {
	Kind string
	Root string
	// View is where Silo finds the library: Root, or the same files through a
	// network mount. The harness never touches the files there, because its own
	// reads would fill the client's cache.
	View   string
	Config LibraryConfig
	clips  *clipSet
	// base is how many titles the initial library has. Titles from base up
	// are the ones later passes add.
	base     int
	added    []addedFiles
	replaced map[string]bool // paths whose file a later pass took away
}

// addedFiles is what one operation of a later pass put into the tree.
type addedFiles struct {
	title libraryTitle
	files []libraryFile
}

var titleAdjectives = strings.Fields(`Amber Ancient Autumn Bitter Blazing Borrowed Broken Burning Careful Cobalt Copper Crimson
	Crooked Crystal Curious Daring Desert Distant Drifting Eager Electric Emerald Endless Faded Fallen Fearless Feral Fierce
	Floating Forgotten Fragile Frozen Gentle Gilded Golden Hidden Hollow Honest Humble Hungry Idle Iron Ivory Jagged Jade
	Kindred Lonely Lost Lucky Marble Mellow Midnight Misty Modern Narrow Nimble Northern Obsidian Pale Patient Quiet Radiant
	Reckless Restless Rising Rusted Sacred Savage Scarlet Secret Shallow Silent Silver Sleeping Solemn Southern Stolen
	Stubborn Sunken Tender Thirsty Thunder Timid Twilight Uncharted Velvet Violet Wandering Wicked Wild Winter Wooden Young`)

var titleNouns = strings.Fields(`Anchor Archive Avenue Balcony Bandit Beacon Bridge Canyon Captain Caravan Carousel Castle
	Cathedral Chapel Clock Comet Compass Corridor Cottage Courier Crossing Crown Dancer Diamond Engine Falcon Farmer Ferry
	Fiddler Forest Fortress Fountain Furnace Garden Garrison Glacier Governor Harbor Harvest Hermit Highway Horizon Hunter
	Island Jester Journal Juggler Kingdom Kite Labyrinth Lagoon Lantern Lighthouse Locksmith Machine Magician Mariner Market
	Meadow Merchant Mirror Monarch Monument Mountain Museum Nomad Oasis Orchard Outpost Painter Palace Parade Passenger
	Pilgrim Pilot Pirate Plateau Poet Prairie Prophet Puppet Railway Ranger Refuge River Sailor Sanctuary Scholar Shepherd
	Signal Singer Skyline Sparrow Stranger Tailor Temple Theater Tiger Tower Traveler Treasure Valley Village Violin Voyage
	Watchman Waterfall Whisper Widow Window Wolf`)

var titlePlaces = strings.Fields(`Aldermoor Ashford Belhaven Blackpool Brindle Caldera Carrow Clearwater Cormorant Dunmore
	Eastmarch Elmsworth Fairhaven Falmouth Glenrock Greywater Hallow Hartwell Highgate Inverness Jarrow Kestrel Kingsport
	Larkspur Lindholm Marrow Meridian Milford Northgate Oakham Osprey Pemberton Quillon Ravenna Redcliff Rosewood Saltmarsh
	Sedgewick Silverton Stonebridge Tamarack Thornbury Umber Valmont Wexford Whitby Windermere Wycombe Yarrow Zephyr`)

// syntheticTitleName returns a distinct, ordinary title for every index.
func syntheticTitleName(kind string, index int) string {
	pairs := len(titleAdjectives) * len(titleNouns)
	// Spread neighbors: 7919 is prime and shares no factor with either list.
	pair := index % pairs * 7919 % pairs
	if kind == kindSeries {
		pair = pairs - 1 - pair
	}
	name := titleAdjectives[pair%len(titleAdjectives)] + " " + titleNouns[pair/len(titleAdjectives)]
	if round := index / pairs; round > 0 {
		name += " of " + titlePlaces[(round-1)%len(titlePlaces)]
		if again := (round - 1) / len(titlePlaces); again > 0 {
			name += " and " + titlePlaces[(again-1)%len(titlePlaces)]
		}
	}
	if kind == kindSeries {
		return "The " + name
	}
	return name
}

func titleRand(seed uint64, parts ...any) *rand.Rand {
	h := fnv.New64a()
	_, _ = fmt.Fprint(h, parts...)
	return rand.New(rand.NewPCG(seed, h.Sum64())) //nolint:gosec // Deterministic test data, not a secret.
}

// movie generates the film with this index, and always the same one.
func (l *Library) movie(index int) libraryTitle { return l.place(l.generateMovie(index), index) }

// series generates the show with this index. See generateSeries for limit.
func (l *Library) series(index, limit int) libraryTitle {
	return l.place(l.generateSeries(index, limit), index)
}

// place moves a title into its root folder.
func (l *Library) place(t libraryTitle, index int) libraryTitle {
	if l.Config.Folders <= 1 {
		return t
	}
	folder := rootFolder(index % l.Config.Folders)
	if t.Folder != "" { // else the file lies in the root folder itself
		t.Folder = folder + "/" + t.Folder
	}
	for i := range t.Files {
		t.Files[i].Path = folder + "/" + t.Files[i].Path
	}
	return t
}

func rootFolder(i int) string { return fmt.Sprintf("drive%d", i+1) }

// Roots are the root folders Silo is told to scan.
func (l *Library) Roots() []string {
	if l.Config.Folders <= 1 {
		return []string{l.View}
	}
	roots := make([]string, l.Config.Folders)
	for i := range roots {
		roots[i] = filepath.Join(l.View, rootFolder(i))
	}
	return roots
}

func (l *Library) generateMovie(index int) libraryTitle {
	r := titleRand(l.Config.Seed, "movie", index)
	t := libraryTitle{stubTitle: stubTitle{
		Kind:    kindMovie,
		Title:   syntheticTitleName(kindMovie, index),
		Year:    2025 - int(float64(75)*r.Float64()*r.Float64()),
		TMDB:    1_000_000 + index,
		Weight:  r.Float64() * r.Float64() * r.Float64(),
		Foreign: r.Float64() < 0.1,
	}}
	t.Known = r.Float64() >= 0.03
	tagged := r.Float64() < 0.2
	t.Named = tagged
	t.Tie = !tagged && r.Float64() < 0.02
	stem := fmt.Sprintf("%s (%d)", t.Title, t.Year)
	folder := stem
	if tagged {
		folder += fmt.Sprintf(" {tmdb-%d}", t.TMDB)
	}
	name := stem
	if r.Float64() < 0.3 {
		name = fmt.Sprintf("%s.%d.1080p.BluRay.x264-BENCH", strings.ReplaceAll(t.Title, " ", "."), t.Year)
	}
	loose := !tagged && r.Float64() < 0.02
	t.Folder = folder
	video := func(suffix string) {
		clip := l.clips.pick(r, l.Config.LargeTails)
		t.Files = append(t.Files, libraryFile{Path: folder + "/" + name + suffix + clip.ext(), Clip: clip, Catalog: true})
	}
	switch v := r.Float64(); {
	case loose:
		t.Folder = ""
		clip := l.clips.pick(r, l.Config.LargeTails)
		t.Files = append(t.Files, libraryFile{Path: name + clip.ext(), Clip: clip, Catalog: true})
		return t
	case v < 0.08:
		name = stem
		video(" - 1080p")
		video(" - 2160p")
	case v < 0.09:
		name = stem
		video("")
		video(" {edition-Director's Cut}")
	case v < 0.10:
		name = stem
		video(" - cd1")
		video(" - cd2")
	default:
		video("")
	}
	sidecar := func(path string, data []byte) {
		t.Files = append(t.Files, libraryFile{Path: folder + "/" + path, Data: data})
	}
	if r.Float64() < l.Config.localShare() {
		t.Named = true
		sidecar(name+".nfo", movieNFO(t.stubTitle))
		sidecar("poster.jpg", l.clips.image("poster", folder))
		sidecar("fanart.jpg", l.clips.image("fanart", folder))
	}
	if r.Float64() < 0.25 {
		sidecar(name+".en.srt", subtitleText)
	}
	if r.Float64() < 0.05 {
		sidecar("Subs/"+name+".de.srt", subtitleText)
	}
	if r.Float64() < 0.10 {
		sidecar(name+"-trailer.mkv", nil)
		t.Files[len(t.Files)-1].Clip = clipPlain
	}
	if r.Float64() < 0.03 {
		sidecar("Featurettes/Making the Film.mkv", nil)
		t.Files[len(t.Files)-1].Clip = clipPlain
	}
	if r.Float64() < 0.02 {
		sidecar("Samples/.nomedia", []byte{})
		sidecar("Samples/clip one.mkv", nil)
		t.Files[len(t.Files)-1].Clip = clipPlain
	}
	if r.Float64() < 0.01 {
		sidecar(".ignore", []byte("*.preview.mkv\n"))
		sidecar(name+".preview.mkv", nil)
		t.Files[len(t.Files)-1].Clip = clipPlain
	}
	return t
}

// seriesSeasons draws a show's shape: most have a few seasons, some have many.
func seriesSeasons(r *rand.Rand) []int {
	count := 1
	for count < 25 && r.Float64() < 0.62 {
		count++
	}
	perSeason := []int{6, 8, 10, 10, 13, 22}[r.IntN(6)]
	seasons := make([]int, count)
	for i := range seasons {
		seasons[i] = perSeason
	}
	return seasons
}

// generateSeries makes show number index with at most limit episodes on disk
// (limit <= 0 for all of them). The providers list one more episode in the
// last season and one more season than the library holds, so later passes can
// add both.
func (l *Library) generateSeries(index, limit int) libraryTitle {
	r := titleRand(l.Config.Seed, "series", index)
	t := libraryTitle{stubTitle: stubTitle{
		Kind:    kindSeries,
		Title:   syntheticTitleName(kindSeries, index),
		Year:    2024 - int(float64(45)*r.Float64()*r.Float64()),
		TMDB:    2_000_000 + index,
		TVDB:    300_000 + index,
		Weight:  r.Float64() * r.Float64() * r.Float64(),
		Foreign: r.Float64() < 0.1,
	}}
	t.Known = r.Float64() >= 0.02
	onDisk := seriesSeasons(r)
	stem := fmt.Sprintf("%s (%d)", t.Title, t.Year)
	t.Folder = stem
	if r.Float64() < 0.2 {
		t.Named = true
		t.Folder += fmt.Sprintf(" {tvdb-%d}", t.TVDB)
	}
	managed := r.Float64() < l.Config.localShare()
	t.Named = t.Named || managed
	subtitles := r.Float64() < 0.2
	multi := r.Float64() < 0.03
	clip := l.clips.pick(r, false)
	written := 0
	for i := range onDisk {
		if limit > 0 && written+onDisk[i] > limit {
			onDisk[i] = limit - written
			onDisk = onDisk[:i+1]
		}
		written += onDisk[i]
		if limit > 0 && written == limit {
			onDisk = onDisk[:i+1]
			break
		}
	}
	t.Seasons = append(slices.Clone(onDisk), 8)
	t.Seasons[len(onDisk)-1]++
	add := func(f libraryFile) {
		f.Path = t.Folder + "/" + f.Path
		t.Files = append(t.Files, f)
	}
	for i, episodes := range onDisk {
		season := i + 1
		for e := 1; e <= episodes; e++ {
			if multi && season == 1 && e == 2 && episodes > 2 {
				continue
			}
			last := e
			if multi && season == 1 && e == 1 && episodes > 2 {
				last = 2
			}
			for _, f := range l.episodeFiles(t.stubTitle, clip, season, e, last, managed, subtitles) {
				add(f)
			}
		}
		if managed {
			add(libraryFile{Path: fmt.Sprintf("season%02d-poster.jpg", season), Data: l.clips.image("poster", t.Folder, season)})
		}
	}
	if managed {
		add(libraryFile{Path: "tvshow.nfo", Data: seriesNFO(t.stubTitle)})
		add(libraryFile{Path: "poster.jpg", Data: l.clips.image("poster", t.Folder)})
		add(libraryFile{Path: "fanart.jpg", Data: l.clips.image("fanart", t.Folder)})
	}
	if r.Float64() < 0.05 {
		add(libraryFile{Path: "Trailers/Season Preview.mkv", Clip: clipPlain})
	}
	if r.Float64() < 0.05 {
		add(libraryFile{Path: "theme.mp3", Clip: clipTheme})
	}
	return t
}

func (l *Library) episodeFiles(t stubTitle, clip clipKind, season, episode, last int, managed, subtitles bool) []libraryFile {
	stem := fmt.Sprintf("Season %02d/%s (%d) - S%02dE%02d", season, t.Title, t.Year, season, episode)
	if last > episode {
		stem += fmt.Sprintf("-E%02d", last)
	} else {
		last = 0
	}
	files := []libraryFile{{Path: stem + clip.ext(), Clip: clip, Season: season, Episode: episode, Last: last, Catalog: true}}
	if managed {
		files = append(files,
			libraryFile{Path: stem + ".nfo", Data: episodeNFO(season, episode)},
			libraryFile{Path: stem + "-thumb.jpg", Data: l.clips.image("fanart", t.Title, season, episode)})
	}
	if subtitles {
		files = append(files, libraryFile{Path: stem + ".en.srt", Data: subtitleText})
	}
	return files
}

// eachTitle calls visit for the titles of the initial library, in order.
func (l *Library) eachTitle(visit func(libraryTitle) error) error {
	l.base = 0
	if l.Kind == kindMovies {
		for i := range max(l.Config.Movies, 1) {
			if err := visit(l.movie(i)); err != nil {
				return err
			}
		}
		l.base = max(l.Config.Movies, 1)
		return nil
	}
	for left := max(l.Config.Episodes, 1); left > 0; l.base++ {
		t := l.series(l.base, left)
		for _, f := range t.Files {
			if f.Catalog {
				left--
			}
		}
		// A file holding two episodes counts as one here.
		if err := visit(t); err != nil {
			return err
		}
	}
	return nil
}

// OpenLibrary generates the library under dir, or reuses the one already there
// when its configuration is the same. Files that later passes of an earlier
// run added are removed first. While other runs read dir neither may happen, so
// the library has to be there as it was generated.
//
// view is where Silo finds dir, empty for dir itself.
func OpenLibrary(dir, view, kind string, cfg LibraryConfig, clips *clipSet, othersRead bool) (*Library, error) {
	// Silo copies artwork only from an absolute path.
	view, err := filepath.Abs(cmp.Or(view, dir))
	if err != nil {
		return nil, err
	}
	l := &Library{Kind: kind, Root: filepath.Join(dir, kind), View: filepath.Join(view, kind), Config: cfg, clips: clips}
	ready, err := l.generated()
	if err != nil {
		return nil, err
	}
	if othersRead {
		if _, err := os.Stat(l.addedPath()); !ready || err == nil {
			return nil, fmt.Errorf("other runs read %s, and its %s library isn't ready: wait for them", dir, kind)
		}
	}
	if ready {
		if err := l.removeAdded(); err != nil {
			return nil, err
		}
		err = l.eachTitle(func(libraryTitle) error { return nil }) // Counts the titles.
		return l, err
	}
	err = l.generate()
	return l, err
}

// prepareLibrary generates the library unless it is there already. It leaves an
// existing one alone, which another run may be using.
func prepareLibrary(dir, kind string, cfg LibraryConfig, clips *clipSet) error {
	l := &Library{Kind: kind, Root: filepath.Join(dir, kind), Config: cfg, clips: clips}
	if ready, err := l.generated(); err != nil || ready {
		return err
	}
	return l.generate()
}

// marker names the file that says which library a directory holds.
func (l *Library) marker() (path string, content []byte) {
	config, _ := json.Marshal(l.Config) // Leaves out options a library doesn't use, so new ones keep it valid.
	return l.Root + ".library.json", fmt.Appendf(nil, "version %d %s %s\n", libraryVersion, l.Kind, config)
}

func (l *Library) generated() (bool, error) {
	path, want := l.marker()
	have, err := os.ReadFile(path) //nolint:gosec // Benchmark directory chosen by the operator.
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return bytes.Equal(have, want), err
}

func (l *Library) generate() error {
	marker, content := l.marker()
	if _, err := os.Stat(l.Root); err == nil {
		return fmt.Errorf("%s holds another library: choose an empty -library-dir", l.Root)
	}
	if err := os.MkdirAll(l.Root, 0o750); err != nil {
		return err
	}
	var writers errgroup.Group
	writers.SetLimit(min(16, 2*runtime.NumCPU()))
	const atOnce = 2_000
	files := 0
	err := l.eachTitle(func(t libraryTitle) error {
		if files += len(t.Files); files >= atOnce {
			waitForWriteback()
			files = 0
		}
		writers.Go(func() error { return l.write(t.Files) })
		return nil
	})
	if err := errors.Join(err, writers.Wait()); err != nil {
		return err
	}
	return os.WriteFile(marker, content, 0o600)
}

// waitForWriteback lets the disk catch up. A million new files leave as many
// entries to write back, and until then nobody on the machine can unmount
// anything or remove a container. It doesn't wait long for data that others
// keep writing.
func waitForWriteback() {
	const (
		enough  = 200 << 20
		longest = 10 * time.Second
	)
	for started := time.Now(); unwritten() > enough && time.Since(started) < longest; {
		time.Sleep(50 * time.Millisecond)
	}
}

// libraryLock keeps two runs from adding to one library. Each would remove or
// scan what the other added. Runs that only read can share it.
type libraryLock struct {
	file   *os.File
	shared bool
}

func lockLibrary(ctx context.Context, dir string, reads bool) (*libraryLock, error) {
	f, err := os.OpenFile(filepath.Join(dir, "in-use"), os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // Benchmark directory chosen by the operator.
	if err != nil {
		return nil, err
	}
	l := &libraryLock{file: f}
	if err = lockFile(f, syscall.LOCK_EX); err != nil && reads {
		// Another reader may just be opening the library.
		l.shared = true
		err = waitForLock(ctx, f, syscall.LOCK_SH, time.Minute)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("another run uses %s: give each its own -library-dir: %w", dir, err), f.Close())
	}
	return l, nil
}

// share lets other runs read the library from now on.
func (l *libraryLock) share() error {
	l.shared = true
	return lockFile(l.file, syscall.LOCK_SH)
}

func (l *libraryLock) release() { _ = l.file.Close() }

func lockFile(f *os.File, how int) error { return syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB) }

// waitForLock tries until the limit has passed or ctx ends.
func waitForLock(ctx context.Context, f *os.File, how int, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		err := lockFile(f, how)
		if err == nil || !errors.Is(err, syscall.EWOULDBLOCK) || sleepContext(ctx, 100*time.Millisecond) != nil {
			return err
		}
	}
}

// addedPath lists the files later passes added. replacedPath holds those they
// took away, and exists only beside the other.
func (l *Library) addedPath() string    { return l.Root + ".added" }
func (l *Library) replacedPath() string { return l.Root + ".replaced" }

// removeAdded restores the initial library after an earlier run.
func (l *Library) removeAdded() error {
	data, err := os.ReadFile(l.addedPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := l.bringBack(); err != nil {
		return err
	}
	root, err := os.OpenRoot(l.Root) // Nothing outside it can be removed.
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for path := range strings.Lines(string(data)) {
		path = filepath.FromSlash(strings.TrimSuffix(path, "\n"))
		if err := root.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Remove only the folders this left empty.
		for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
			if root.Remove(dir) != nil {
				break
			}
		}
	}
	return os.Remove(l.addedPath())
}

// bringBack returns the files takeAway moved out.
func (l *Library) bringBack() error {
	err := filepath.WalkDir(l.replacedPath(), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		within, err := filepath.Rel(l.replacedPath(), path)
		if err != nil {
			return err
		}
		return os.Rename(path, filepath.Join(l.Root, within)) //nolint:gosec // Nobody else writes to the generated library.
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(l.replacedPath())
}

func (l *Library) recordAdded(files []libraryFile) error {
	f, err := os.OpenFile(l.addedPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	for _, file := range files {
		if _, err := f.WriteString(file.Path + "\n"); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	return f.Close()
}

func (l *Library) write(files []libraryFile) error {
	for _, f := range files {
		if err := l.writeFile(f); err != nil {
			return err
		}
	}
	return nil
}

func (l *Library) writeFile(f libraryFile) error {
	path := filepath.Join(l.Root, filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	// The path decides the content, so both sides of a comparison and every
	// kept library hold the same bytes.
	uid := pathNumber(l.Kind + "/" + f.Path)
	var err error
	if f.Clip == "" {
		err = os.WriteFile(path, f.Data, 0o600)
	} else {
		err = l.clips.write(f.Clip, path, uid)
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", f.Path, err)
	}
	mtime := time.Date(2025, time.January, 1, 0, 0, int(uid%(86400*300)), 0, time.UTC)
	return os.Chtimes(path, mtime, mtime)
}

func pathNumber(path string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(path))
	return h.Sum64()
}

// addNewFiles prepares count additions for one pass: a new movie, or the next
// episode of an existing show. It returns the folder each scan should cover.
func (l *Library) addNewFiles(count int) ([]string, error) {
	if l.Kind == kindMovies {
		return l.addTitles(count)
	}
	return l.extendShows(count, "episode", func(t libraryTitle, season int) []libraryFile {
		episode := t.Seasons[season-1]
		return l.episodeFiles(t.stubTitle, clipOpenChapters, season, episode, episode, false, false)
	})
}

// upgradeFiles replaces the file of count titles by a better one with a name of
// its own, as Radarr and Sonarr do. It returns the folders.
func (l *Library) upgradeFiles(count int) ([]string, error) {
	r := titleRand(l.Config.Seed, "upgrade")
	touched := make(map[string]bool)
	var scopes []string
	for tries := 0; len(scopes) < count; tries++ {
		if tries > 200*count {
			return nil, fmt.Errorf("the library has too few titles for %d upgrades", count)
		}
		var t libraryTitle
		if l.Kind == kindMovies {
			t = l.movie(r.IntN(l.base))
		} else {
			t = l.series(r.IntN(l.base), 0)
		}
		videos := slices.DeleteFunc(slices.Clone(t.Files), func(f libraryFile) bool { return !f.Catalog })
		// Only its limit tells what the last generated show holds, see extendShows.
		if !t.Known || t.Tie || t.Folder == "" || touched[t.Folder] || (l.Kind == kindMovies && len(videos) > 1) || t.TVDB == 300_000+l.base-1 {
			continue
		}
		touched[t.Folder] = true
		old := videos[r.IntN(len(videos))]
		better := old
		better.Clip = clipOpenChapters
		better.Path = strings.TrimSuffix(old.Path, old.Clip.ext()) + " WEBDL-2160p" + clipOpenChapters.ext()
		if err := l.takeAway(old); err != nil {
			return nil, err
		}
		if err := l.addFiles(t, []libraryFile{better}); err != nil {
			return nil, err
		}
		scopes = append(scopes, filepath.Dir(filepath.Join(l.View, filepath.FromSlash(better.Path))))
	}
	return scopes, nil
}

// takeAway moves a file out of the library until removeAdded brings it back.
func (l *Library) takeAway(f libraryFile) error {
	if err := l.recordAdded(nil); err != nil {
		return err
	}
	path := filepath.FromSlash(f.Path)
	kept := filepath.Join(l.replacedPath(), path)
	if err := os.MkdirAll(filepath.Dir(kept), 0o750); err != nil {
		return err
	}
	if l.replaced == nil {
		l.replaced = make(map[string]bool)
	}
	l.replaced[f.Path] = true
	return os.Rename(filepath.Join(l.Root, path), kept)
}

// addNewSeasons gives count existing shows their next season.
func (l *Library) addNewSeasons(count int) ([]string, error) {
	return l.extendShows(count, "season", func(t libraryTitle, season int) []libraryFile {
		var files []libraryFile
		for e := 1; e <= t.Seasons[season]; e++ {
			files = append(files, l.episodeFiles(t.stubTitle, clipOpenChapters, season+1, e, e, false, false)...)
		}
		return files
	})
}

func (l *Library) addTitles(count int) ([]string, error) {
	var scopes []string
	for len(scopes) < count {
		t := l.movie(l.base)
		l.base++
		// A pass that adds files measures matching, so every addition is a
		// title in its own folder that the providers know.
		if !t.Known || t.Folder == "" || t.Tie {
			continue
		}
		if err := l.addFiles(t, t.Files); err != nil {
			return nil, err
		}
		scopes = append(scopes, filepath.Join(l.View, t.Folder))
	}
	return scopes, nil
}

// extendShows adds files to count shows spread over the library. use keeps
// passes apart: each picks shows the other hasn't changed.
func (l *Library) extendShows(count int, use string, build func(t libraryTitle, lastSeason int) []libraryFile) ([]string, error) {
	touched := make(map[string]bool)
	for _, a := range l.added {
		touched[a.title.Folder] = true
	}
	var scopes []string
	r := titleRand(l.Config.Seed, "extend", use)
	for tries := 0; len(scopes) < count; tries++ {
		if tries > 200*count {
			return nil, fmt.Errorf("the library has too few shows for %d new %ss", count, use)
		}
		t := l.series(r.IntN(l.base), 0)
		// The last generated show may be cut short, which series cannot see
		// without its limit, and its numbering would then have a gap.
		if !t.Known || touched[t.Folder] || t.TVDB == 300_000+l.base-1 {
			continue
		}
		touched[t.Folder] = true
		files := build(t, len(t.Seasons)-1)
		for i := range files {
			files[i].Path = t.Folder + "/" + files[i].Path
		}
		if err := l.addFiles(t, files); err != nil {
			return nil, err
		}
		scopes = append(scopes, filepath.Dir(filepath.Join(l.View, filepath.FromSlash(files[0].Path))))
	}
	return scopes, nil
}

func (l *Library) addFiles(t libraryTitle, files []libraryFile) error {
	if err := l.recordAdded(files); err != nil {
		return err
	}
	if err := l.write(files); err != nil {
		return err
	}
	l.added = append(l.added, addedFiles{title: t, files: files})
	return nil
}

// unchangedScopes returns count folders that no pass has changed.
func (l *Library) unchangedScopes(count int) []string {
	r := titleRand(l.Config.Seed, "unchanged")
	scopes := make([]string, 0, count)
	for len(scopes) < count {
		var t libraryTitle
		if l.Kind == kindMovies {
			t = l.movie(r.IntN(max(l.Config.Movies, 1)))
		} else {
			t = l.series(r.IntN(l.base), 0)
		}
		if t.Folder != "" {
			scopes = append(scopes, filepath.Join(l.View, t.Folder))
		}
	}
	return scopes
}

// writeCatalog writes everything the stub providers know, the titles later
// passes add included.
func (l *Library) writeCatalog(w io.Writer) error {
	enc := json.NewEncoder(w)
	base := l.base
	err := l.eachTitle(func(t libraryTitle) error {
		if !t.Known {
			return nil
		}
		return enc.Encode(t.stubTitle)
	})
	if l.Kind == kindMovies {
		const spare = 1000 // far more than a pass adds
		for i := range spare {
			err = errors.Join(err, enc.Encode(l.movie(base+i).stubTitle))
		}
	}
	return err
}

// warmTitles is the largest library whose media are read before a first scan.
// That many clips take about 5 GB. Reading more would push out what it read
// first, and keep the disk busy for hours.
const warmTitles = 5_000

// warmPageCache looks at every file once, so the first timed run doesn't pay
// for disk reads the next ones find cached. Before a first scan it also reads
// the media. Later scans read only what is new, which writing it has cached.
func (l *Library) warmPageCache(firstScan bool) error {
	media := firstScan && l.Config.Movies+l.Config.Episodes <= warmTitles
	var readers errgroup.Group
	readers.SetLimit(min(16, 2*runtime.NumCPU()))
	err := filepath.WalkDir(l.Root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		readers.Go(func() error {
			if !media {
				_, err := os.Lstat(path)
				return err
			}
			_, err := os.ReadFile(path) //nolint:gosec // Path inside the generated library.
			return err
		})
		return nil
	})
	return errors.Join(err, readers.Wait())
}

var subtitleText = []byte("1\n00:00:01,000 --> 00:00:03,000\nLine 1\n\n")

func movieNFO(t stubTitle) []byte {
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<movie>
  <title>%s</title>
  <year>%d</year>
  <plot>A local description of %s, written by a library manager.</plot>
  <uniqueid type="tmdb" default="true">%d</uniqueid>
  <genre>Drama</genre>
  <tag>Bench</tag>
</movie>
`, t.Title, t.Year, t.Title, t.TMDB)
}

func seriesNFO(t stubTitle) []byte {
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<tvshow>
  <title>%s</title>
  <year>%d</year>
  <plot>A local description of %s, written by a library manager.</plot>
  <uniqueid type="tvdb" default="true">%d</uniqueid>
  <genre>Drama</genre>
</tvshow>
`, t.Title, t.Year, t.Title, t.TVDB)
}

func episodeNFO(season, episode int) []byte {
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<episodedetails>
  <title>Local Episode %d</title>
  <season>%d</season>
  <episode>%d</episode>
  <plot>A local episode description.</plot>
</episodedetails>
`, episode, season, episode)
}

// expectedFile is what a correct scan makes of one path.
type expectedFile struct {
	title    string
	provider string // the ID a match must store, empty for an unknown title
	anyMatch bool   // no single right answer: two titles fit, or only the library names an ID
	season   int
	episode  int
	last     int
}

// expected lists every file a scan must catalog, additions included.
func (l *Library) expected() (map[string]expectedFile, error) {
	files := make(map[string]expectedFile)
	record := func(t libraryTitle, list []libraryFile) {
		id := ""
		switch {
		case !t.Known, t.Tie:
		case t.Kind == kindSeries:
			id = strconv.Itoa(t.TVDB)
		default:
			id = strconv.Itoa(t.TMDB)
		}
		for _, f := range list {
			if f.Catalog && !l.replaced[f.Path] {
				files[filepath.Join(l.View, filepath.FromSlash(f.Path))] = expectedFile{
					title: cmp.Or(t.Folder, f.Path), provider: id, anyMatch: t.Tie || (!t.Known && t.Named), season: f.Season, episode: f.Episode, last: f.Last,
				}
			}
		}
	}
	base := l.base
	err := l.eachTitle(func(t libraryTitle) error {
		record(t, t.Files)
		return nil
	})
	l.base = base
	for _, a := range l.added {
		record(a.title, a.files)
	}
	return files, err
}
