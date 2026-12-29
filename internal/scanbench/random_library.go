package scanbench

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// randomLibrary is an untidy library for the parity check: odd names, split
// films, versions, loose files, symbolic links, and changes between passes.
// The seed decides everything, so two builds of Silo meet the same files.
type randomLibrary struct {
	dir     string // holds one root per kind
	r       *rand.Rand
	clips   *clipSet
	known   []stubTitle // what the providers know
	unknown []stubTitle // titles they learn later
	nextID  int
	touched map[string]map[string]bool // root, then changed path
	outside int
	films   bool     // some shows' folders in the mixed library also hold a film
	shows   []string // those folders, when films is set
	log     []string // what the current round changed
}

var randomKinds = []string{kindMovies, kindSeries, kindMixed}

func newRandomLibrary(cfg RandomRunConfig, clips *clipSet) (*randomLibrary, error) {
	l := &randomLibrary{dir: cfg.Dir, r: titleRand(cfg.Seed, "random library"), clips: clips, nextID: 700_000, films: cfg.FilmsInShows}
	if err := os.MkdirAll(l.path("outside"), 0o750); err != nil {
		return nil, err
	}
	l.nextRound() // Generating marks paths too.
	for _, kind := range randomKinds {
		if err := os.MkdirAll(l.path(kind), 0o750); err != nil {
			return nil, err
		}
		for made := 0; made < cfg.Files/len(randomKinds); {
			n, err := l.addRandomTitle(kind)
			if err != nil {
				return nil, err
			}
			made += n
		}
	}
	return l, nil
}

func (l *randomLibrary) path(parts ...string) string {
	return filepath.Join(append([]string{l.dir}, parts...)...)
}

func (l *randomLibrary) chance(p float64) bool { return l.r.Float64() < p }

func pickOne[T any](r *rand.Rand, from []T) T { return from[r.IntN(len(from))] }

// oddTitles are real shapes that parsers trip over: numbers, years, release
// words, accents, other scripts, punctuation and very short or long names.
var oddTitles = []string{
	"1917", "2012", "300", "9", "Se7en", "2001 A Space Voyage", "Blade Runner 2049", "The 39 Steps", "Apollo 13", "12 Angry Birds",
	"Amélie du Nord", "Señorita Æther", "Łódź Nights", "Über den Wolken", "Crème Brûlée", "千と千尋の旅", "기생충 이야기", "Ночной экспресс",
	"مدينة الضوء", "אור בעיר", "Tom & Jerry's Day Out", "What's Up, Doc", "Who Framed the Rabbit?", "M*A*S*K", "Mission - Improbable",
	"Face-Off", "Dr. Strange Glove", "S.W.A.T. Team", "Mr. & Mrs. Smythe", "(500) Days of Winter", "[REC] Again", "It", "Up", "X",
	"The Season of the Witch", "Part of Your World", "Extended Family", "The Final Cut of Meat", "Proof of Life", "Uncut Gemstones",
	"Hello World HDR", "The Web", "Dolby and Friends", "A Very Long Title That Goes On and On Without Any Sign of Ever Reaching the End of the Story It Tells",
	"Episode One", "The 100", "24", "24 Hour Party", "Room 104", "11.22.63", "Law & Disorder", "Star Trip Deep Space", "One Punch Woman", "Dragon Bowl",
}

func (l *randomLibrary) newTitle(kind string) (stubTitle, bool) {
	t := stubTitle{Kind: kind, Year: 1960 + l.r.IntN(66), TMDB: l.nextID, Weight: l.r.Float64() * 0.3,
		Foreign: l.chance(0.15), Tie: kind == kindMovie && l.chance(0.05)}
	l.nextID++
	t.Title = syntheticTitleName(kind, l.r.IntN(5000))
	if l.chance(0.5) {
		t.Title = pickOne(l.r, oddTitles)
	}
	if kind == kindSeries {
		t.TVDB = t.TMDB + 100_000
		for range 1 + l.r.IntN(4) {
			t.Seasons = append(t.Seasons, 3+l.r.IntN(8))
		}
	}
	if l.chance(0.12) {
		l.unknown = append(l.unknown, t)
		return t, false
	}
	l.known = append(l.known, t)
	return t, true
}

// mark records a changed path, so a folder scan can cover it.
func (l *randomLibrary) mark(kind, path string) {
	root := l.path(kind)
	if l.touched[root] == nil {
		l.touched[root] = make(map[string]bool)
	}
	l.touched[root][path] = true
}

func (l *randomLibrary) nextRound() { l.touched, l.log = make(map[string]map[string]bool), nil }

func (l *randomLibrary) mtime() time.Time {
	return time.Date(2020, time.January, 1, 0, 0, l.r.IntN(5*365*86400), 0, time.UTC)
}

func (l *randomLibrary) writeVideo(kind, path string) error {
	clip := l.clips.pick(l.r, false)
	if l.chance(0.6) {
		clip = clipPlain // Keeps the number of FFprobe runs down.
	}
	path += clip.ext()
	return l.writeWith(kind, path, func() error { return l.clips.write(clip, path, l.r.Uint64()) })
}

func (l *randomLibrary) writeText(kind, path, text string) error {
	return l.writeWith(kind, path, func() error { return os.WriteFile(path, []byte(text), 0o600) })
}

func (l *randomLibrary) writeWith(kind, path string, write func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil
	}
	if err := write(); err != nil {
		return err
	}
	at := l.mtime()
	l.mark(kind, path)
	return os.Chtimes(path, at, at)
}

func (l *randomLibrary) addRandomTitle(kind string) (int, error) {
	if kind == kindSeries || (kind == kindMixed && l.chance(0.5)) {
		return l.addRandomShow(kind)
	}
	return l.addRandomMovie(kind)
}

func (l *randomLibrary) folderName(t stubTitle, known bool) string {
	id, tag := t.TMDB, providerTMDB
	if t.Kind == kindSeries {
		id, tag = t.TVDB, providerTVDB
	}
	title := fileName(t.Title)
	switch v := l.r.Float64(); {
	case v < 0.5:
		return fmt.Sprintf("%s (%d)", title, t.Year)
	case v < 0.65 && known:
		return fmt.Sprintf("%s (%d) {%s-%d}", title, t.Year, tag, id)
	case v < 0.72 && known:
		return fmt.Sprintf("%s (%d) [%sid=%d]", title, t.Year, tag, id)
	case v < 0.82:
		return title
	case v < 0.92:
		return fmt.Sprintf("%s.%d.1080p.WEB-DL.DDP5.1.H.264-GRP", strings.ReplaceAll(title, " ", "."), t.Year)
	default:
		return fmt.Sprintf("%s (%d)", strings.ToUpper(title), t.Year+l.r.IntN(2))
	}
}

func fileName(title string) string { return strings.NewReplacer("/", "-", "\x00", "").Replace(title) }

func (l *randomLibrary) addRandomMovie(kind string) (int, error) {
	t, known := l.newTitle(kindMovie)
	folder := l.folderName(t, known)
	base := folder
	if l.chance(0.3) {
		base = fmt.Sprintf("%s (%d)", fileName(t.Title), t.Year)
	}
	dir := l.path(kind, folder)
	switch v := l.r.Float64(); {
	case v < 0.08:
		dir = l.path(kind) // a loose file
	case v < 0.16:
		dir = l.path(kind, "Collection of "+titleNouns[l.r.IntN(len(titleNouns))], folder)
	}
	suffixes := []string{""}
	switch v := l.r.Float64(); {
	case v < 0.12:
		suffixes = []string{" - 1080p", " - 2160p HDR"}
	case v < 0.17:
		suffixes = []string{" - cd1", " - cd2"}
	case v < 0.21:
		suffixes = []string{" part1", " part2", " part3"}
	case v < 0.26:
		suffixes = []string{"", " {edition-Extended}"}
	case v < 0.29:
		suffixes = []string{" [Bluray-1080p]", ".Directors.Cut.720p"}
	}
	for _, suffix := range suffixes {
		if err := l.writeVideo(kind, filepath.Join(dir, base+suffix)); err != nil {
			return 0, err
		}
	}
	if dir == l.path(kind) {
		return len(suffixes), nil
	}
	return len(suffixes), l.decorate(kind, dir, base, t)
}

// decorate adds sidecars, extras and files a scan must pass over.
func (l *randomLibrary) decorate(kind, dir, base string, t stubTitle) error {
	var errs []error
	text := func(p float64, name, content string) {
		if l.chance(p) {
			errs = append(errs, l.writeText(kind, filepath.Join(dir, name), content))
		}
	}
	video := func(p float64, name string) {
		if l.chance(p) {
			errs = append(errs, l.writeVideo(kind, filepath.Join(dir, name)))
		}
	}
	nfo, name := string(movieNFO(t)), base+".nfo"
	if t.Kind == kindSeries {
		nfo, name = string(seriesNFO(t)), "tvshow.nfo"
	} else if l.chance(0.3) {
		name = "movie.nfo"
	}
	text(0.2, name, nfo)
	text(0.03, name, "not xml at all")
	text(0.25, "poster.jpg", string(l.clips.image("poster", l.r.Uint64())))
	text(0.2, "fanart.jpg", string(l.clips.image("fanart", l.r.Uint64())))
	text(0.03, "logo.png", "a broken image")
	text(0.2, base+".en.srt", string(subtitleText))
	text(0.08, "Subs/"+base+".fr.forced.srt", string(subtitleText))
	text(0.05, "theme.mp3", "theme")
	text(0.04, ".ignore", "*.skip.mkv\nPrivate/\n")
	text(0.03, "@eaDir/thumb.mkv", "nas thumbnail")
	text(0.03, "._"+base+".mkv", "resource fork")
	video(0.03, base+".skip")
	video(0.03, "Private/Home Video")
	video(0.2, base+"-trailer")
	video(0.15, "Featurettes/Making Of")
	video(0.04, "Trailers/Teaser")
	video(0.03, "Sample/sample")
	if l.chance(0.02) {
		errs = append(errs, l.writeVideo(kind, filepath.Join(dir, "Hidden", "clip")), l.writeText(kind, filepath.Join(dir, "Hidden", ".nomedia"), ""))
	}
	return errors.Join(errs...)
}

func (l *randomLibrary) addRandomShow(kind string) (int, error) {
	t, known := l.newTitle(kindSeries)
	folder := l.folderName(t, known)
	dir := l.path(kind, folder)
	style := l.r.IntN(7)
	flat := l.chance(0.15)
	made := 0
	seasons := t.Seasons[:1+l.r.IntN(len(t.Seasons))]
	for i, listed := range seasons {
		season := i + 1
		for e := 1; e <= min(listed, 2+l.r.IntN(5)); e++ {
			if l.chance(0.05) {
				continue // a gap
			}
			name, last := l.episodeName(t, style, season, e)
			seasonDir := fmt.Sprintf("Season %02d", season)
			if style == 3 {
				seasonDir = fmt.Sprintf("S%02d", season)
			}
			if flat {
				seasonDir = ""
			}
			path := filepath.Join(dir, seasonDir, name)
			if err := l.writeVideo(kind, path); err != nil {
				return made, err
			}
			made++
			if l.chance(0.08) {
				if err := l.writeText(kind, path+".nfo", string(episodeNFO(season, e))); err != nil {
					return made, err
				}
			}
			if l.chance(0.08) {
				if err := l.writeText(kind, path+".en.srt", string(subtitleText)); err != nil {
					return made, err
				}
			}
			e = last
		}
	}
	if l.chance(0.2) {
		if err := l.writeVideo(kind, filepath.Join(dir, "Specials", fileName(t.Title)+" - S00E01 - Special")); err != nil {
			return made, err
		}
		made++
	}
	if l.films && kind == kindMixed {
		l.shows = append(l.shows, dir)
		if l.chance(0.5) {
			if err := l.addFilmToShow(dir); err != nil {
				return made, err
			}
			made++
		}
	}
	return made, l.decorate(kind, dir, folder, t)
}

// addFilmToShow puts a film into a show's folder in the mixed library, loose
// or in a folder of its own.
func (l *randomLibrary) addFilmToShow(dir string) error {
	film, _ := l.newTitle(kindMovie)
	path := filepath.Join(dir, fmt.Sprintf("%s (%d)", fileName(film.Title), film.Year))
	if l.chance(0.5) {
		path = filepath.Join(path, filepath.Base(path))
	}
	return l.writeVideo(kindMixed, path)
}

func (l *randomLibrary) episodeName(t stubTitle, style, season, episode int) (name string, last int) {
	title := fileName(t.Title)
	if l.chance(0.05) {
		return fmt.Sprintf("%s - S%02dE%02d-E%02d", title, season, episode, episode+1), episode + 1
	}
	switch style {
	case 1:
		name = fmt.Sprintf("%s.S%02dE%02d.1080p.WEB.h264-GRP", strings.ReplaceAll(title, " ", "."), season, episode)
	case 2:
		name = fmt.Sprintf("%s %dx%02d", title, season, episode)
	case 3:
		name = fmt.Sprintf("%02d - Chapter", episode)
	case 4:
		name = fmt.Sprintf("%s - %03d", title, (season-1)*12+episode)
	case 5:
		name = fmt.Sprintf("%s - %s", title, time.Date(t.Year+season-1, time.January, 5+7*(episode-1), 0, 0, 0, 0, time.UTC).Format(time.DateOnly))
	case 6:
		name = fmt.Sprintf("Season %d Episode %d", season, episode)
	default:
		name = fmt.Sprintf("%s (%d) - S%02dE%02d - Title", title, t.Year, season, episode)
	}
	if l.chance(0.04) {
		name += " [2160p]"
	}
	return name, episode
}

// videos lists a kind's video files, in a fixed order.
func (l *randomLibrary) videos(kind string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(l.path(kind), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && slices.Contains([]string{".mkv", ".mp4", ".avi", ".ts"}, filepath.Ext(path)) {
			out = append(out, path)
		}
		return err
	})
	return out, err
}

type randomChange struct {
	name  string
	apply func(l *randomLibrary, kind, video string) error
}

var randomChanges = []randomChange{
	{"add a title", func(l *randomLibrary, kind, _ string) error { _, err := l.addRandomTitle(kind); return err }},
	{"delete a file", func(l *randomLibrary, kind, video string) error {
		l.mark(kind, video)
		return os.Remove(video)
	}},
	{"delete a folder", func(l *randomLibrary, kind, video string) error {
		dir := filepath.Dir(video)
		if dir == l.path(kind) {
			return nil
		}
		l.mark(kind, dir)
		return os.RemoveAll(dir)
	}},
	{"rename a file", func(l *randomLibrary, kind, video string) error {
		ext := filepath.Ext(video)
		return l.rename(kind, video, strings.TrimSuffix(video, ext)+pickOne(l.r, []string{" [720p]", ".PROPER", " - 1080p", " copy"})+ext)
	}},
	{"turn a file into another title", (*randomLibrary).retitle},
	{"swap two files", func(l *randomLibrary, kind, video string) error {
		videos, err := l.videos(kind)
		if err != nil {
			return err
		}
		other := pickOne(l.r, videos)
		if other == video || filepath.Ext(other) != filepath.Ext(video) {
			return nil
		}
		l.mark(kind, video)
		l.mark(kind, other)
		aside := l.path("outside", "swap")
		return errors.Join(os.Rename(video, aside), os.Rename(other, video), os.Rename(aside, other))
	}},
	{"rename a folder", func(l *randomLibrary, kind, video string) error {
		dir := l.titleDir(kind, video)
		if dir == "" {
			return nil
		}
		return l.rename(kind, dir, dir+pickOne(l.r, []string{" [x265]", " - Remux", "."}))
	}},
	{"move a file to another folder", func(l *randomLibrary, kind, video string) error {
		return l.rename(kind, video, l.path(kind, "Moved "+pickOne(l.r, titlePlaces), filepath.Base(video)))
	}},
	{"move a title to another library", func(l *randomLibrary, kind, video string) error {
		dir := l.titleDir(kind, video)
		if dir == "" || kind == kindMixed {
			return nil
		}
		target := l.path(kindMixed, filepath.Base(dir))
		l.mark(kindMixed, target)
		return l.rename(kind, dir, target)
	}},
	{"replace a file", func(l *randomLibrary, kind, video string) error {
		return l.writeVideo(kind, strings.TrimSuffix(video, filepath.Ext(video)))
	}},
	{"touch a file", func(l *randomLibrary, kind, video string) error {
		at := l.mtime()
		l.mark(kind, video)
		return os.Chtimes(video, at, at)
	}},
	{"add a version", func(l *randomLibrary, kind, video string) error {
		return l.writeVideo(kind, strings.TrimSuffix(video, filepath.Ext(video))+pickOne(l.r, []string{" - 2160p", " - 480p", " {edition-Unrated}"}))
	}},
	{"copy a file", func(l *randomLibrary, kind, video string) error {
		data, err := os.ReadFile(video) //nolint:gosec // File of the generated library.
		if err != nil {
			return err
		}
		copied := l.path(kind, "Copies", filepath.Base(video))
		return l.writeWith(kind, copied, func() error { return os.WriteFile(copied, data, 0o600) })
	}},
	{"add an extra", func(l *randomLibrary, kind, video string) error {
		return l.writeVideo(kind, strings.TrimSuffix(video, filepath.Ext(video))+pickOne(l.r, []string{"-trailer", "-featurette", "-deleted"}))
	}},
	{"add or change subtitles", func(l *randomLibrary, kind, video string) error {
		return l.writeText(kind, strings.TrimSuffix(video, filepath.Ext(video))+pickOne(l.r, []string{".en.srt", ".de.srt", ".en.sdh.srt"}), fmt.Sprint(string(subtitleText), l.r.Uint32()))
	}},
	{"add or change an NFO", func(l *randomLibrary, kind, video string) error {
		t := stubTitle{Title: "Local Name " + pickOne(l.r, titleNouns), Year: 1990 + l.r.IntN(30), TMDB: pickOne(l.r, l.known).TMDB}
		return l.writeText(kind, strings.TrimSuffix(video, filepath.Ext(video))+".nfo", string(movieNFO(t)))
	}},
	{"add or change artwork", func(l *randomLibrary, kind, video string) error {
		return l.writeText(kind, filepath.Join(filepath.Dir(video), pickOne(l.r, []string{"poster.jpg", "fanart.jpg", "folder.jpg"})),
			string(l.clips.image("poster", l.r.Uint64())))
	}},
	{"remove sidecars", func(l *randomLibrary, kind, video string) error {
		entries, err := os.ReadDir(filepath.Dir(video))
		for _, entry := range entries {
			if ext := filepath.Ext(entry.Name()); ext == ".nfo" || ext == ".jpg" || ext == ".srt" {
				l.mark(kind, video)
				err = errors.Join(err, os.Remove(filepath.Join(filepath.Dir(video), entry.Name())))
			}
		}
		return err
	}},
	{"ignore a folder", func(l *randomLibrary, kind, video string) error {
		if filepath.Dir(video) == l.path(kind) {
			return nil
		}
		return l.writeText(kind, filepath.Join(filepath.Dir(video), ".nomedia"), "")
	}},
	{"stop ignoring", func(l *randomLibrary, kind, _ string) error {
		return filepath.WalkDir(l.path(kind), func(path string, d fs.DirEntry, err error) error {
			if err != nil || (d.Name() != ".nomedia" && d.Name() != ".ignore") {
				return err
			}
			l.mark(kind, filepath.Dir(path))
			return os.Remove(path)
		})
	}},
	{"replace a file by a link", func(l *randomLibrary, kind, video string) error {
		l.outside++
		target := l.path("outside", fmt.Sprintf("%d%s", l.outside, filepath.Ext(video)))
		if err := os.Rename(video, target); err != nil {
			return err
		}
		l.mark(kind, video)
		return os.Symlink(target, video)
	}},
	{"link a folder twice", func(l *randomLibrary, kind, video string) error {
		dir := l.titleDir(kind, video)
		link := l.path(kind, "Linked "+pickOne(l.r, titlePlaces))
		if _, err := os.Lstat(link); err == nil || dir == "" {
			return nil
		}
		l.mark(kind, link)
		return os.Symlink(dir, link)
	}},
	{"damage a file", func(l *randomLibrary, kind, video string) error {
		return l.writeWith(kind, video, func() error { return os.WriteFile(video, fmt.Append(nil, "damaged", l.r.Uint64()), 0o600) })
	}},
}

// retitle makes a file another film's while its folder and everything else in
// it stay. It prefers a folder with extras, which then change owner.
func (l *randomLibrary) retitle(kind, video string) error {
	videos, err := l.videos(kind)
	if err != nil {
		return err
	}
	var owners []string
	for _, path := range videos {
		stem := strings.TrimSuffix(path, filepath.Ext(path))
		folder := filepath.Dir(path)
		for _, other := range videos {
			named := strings.TrimSuffix(other, filepath.Ext(other))+"-trailer" == stem
			inFolder := filepath.Base(folder) == "Featurettes" && filepath.Dir(other) == filepath.Dir(folder)
			if named || inFolder {
				owners = append(owners, other)
			}
		}
	}
	if len(owners) > 0 {
		video = pickOne(l.r, owners)
	}
	if video == "" {
		return nil
	}
	t, _ := l.newTitle(kindMovie)
	target := filepath.Join(filepath.Dir(video), fmt.Sprintf("%s (%d)", fileName(t.Title), t.Year))
	if l.chance(0.5) {
		l.log = append(l.log, "another title: "+filepath.Base(video)+" is now called "+t.Title)
		return l.rename(kind, video, target+filepath.Ext(video))
	}
	l.log = append(l.log, "another title: "+filepath.Base(video)+" gave way to "+t.Title)
	l.mark(kind, video)
	return errors.Join(os.Remove(video), l.writeVideo(kind, target))
}

// learn makes the providers know a title they had no answer for.
func (l *randomLibrary) learn() {
	if len(l.unknown) > 0 {
		at := l.r.IntN(len(l.unknown))
		l.log = append(l.log, "the providers learn: "+l.unknown[at].Title)
		l.known = append(l.known, l.unknown[at])
		l.unknown = slices.Delete(l.unknown, at, at+1)
	}
}

// titleDir is the folder directly under the root that holds video.
func (l *randomLibrary) titleDir(kind, video string) string {
	rel, err := filepath.Rel(l.path(kind), video)
	if err != nil {
		return ""
	}
	first, rest, _ := strings.Cut(rel, string(filepath.Separator))
	if rest == "" {
		return ""
	}
	return l.path(kind, first)
}

func (l *randomLibrary) rename(kind, from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
		return err
	}
	l.mark(kind, from)
	if strings.HasPrefix(to, l.path(kind)+string(filepath.Separator)) {
		l.mark(kind, to)
	}
	return os.Rename(from, to)
}

// change applies count random changes, and two that need the right folder or
// title to matter, so they would be rare among the others.
func (l *randomLibrary) change(count int) error {
	for range l.r.IntN(3) {
		l.learn()
	}
	if l.chance(0.7) {
		if err := l.retitle(kindMovies, ""); err != nil {
			return err
		}
	}
	for range count {
		kind := pickOne(l.r, randomKinds)
		videos, err := l.videos(kind)
		if err != nil {
			return err
		}
		change := pickOne(l.r, randomChanges)
		if len(videos) == 0 {
			change = randomChanges[0]
			videos = []string{""}
		}
		video := pickOne(l.r, videos)
		if err := change.apply(l, kind, video); err != nil {
			return fmt.Errorf("%s (%s): %w", change.name, video, err)
		}
		rel, _ := filepath.Rel(l.dir, video)
		l.log = append(l.log, change.name+": "+rel)
	}
	if len(l.shows) == 0 {
		return nil
	}
	// The show has been scanned by now, and usually matched.
	show := pickOne(l.r, l.shows)
	if _, err := os.Stat(show); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	l.log = append(l.log, "add a film to a show: "+filepath.Base(show))
	return l.addFilmToShow(show)
}

// scopes returns the folders whose scans cover this round's changes in one
// library, none inside another. A change directly in the root needs a full
// scan, reported as an empty scope.
func (l *randomLibrary) scopes(kind string) []string {
	root := l.path(kind)
	var out []string
	for path := range l.touched[root] {
		dir := filepath.Dir(path)
		for dir != root {
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				break
			}
			dir = filepath.Dir(dir)
		}
		if dir == root {
			return []string{""}
		}
		out = append(out, dir)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return slices.DeleteFunc(out, func(dir string) bool {
		return slices.ContainsFunc(out, func(other string) bool {
			return other != dir && strings.HasPrefix(dir, other+string(filepath.Separator))
		})
	})
}

func (l *randomLibrary) writeCatalog(path string) error {
	f, err := os.Create(path) //nolint:gosec // Path generated by the harness.
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, t := range l.known {
		err = errors.Join(err, enc.Encode(t))
	}
	return errors.Join(err, f.Close())
}
