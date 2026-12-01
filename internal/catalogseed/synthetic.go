package catalogseed

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

// SyntheticSpec sizes a generated catalog. The generator writes a seed bundle
// that the normal catalog import loads, so a test deployment can hold a
// library of any size without media files or metadata providers. The files
// it describes do not exist; playback and scans of the synthetic libraries
// are out of scope.
type SyntheticSpec struct {
	Movies   int
	Series   int
	Episodes int // total across all series; at least one per series
	// People is the size of the cast and crew pool. Zero sizes it from the
	// item count.
	People int
	// Root holds the two library folders, Root/movies and Root/tv. It must
	// exist on the importing server, or the import reports it unmatched.
	Root string
	Seed uint64
	// Now anchors every generated date. Zero means the current time.
	Now time.Time
}

// SyntheticTiers are the standard sizes. They grow by an order of magnitude
// from small to large; xlarge is the largest library Silo plans for.
var SyntheticTiers = map[string]SyntheticSpec{
	"small":  {Movies: 100, Series: 100, Episodes: 1_000},
	"medium": {Movies: 1_000, Series: 1_000, Episodes: 10_000},
	"large":  {Movies: 10_000, Series: 10_000, Episodes: 100_000},
	"xlarge": {Movies: 200_000, Series: 20_000, Episodes: 1_000_000},
}

// SyntheticTierNames lists SyntheticTiers from smallest to largest.
var SyntheticTierNames = []string{"small", "medium", "large", "xlarge"}

// Synthetic provider IDs start here, far above any real TMDB or TVDB ID, so
// generated content IDs never collide with a real title already in the
// target library.
const syntheticIDBase = 900_000_000

const (
	syntheticMoviesFolderID = 1
	syntheticSeriesFolderID = 2
)

// WriteSyntheticBundle writes a gzipped seed bundle for spec to w. The same
// spec and seed always produce the same catalog.
func WriteSyntheticBundle(w io.Writer, spec SyntheticSpec) (*ExportSummary, error) {
	g, err := newSyntheticGenerator(spec)
	if err != nil {
		return nil, err
	}
	zw := gzip.NewWriter(w)
	bw := bufio.NewWriterSize(zw, 1<<20)
	summary, err := g.write(bw)
	if err == nil {
		err = bw.Flush()
	}
	if closeErr := zw.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	return summary, nil
}

type syntheticGenerator struct {
	spec       SyntheticSpec
	now        time.Time
	moviesRoot string
	seriesRoot string
	// episodeCounts holds each series' episode total, which must sum to
	// spec.Episodes, so it is the one thing drawn up front.
	episodeCounts []int
	people        *syntheticPeople
}

func newSyntheticGenerator(spec SyntheticSpec) (*syntheticGenerator, error) {
	switch {
	case spec.Movies < 0 || spec.Series < 0 || spec.Episodes < 0 || spec.People < 0:
		return nil, errors.New("synthetic catalog sizes must not be negative")
	case spec.Series == 0 && spec.Episodes > 0:
		return nil, errors.New("synthetic episodes need at least one series")
	case spec.Episodes < spec.Series:
		return nil, fmt.Errorf("synthetic catalog needs at least one episode per series (%d series, %d episodes)", spec.Series, spec.Episodes)
	case spec.Movies+spec.Series >= syntheticIDBase || spec.People > syntheticNameSpace:
		return nil, errors.New("synthetic catalog is too large")
	}
	root := path.Clean("/" + strings.Trim(spec.Root, "/"))
	if spec.Root == "" || root == "/" {
		return nil, errors.New("synthetic catalog needs a library root")
	}
	now := spec.Now
	if now.IsZero() {
		now = time.Now()
	}
	people := spec.People
	if people == 0 {
		people = min(syntheticNameSpace, max(50, 2*(spec.Movies+spec.Series)))
	}
	return &syntheticGenerator{
		spec:          spec,
		now:           now.UTC().Truncate(time.Second),
		moviesRoot:    root + "/movies",
		seriesRoot:    root + "/tv",
		episodeCounts: syntheticEpisodeCounts(spec),
		people:        &syntheticPeople{seed: spec.Seed, size: people},
	}, nil
}

func (g *syntheticGenerator) write(bw *bufio.Writer) (*ExportSummary, error) {
	summary := &ExportSummary{FormatVersion: CurrentBundleVersion}
	manifest := Manifest{FormatVersion: CurrentBundleVersion, ExportedAt: g.now, TMDBRatingSources: true}
	if _, err := bw.WriteString(`{"manifest":`); err != nil {
		return nil, fmt.Errorf("writing synthetic manifest: %w", err)
	}
	if err := writeJSONValue(bw, manifest); err != nil {
		return nil, err
	}

	sections := []struct {
		name  string
		count *int
		write func(*jsonArrayWriter, *int) error
	}{
		{"libraries", &summary.LibrariesExported, g.writeLibraries},
		{"items", &summary.ItemsExported, g.writeItems},
		{"people", &summary.PeopleExported, g.writePeople},
		{"seasons", &summary.SeasonsExported, g.writeSeasons},
		{"episodes", &summary.EpisodesExported, g.writeEpisodes},
		{"files", &summary.FilesExported, g.writeFiles},
		{"library_links", &summary.LibraryLinksExported, g.writeLibraryLinks},
	}
	for _, section := range sections {
		if err := writeArrayField(bw, section.name, func(arr *jsonArrayWriter) error {
			return section.write(arr, section.count)
		}); err != nil {
			return nil, err
		}
	}
	if _, err := bw.WriteString("}\n"); err != nil {
		return nil, fmt.Errorf("closing synthetic bundle: %w", err)
	}
	return summary, nil
}

// emit writes one record and counts it.
func emit(arr *jsonArrayWriter, count *int, record any) error {
	if err := arr.Write(record); err != nil {
		return err
	}
	*count++
	return nil
}

func (g *syntheticGenerator) writeLibraries(arr *jsonArrayWriter, count *int) error {
	scanned := g.now
	for _, lib := range []LibraryRecord{
		{ExportedID: syntheticMoviesFolderID, Paths: []string{g.moviesRoot}, Type: "movies", Name: "Synthetic Movies", Enabled: true, LastScannedAt: &scanned},
		{ExportedID: syntheticSeriesFolderID, Paths: []string{g.seriesRoot}, Type: "series", Name: "Synthetic TV", Enabled: true, LastScannedAt: &scanned},
	} {
		if (lib.Type == "movies" && g.spec.Movies == 0) || (lib.Type == "series" && g.spec.Series == 0) {
			continue
		}
		if err := emit(arr, count, lib); err != nil {
			return err
		}
	}
	return nil
}

func (g *syntheticGenerator) writeItems(arr *jsonArrayWriter, count *int) error {
	for i := range g.spec.Movies {
		if err := emit(arr, count, g.movie(i).item); err != nil {
			return err
		}
	}
	for i := range g.spec.Series {
		if err := emit(arr, count, g.series(i).item); err != nil {
			return err
		}
	}
	return nil
}

func (g *syntheticGenerator) writePeople(arr *jsonArrayWriter, count *int) error {
	for i := range g.spec.Movies {
		m := g.movie(i)
		for _, credit := range g.people.credits(m.rng, m.item.ContentID, movieCrew) {
			if err := emit(arr, count, credit); err != nil {
				return err
			}
		}
	}
	for i := range g.spec.Series {
		s := g.series(i)
		for _, credit := range g.people.credits(s.rng, s.item.ContentID, seriesCrew) {
			if err := emit(arr, count, credit); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *syntheticGenerator) writeSeasons(arr *jsonArrayWriter, count *int) error {
	for i := range g.spec.Series {
		s := g.series(i)
		for _, season := range s.seasons {
			if err := emit(arr, count, season.record); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *syntheticGenerator) writeEpisodes(arr *jsonArrayWriter, count *int) error {
	return g.eachEpisode(func(_ *syntheticSeries, _ *syntheticSeason, episode EpisodeRecord, _ *rand.Rand) error {
		return emit(arr, count, episode)
	})
}

func (g *syntheticGenerator) writeFiles(arr *jsonArrayWriter, count *int) error {
	for i := range g.spec.Movies {
		m := g.movie(i)
		for _, file := range g.movieFiles(m) {
			if err := emit(arr, count, file); err != nil {
				return err
			}
		}
	}
	return g.eachEpisode(func(s *syntheticSeries, season *syntheticSeason, episode EpisodeRecord, rng *rand.Rand) error {
		return emit(arr, count, g.episodeFile(s, season, episode, rng))
	})
}

func (g *syntheticGenerator) writeLibraryLinks(arr *jsonArrayWriter, count *int) error {
	for i := range g.spec.Movies {
		m := g.movie(i)
		if err := emit(arr, count, LibraryLinkRecord{ContentID: m.item.ContentID, MediaFolderID: syntheticMoviesFolderID, FirstSeenAt: m.item.CreatedAt}); err != nil {
			return err
		}
	}
	for i := range g.spec.Series {
		s := g.series(i)
		if err := emit(arr, count, LibraryLinkRecord{ContentID: s.item.ContentID, MediaFolderID: syntheticSeriesFolderID, FirstSeenAt: s.item.CreatedAt}); err != nil {
			return err
		}
	}
	return nil
}

// Every record is rebuilt from its own random stream wherever a section needs
// it, so no section holds the catalog in memory. Stream ids keep the streams
// of different kinds apart.
const (
	streamMovie uint64 = iota + 1
	streamSeries
	streamEpisodeCounts
	streamEpisode
	streamPeoplePicks
)

// syntheticRand is the random stream of one record. Test data must repeat for
// a seed, which crypto/rand cannot do.
func syntheticRand(seed, stream uint64, index int) *rand.Rand {
	return rand.New(rand.NewPCG(seed^stream<<56, uint64(index))) //nolint:gosec // G404, G115: a repeatable stream; index is a non-negative record number
}

type syntheticMovie struct {
	item ItemRecord
	rng  *rand.Rand
}

func (g *syntheticGenerator) movie(i int) syntheticMovie {
	rng := syntheticRand(g.spec.Seed, streamMovie, i)
	tmdb := strconv.Itoa(syntheticIDBase + i)
	id, _ := contentid.ForMovie(contentid.ProviderIDs{Tmdb: tmdb})
	year := syntheticYear(rng, g.now)
	release := syntheticDate(rng, year)
	added := syntheticAdded(rng, g.now, release)
	title := syntheticTitle(rng)
	item := g.baseItem(rng, id, "movie", title, year, added)
	item.TmdbID = tmdb
	item.ImdbID = fmt.Sprintf("tt%d", syntheticIDBase+i)
	item.Runtime = 80 + rng.IntN(100)
	item.ContentRating = pick(rng, movieRatings)
	item.ReleaseDate = ptr(release.Format(time.DateOnly))
	item.Studios = pickN(rng, studios, 1+rng.IntN(3))
	return syntheticMovie{item: item, rng: rng}
}

type syntheticSeason struct {
	record   SeasonRecord
	episodes int
	firstAir time.Time
}

type syntheticSeries struct {
	item    ItemRecord
	seasons []syntheticSeason
	rng     *rand.Rand
}

func (g *syntheticGenerator) series(i int) *syntheticSeries {
	rng := syntheticRand(g.spec.Seed, streamSeries, i)
	tvdb := strconv.Itoa(syntheticIDBase + i)
	id, _ := contentid.ForSeries(contentid.ProviderIDs{Tvdb: tvdb})
	title := syntheticTitle(rng)
	runtime := pick(rng, []int{22, 25, 30, 42, 45, 50, 55, 60})
	s := &syntheticSeries{rng: rng}

	// Split the series' episodes into seasons of a length typical of its
	// format. A long-running series gets a few specials as season 0.
	remaining := g.episodeCounts[i]
	// At most 40 seasons, so the longest series still premieres in living memory.
	seasonLength := max(pick(rng, []int{6, 8, 10, 10, 12, 13, 13, 16, 20, 22, 24}), (remaining+39)/40)
	specials := 0
	if remaining >= 20 && rng.IntN(100) < 15 {
		specials = 1 + rng.IntN(3)
		remaining -= specials
	}
	var lengths []int
	for remaining > 0 {
		n := min(remaining, seasonLength)
		lengths = append(lengths, n)
		remaining -= n
	}

	// Seasons air a year or more apart, counted back from the latest one.
	// Its last episode airs more than 45 days ago: a newer episode without a
	// still counts as incomplete and is refreshed when opened.
	starts := make([]time.Time, len(lengths))
	latest := g.now.AddDate(0, 0, -7*seasonLength-46-rng.IntN(int(math.Abs(rng.NormFloat64())*3*365)+1))
	for k := len(lengths) - 1; k >= 0; k-- {
		starts[k] = latest
		latest = latest.AddDate(-1, -rng.IntN(6), -rng.IntN(28))
	}
	premiere := starts[0]
	if specials > 0 {
		s.seasons = append(s.seasons, syntheticSeason{episodes: specials, firstAir: premiere})
	}
	for k, n := range lengths {
		s.seasons = append(s.seasons, syntheticSeason{episodes: n, firstAir: starts[k]})
	}

	added := syntheticAdded(rng, g.now, premiere)
	item := g.baseItem(rng, id, "series", title, premiere.Year(), added)
	item.TvdbID = tvdb
	item.TmdbID = tvdb
	item.ContentRating = pick(rng, seriesRatings)
	item.Networks = []string{pick(rng, networks)}
	item.Studios = pickN(rng, studios, 1+rng.IntN(2))
	item.FirstAirDate = ptr(premiere.Format(time.DateOnly))
	item.LastAirDate = ptr(starts[len(starts)-1].AddDate(0, 0, 7*(lengths[len(lengths)-1]-1)).Format(time.DateOnly))
	item.SeasonCount = ptr(len(lengths))
	item.Runtime = runtime

	number := 1
	if specials > 0 {
		number = 0
	}
	for k := range s.seasons {
		season := &s.seasons[k]
		seasonID, _ := contentid.ForSeason(id, number)
		airDate := season.firstAir
		seasonTitle := fmt.Sprintf("Season %d", number)
		if number == 0 {
			seasonTitle = "Specials"
		}
		season.record = SeasonRecord{
			ContentID:    seasonID,
			SeriesID:     id,
			SeasonNumber: number,
			Title:        seasonTitle,
			Overview:     syntheticOverview(rng, 1),
			AirDate:      &airDate,
			CreatedAt:    added,
			UpdatedAt:    added,
		}
		number++
	}
	s.item = item
	return s
}

// eachEpisode yields every episode of every series in order, with a random
// stream of its own for the fields only its file needs.
func (g *syntheticGenerator) eachEpisode(fn func(*syntheticSeries, *syntheticSeason, EpisodeRecord, *rand.Rand) error) error {
	index := 0
	for i := range g.spec.Series {
		s := g.series(i)
		for k := range s.seasons {
			season := &s.seasons[k]
			air := season.firstAir
			for e := 1; e <= season.episodes; e++ {
				rng := syntheticRand(g.spec.Seed, streamEpisode, index)
				providerID := strconv.Itoa(syntheticIDBase + index)
				index++
				episodeID, _ := contentid.ForEpisode(s.item.ContentID, season.record.SeasonNumber, e)
				airDate := air
				added := s.item.CreatedAt
				if airDate.After(added) {
					added = airDate.Add(time.Duration(rng.IntN(72)) * time.Hour)
				}
				if added.After(g.now) {
					added = g.now
				}
				episode := EpisodeRecord{
					ContentID:     episodeID,
					SeriesID:      s.item.ContentID,
					SeasonID:      season.record.ContentID,
					SeasonNumber:  season.record.SeasonNumber,
					EpisodeNumber: e,
					Title:         syntheticEpisodeTitle(rng),
					Overview:      syntheticOverview(rng, 1+rng.IntN(2)),
					AirDate:       &airDate,
					Runtime:       s.item.Runtime - 3 + rng.IntN(7),
					RatingIMDB:    ptr(syntheticRating(rng, 7.3, 0.8)),
					RatingTMDB:    ptr(syntheticRating(rng, 7.1, 0.8)),
					CreatedAt:     added,
					UpdatedAt:     added,
					TmdbID:        providerID,
					TvdbID:        providerID,
				}
				if err := fn(s, season, episode, rng); err != nil {
					return err
				}
				air = air.AddDate(0, 0, 7)
			}
		}
	}
	return nil
}

func (g *syntheticGenerator) baseItem(rng *rand.Rand, id, itemType, title string, year int, added time.Time) ItemRecord {
	language := "en"
	if rng.IntN(100) < 20 {
		language = pick(rng, languages[1:])
	}
	country := "US"
	if rng.IntN(100) < 30 {
		country = pick(rng, countries)
	}
	score := syntheticRating(rng, 6.4, 1.1)
	votes := int64(math.Exp(rng.Float64()*10)) + 1
	matched := added.Add(time.Minute)
	return ItemRecord{
		ContentID:        id,
		Type:             itemType,
		Title:            title,
		SortTitle:        titleutil.DeriveDefaultSortTitle(title),
		OriginalTitle:    title,
		Year:             year,
		Genres:           pickN(rng, genres, 1+rng.IntN(3)),
		Overview:         syntheticOverview(rng, 2+rng.IntN(3)),
		Tagline:          syntheticTagline(rng),
		RatingIMDB:       ptr(syntheticRating(rng, 6.4, 1.1)),
		RatingTMDB:       ptr(score),
		RatingRTCritic:   ptr(rng.IntN(101)),
		RatingRTAudience: ptr(rng.IntN(101)),
		Countries:        []string{country},
		Keywords:         pickN(rng, keywords, rng.IntN(6)),
		OriginalLanguage: language,
		MatchedAt:        &matched,
		LastRefreshed:    &matched,
		LockedFields:     []int{},
		Status:           "matched",
		CreatedAt:        added,
		UpdatedAt:        added,
		TMDBRating:       &RatingSourceRecord{Score: score * 10, Votes: &votes, Provider: "silo.tmdb"},
	}
}

// syntheticEpisodeCounts spreads spec.Episodes over the series with a long
// tail: most series are short, and the longest run to about ten times the
// average. Each series has at least one episode, and the rounding remainder
// goes one episode each to the series that rounding cut most.
func syntheticEpisodeCounts(spec SyntheticSpec) []int {
	counts := make([]int, spec.Series)
	if spec.Series == 0 {
		return counts
	}
	rng := syntheticRand(spec.Seed, streamEpisodeCounts, 0)
	weights := make([]float64, spec.Series)
	var total float64
	for i := range weights {
		weights[i] = min(20, math.Exp(rng.NormFloat64()*1.1))
		total += weights[i]
	}
	extra := spec.Episodes - spec.Series
	cut := make([]float64, spec.Series)
	assigned := 0
	for i, w := range weights {
		share := float64(extra) * w / total
		counts[i] = 1 + int(share)
		cut[i] = share - math.Floor(share)
		assigned += counts[i]
	}
	order := make([]int, spec.Series)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(cut[b], cut[a]) })
	for _, i := range order[:spec.Episodes-assigned] {
		counts[i]++
	}
	return counts
}

func (g *syntheticGenerator) movieFiles(m syntheticMovie) []FileRecord {
	rng := m.rng
	// Titles repeat, so the folder carries the provider ID, as libraries
	// named for Plex and Jellyfin do; every file path is then unique.
	folder := fmt.Sprintf("%s (%d) {tmdb-%s}", safeName(m.item.Title), m.item.Year, m.item.TmdbID)
	dir := g.moviesRoot + "/" + folder
	versions := []string{pick(rng, []string{res1080, res1080, res1080, res720, res2160, res480})}
	if rng.IntN(100) < 8 && versions[0] != res2160 {
		versions = append(versions, res2160)
	}
	files := make([]FileRecord, 0, len(versions))
	for _, resolution := range versions {
		name := fmt.Sprintf("%s - %s.mkv", folder, resolution)
		file := syntheticFile(rng, dir+"/"+name, resolution, m.item.Runtime*60, m.item.CreatedAt)
		file.ContentID = m.item.ContentID
		file.MediaFolderID = syntheticMoviesFolderID
		files = append(files, file)
	}
	return files
}

func (g *syntheticGenerator) episodeFile(s *syntheticSeries, season *syntheticSeason, episode EpisodeRecord, rng *rand.Rand) FileRecord {
	show := fmt.Sprintf("%s (%d)", safeName(s.item.Title), s.item.Year)
	dir := fmt.Sprintf("%s/%s {tvdb-%s}/Season %02d", g.seriesRoot, show, s.item.TvdbID, season.record.SeasonNumber)
	name := fmt.Sprintf("%s - S%02dE%02d - %s.mkv", show, episode.SeasonNumber, episode.EpisodeNumber, safeName(episode.Title))
	resolution := pick(rng, []string{res1080, res1080, res720, res2160})
	file := syntheticFile(rng, dir+"/"+name, resolution, episode.Runtime*60, episode.CreatedAt)
	file.ContentID = s.item.ContentID
	file.EpisodeID = episode.ContentID
	file.SeasonNumber = episode.SeasonNumber
	file.EpisodeNumber = episode.EpisodeNumber
	file.MediaFolderID = syntheticSeriesFolderID
	if rng.IntN(100) < 70 {
		intro := float64(30 + rng.IntN(240))
		credits := float64(episode.Runtime*60 - 30 - rng.IntN(60))
		file.IntroStart, file.IntroEnd = ptr(intro), ptr(intro+float64(30+rng.IntN(60)))
		file.CreditsStart = ptr(credits)
	}
	return file
}

func syntheticFile(rng *rand.Rand, filePath, resolution string, duration int, added time.Time) FileRecord {
	video := syntheticVideo[resolution]
	codec := pick(rng, video.codecs)
	hdr := resolution == res2160 && rng.IntN(100) < 70
	track := VideoTrackRecord{
		Codec: codec, Width: video.width, Height: video.height, AspectRatio: "16:9",
		FrameRate: pick(rng, []string{"23.976", "23.976", "24", "25", "29.97"}),
		Bitrate:   video.kbps * 1000, BitDepth: 8, PixelFormat: "yuv420p",
		ColorRange: "tv", ColorSpace: bt709, ColorPrimaries: bt709, ColorTransfer: bt709,
		VideoRange: "SDR", VideoRangeType: "SDR",
	}
	if hdr {
		track.BitDepth, track.PixelFormat = 10, "yuv420p10le"
		track.ColorSpace, track.ColorPrimaries, track.ColorTransfer = "bt2020nc", "bt2020", "smpte2084"
		track.VideoRange, track.VideoRangeType = "HDR", "HDR10"
		if rng.IntN(100) < 40 {
			track.DolbyVision, track.DVProfile, track.DVLevel, track.DVBLCompatID = "dvhe.08", 8, 6, 1
			track.VideoRangeType = "DOVIWithHDR10"
		}
	}
	audio := []AudioTrackRecord{syntheticAudio(rng, "en", true)}
	for range rng.IntN(3) {
		audio = append(audio, syntheticAudio(rng, pick(rng, languages[1:]), false))
	}
	subtitles := []SubtitleTrackRecord{}
	for k := range rng.IntN(7) {
		lang := "en"
		if k > 0 {
			lang = pick(rng, languages)
		}
		subtitles = append(subtitles, SubtitleTrackRecord{
			Index: 1 + len(audio) + k, Language: lang, Codec: pick(rng, []string{"subrip", "subrip", "hdmv_pgs_subtitle", "ass"}),
			Forced: k == 0 && rng.IntN(100) < 10, HearingImpaired: rng.IntN(100) < 15,
		})
	}
	kbps := video.kbps + 640*len(audio)
	probed := added
	return FileRecord{
		FilePath:          filePath,
		FileSize:          int64(kbps) * 125 * int64(duration),
		FileHash:          fmt.Sprintf("%016x", rng.Uint64()),
		CodecVideo:        codec,
		CodecAudio:        audio[0].Codec,
		Resolution:        resolution,
		AudioChannels:     audio[0].Channels,
		HDR:               hdr,
		Container:         "mkv",
		Duration:          duration,
		Bitrate:           kbps,
		VideoTracks:       []VideoTrackRecord{track},
		AudioTracks:       audio,
		SubtitleTracks:    subtitles,
		ExternalSubtitles: []ExternalSubtitleRecord{},
		ProbeSource:       "local",
		ProbeUpdatedAt:    &probed,
		CreatedAt:         added,
		UpdatedAt:         added,
	}
}

const (
	res480    = "480p"
	res720    = "720p"
	res1080   = "1080p"
	res2160   = "2160p"
	codecH264 = "h264"
	codecHEVC = "hevc"
	bt709     = "bt709"
)

var syntheticVideo = map[string]struct {
	width, height, kbps int
	codecs              []string
}{
	res480:  {720, 480, 2_000, []string{codecH264, "mpeg4"}},
	res720:  {1280, 720, 5_000, []string{codecH264, codecHEVC}},
	res1080: {1920, 1080, 10_000, []string{codecH264, codecH264, codecHEVC, "av1"}},
	res2160: {3840, 2160, 40_000, []string{codecHEVC, codecHEVC, "av1"}},
}

func syntheticAudio(rng *rand.Rand, lang string, isDefault bool) AudioTrackRecord {
	switch rng.IntN(5) {
	case 0:
		return AudioTrackRecord{Language: lang, Codec: "truehd", Layout: "7.1", Channels: 8, Bitrate: 4_000, SampleRate: 48_000, Default: isDefault}
	case 1:
		return AudioTrackRecord{Language: lang, Codec: "aac", Layout: "stereo", Channels: 2, Bitrate: 192, SampleRate: 48_000, Default: isDefault}
	case 2:
		return AudioTrackRecord{Language: lang, Codec: "dts", Layout: "5.1(side)", Channels: 6, Bitrate: 1_509, SampleRate: 48_000, Default: isDefault}
	default:
		return AudioTrackRecord{Language: lang, Codec: "eac3", Layout: "5.1(side)", Channels: 6, Bitrate: 640, SampleRate: 48_000, Default: isDefault}
	}
}

// syntheticPeople is the cast and crew pool. Person n has a unique name, so
// the import never merges two of them, and appearances follow a Zipf
// distribution: a few people appear in thousands of titles.
type syntheticPeople struct {
	seed uint64
	size int
}

type crewShape struct {
	kind     models.PersonKind
	min, max int
}

var (
	movieCrew = []crewShape{
		{models.PersonKindActor, 6, 18},
		{models.PersonKindDirector, 1, 2},
		{models.PersonKindWriter, 1, 3},
		{models.PersonKindProducer, 0, 3},
		{models.PersonKindComposer, 0, 1},
	}
	seriesCrew = []crewShape{
		{models.PersonKindActor, 4, 12},
		{models.PersonKindWriter, 1, 3},
		{models.PersonKindProducer, 1, 4},
	}
)

func (p *syntheticPeople) credits(itemRng *rand.Rand, contentID string, shape []crewShape) []PersonRecord {
	rng := rand.New(rand.NewPCG(itemRng.Uint64(), p.seed^streamPeoplePicks<<56)) //nolint:gosec // G404: test data must repeat for a seed
	zipf := rand.NewZipf(rng, 1.15, 4, uint64(p.size-1))                         //nolint:gosec // G115: the pool size is positive
	seen := map[int]bool{}
	var out []PersonRecord
	for _, role := range shape {
		for order := range role.min + rng.IntN(role.max-role.min+1) {
			if len(seen) == p.size {
				return out
			}
			n := int(zipf.Uint64()) //nolint:gosec // G115: below the pool size
			for seen[n] {
				n = rng.IntN(p.size)
			}
			seen[n] = true
			record := p.person(n)
			record.ContentID = contentID
			record.Kind = int(role.kind)
			record.SortOrder = order
			if role.kind == models.PersonKindActor {
				record.Character = syntheticPersonName(rng.IntN(syntheticNameSpace))
			}
			out = append(out, record)
		}
	}
	return out
}

func (p *syntheticPeople) person(n int) PersonRecord {
	return PersonRecord{
		PersonID: int64(n + 1),
		Name:     syntheticPersonName(n),
		TmdbID:   strconv.Itoa(syntheticIDBase + n),
		ImdbID:   fmt.Sprintf("nm%d", syntheticIDBase+n),
	}
}

// syntheticNameSpace is the number of distinct names: every first and last
// name pair, bare or with one or two middle initials.
var syntheticNameSpace = len(firstNames) * len(lastNames) * (1 + 26 + 26*26)

// syntheticPersonName maps n to a distinct name for every n below
// syntheticNameSpace. The stride is prime and does not divide the space, so
// it permutes it, scattering neighboring numbers across the name lists.
func syntheticPersonName(n int) string {
	k := (n * 7_919) % syntheticNameSpace
	first := firstNames[k%len(firstNames)]
	k /= len(firstNames)
	last := lastNames[k%len(lastNames)]
	switch middle := k / len(lastNames); {
	case middle == 0:
		return first + " " + last
	case middle <= 26:
		return fmt.Sprintf("%s %c. %s", first, 'A'+middle-1, last)
	default:
		middle -= 27
		return fmt.Sprintf("%s %c. %c. %s", first, 'A'+middle/26, 'A'+middle%26, last)
	}
}

func syntheticYear(rng *rand.Rand, now time.Time) int {
	// Skewed toward recent years, as real libraries are.
	back := int(math.Abs(rng.NormFloat64()) * 18)
	return max(1920, now.Year()-back)
}

func syntheticDate(rng *rand.Rand, year int) time.Time {
	return time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rng.IntN(365))
}

// syntheticAdded is when the title joined the library: within the last five
// years and not before its release.
func syntheticAdded(rng *rand.Rand, now, release time.Time) time.Time {
	added := now.Add(-time.Duration(rng.Int64N(int64(5 * 365 * 24 * time.Hour))))
	if added.Before(release) {
		added = release.Add(time.Duration(rng.IntN(30*24)) * time.Hour)
	}
	if added.After(now) {
		added = now
	}
	return added.Truncate(time.Second)
}

func syntheticRating(rng *rand.Rand, mean, spread float64) float64 {
	v := mean + rng.NormFloat64()*spread
	return math.Round(min(9.8, max(1.0, v))*10) / 10
}

func syntheticTitle(rng *rand.Rand) string {
	var title string
	switch rng.IntN(7) {
	case 0:
		title = "The " + pick(rng, adjectives) + " " + pick(rng, nouns)
	case 1:
		title = pick(rng, nouns) + " of the " + pick(rng, nouns)
	case 2:
		title = pick(rng, adjectives) + " " + pick(rng, nouns)
	case 3:
		title = "The " + pick(rng, nouns)
	case 4:
		title = pick(rng, nouns) + " " + strconv.Itoa(2+rng.IntN(4))
	case 5:
		title = pick(rng, places) + " " + pick(rng, nouns)
	default:
		title = pick(rng, verbs) + " the " + pick(rng, nouns)
	}
	if rng.IntN(100) < 4 {
		title = pick(rng, unicodeTitles)
	}
	return title
}

func syntheticEpisodeTitle(rng *rand.Rand) string {
	if rng.IntN(100) < 10 {
		return "Episode " + strconv.Itoa(1+rng.IntN(30))
	}
	return syntheticTitle(rng)
}

func syntheticTagline(rng *rand.Rand) string {
	return pick(rng, taglineStarts) + " " + strings.ToLower(pick(rng, nouns)) + "."
}

func syntheticOverview(rng *rand.Rand, sentences int) string {
	parts := make([]string, sentences)
	for i := range parts {
		parts[i] = fmt.Sprintf("%s %s %s the %s %s.",
			pick(rng, subjects), pick(rng, actions), pick(rng, []string{"a", "the", "an old"}),
			strings.ToLower(pick(rng, adjectives)), strings.ToLower(pick(rng, nouns)))
		parts[i] = strings.Replace(parts[i], "a old", "an old", 1)
	}
	return strings.Join(parts, " ")
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) {
			return -1
		}
		return r
	}, s)
}

func pick[T any](rng *rand.Rand, values []T) T {
	return values[rng.IntN(len(values))]
}

// pickN returns n distinct values in list order.
func pickN(rng *rand.Rand, values []string, n int) []string {
	n = min(n, len(values))
	out := make([]string, 0, n)
	for _, i := range rng.Perm(len(values))[:n] {
		out = append(out, values[i])
	}
	return out
}

func ptr[T any](v T) *T { return &v }

var (
	movieRatings  = []string{"G", "PG", "PG-13", "R", "NC-17", "NR"}
	seriesRatings = []string{"TV-Y", "TV-Y7", "TV-G", "TV-PG", "TV-14", "TV-14", "TV-MA", "TV-MA"}
	genres        = []string{"Action", "Adventure", "Animation", "Comedy", "Crime", "Documentary", "Drama", "Family", "Fantasy", "History", "Horror", "Music", "Mystery", "Romance", "Science Fiction", "Thriller", "War", "Western"}
	languages     = []string{"en", "es", "fr", "de", "ja", "ko", "it", "pt", "hi", "zh", "sv", "da"}
	countries     = []string{"GB", "CA", "FR", "DE", "JP", "KR", "ES", "IT", "IN", "AU", "SE", "MX"}
	networks      = []string{"Northwind", "Blue Harbor TV", "Channel Nine West", "Lumen", "Parallel Plus", "Fieldstone", "Signal One", "Crescent", "Atlas Network", "Riverbank"}
	studios       = []string{"Halcyon Pictures", "Iron Gate Films", "Moonlit Studios", "Paper Crane", "Redwood Entertainment", "Silver Lantern", "Tidewater Media", "Granite Peak", "Orchard House", "North Star Pictures", "Cobalt Films", "Marigold"}
	keywords      = []string{"based on novel", "small town", "heist", "time travel", "coming of age", "revenge", "road trip", "friendship", "dystopia", "family", "detective", "space", "survival", "musician", "sports", "politics", "ghost", "island", "war", "romance"}
	adjectives    = []string{"Last", "Silent", "Broken", "Golden", "Hidden", "Crimson", "Distant", "Endless", "Final", "Frozen", "Hollow", "Lonely", "Lost", "Midnight", "Northern", "Quiet", "Restless", "Savage", "Secret", "Shattered", "Burning", "Wild", "Electric", "Fading", "Fearless", "Gentle", "Iron", "Little", "Lucky", "Second"}
	nouns         = []string{"Harbor", "River", "Kingdom", "Garden", "Signal", "Empire", "Shadow", "Horizon", "Promise", "Winter", "Summer", "Highway", "Mirror", "Orchard", "Station", "Tide", "Voyage", "Witness", "Echo", "Frontier", "Island", "Letter", "Machine", "Ocean", "Passage", "Season", "Stranger", "Tower", "Valley", "Hour", "Archive", "Circuit", "Compass", "Lantern", "Meadow", "Outpost", "Paradox", "Reckoning", "Sanctuary", "Verdict"}
	places        = []string{"Brooklyn", "Calder", "Denver", "Galway", "Kyoto", "Lisbon", "Marlowe", "Nairobi", "Oslo", "Prague", "Redfield", "Sienna", "Tucson", "Whitby", "Yukon"}
	verbs         = []string{"Chasing", "Finding", "Saving", "Leaving", "Breaking", "Becoming", "Crossing", "Hunting", "Remembering", "Escaping"}
	unicodeTitles = []string{"Amélie au Jardin", "Über den Fluss", "Señora del Mar", "Ça Ira", "Øresund", "東京の夜", "서울의 봄", "Città Aperta", "Mañana", "Ærø"}
	subjects      = []string{"A retired detective", "Two estranged sisters", "A young pilot", "The new mayor", "An exiled prince", "A struggling musician", "A team of scientists", "A small-town nurse", "A disgraced lawyer", "Three old friends", "An android", "A reluctant heir"}
	actions       = []string{"searches for", "uncovers", "fights to protect", "races to stop", "returns to", "falls for", "investigates", "inherits", "must escape", "tries to rebuild"}
	taglineStarts = []string{"Every story has a", "Nothing prepares you for the", "Some doors lead to a", "Trust no", "One night. One", "Beyond the"}
	firstNames    = []string{"Ada", "Alan", "Alice", "Amara", "Ana", "Andre", "Ben", "Bianca", "Carlos", "Chen", "Chloe", "Dana", "David", "Diego", "Elena", "Eli", "Emma", "Farah", "Felix", "Grace", "Hana", "Hugo", "Ines", "Ivan", "Jack", "Jade", "James", "Jin", "Julia", "Kai", "Kara", "Leo", "Lena", "Liam", "Lucia", "Maya", "Marco", "Mei", "Mila", "Nadia", "Noah", "Nora", "Omar", "Owen", "Priya", "Quinn", "Rafael", "Rosa", "Ruth", "Sam", "Sara", "Theo", "Tomas", "Uma", "Victor", "Wren", "Yara", "Yusuf", "Zara", "Zoe"}
	lastNames     = []string{"Abbott", "Alvarez", "Andersen", "Baker", "Banerjee", "Bauer", "Bell", "Brooks", "Castillo", "Chen", "Cohen", "Cruz", "Dalton", "Diaz", "Dubois", "Ellis", "Evans", "Fischer", "Flores", "Foster", "Garcia", "Grant", "Gupta", "Hall", "Hansen", "Hayes", "Ito", "Jensen", "Kaur", "Kim", "Klein", "Kowalski", "Lambert", "Larsen", "Lee", "Lopez", "Mendes", "Moreau", "Morgan", "Murphy", "Nakamura", "Nguyen", "Novak", "Okafor", "Olsen", "Ortiz", "Park", "Patel", "Perez", "Quinn", "Reyes", "Rossi", "Russo", "Sato", "Schmidt", "Silva", "Singh", "Sullivan", "Tanaka", "Torres", "Vargas", "Walsh", "Weber", "Wright", "Yamamoto", "Young", "Zhang", "Ziegler"}
)
