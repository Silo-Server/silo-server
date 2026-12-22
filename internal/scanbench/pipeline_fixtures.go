package scanbench

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/matroska"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// SyntheticTitle defines one generated movie or series in a synthetic library.
type SyntheticTitle struct {
	Title              string
	Year               int
	Kind               string // "movie" or "series"
	ID                 string
	Folder             string
	HasAmbigTie        bool
	Episodes           int
	MultiEpFirst       bool
	incrementalEpisode int
}

func (t SyntheticTitle) providerIDs() map[string]string {
	if t.Kind == kindSeries {
		return map[string]string{"tvdb": t.ID, providerTMDB: "9" + t.ID}
	}
	return map[string]string{providerTMDB: t.ID}
}

func (t SyntheticTitle) seasonCount() int {
	if t.Episodes >= 8 {
		return 2
	}
	return 1
}

func (t SyntheticTitle) episodesInSeason(season int) int {
	seasons := t.seasonCount()
	count := t.Episodes / seasons
	if season == seasons {
		count += t.Episodes % seasons
	}
	return count
}

// SyntheticTree holds a generated movie or series library on disk.
type SyntheticTree struct {
	Kind          string // "movies" or "series"
	Root          string
	SubtreeScope  string
	Titles        []SyntheticTitle
	Files         []string
	ExpectedItems int
	ExpectedEps   int
	baseClipPath  string
	episodes      map[string]episodePosition
}

const syntheticFakeProbeJSON = `{
  "format": {
    "format_name": "mov,mp4,m4a,3gp,3g2,mj2",
    "duration": "5400.000000"
  },
  "streams": [
    {
      "index": 0,
      "codec_type": "video",
      "codec_name": "h264",
      "profile": "High",
      "width": 1920,
      "height": 1080,
      "pix_fmt": "yuv420p",
      "color_range": "tv",
      "r_frame_rate": "24/1",
      "avg_frame_rate": "24/1",
      "disposition": {"default": 1}
    },
    {
      "index": 1,
      "codec_type": "audio",
      "codec_name": "aac",
      "channels": 2,
      "channel_layout": "stereo",
      "sample_rate": "48000",
      "disposition": {"default": 1}
    }
  ],
  "chapters": [
    {
      "id": 0,
      "time_base": "1/1000",
      "start": 0,
      "end": 5400000,
      "start_time": "0.000000",
      "end_time": "5400.000000",
      "tags": {"title": "Chapter 1"}
    }
  ]
}`

func (t *SyntheticTree) mediaExtension() string {
	if t.baseClipPath != "" {
		return ".mkv"
	}
	return ".mp4"
}

// BuildSyntheticTree generates a deterministic movie or series directory tree
// under baseDir with realistic naming patterns (clean folders, untagged titles,
// editions, multi-version, multi-part, external subtitles, trailers, specials,
// and multi-episode ranges).
func BuildSyntheticTree(baseDir, kind string, cfg PipelineConfig, baseClip string) (*SyntheticTree, error) {
	root := filepath.Join(baseDir, kind)
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	tree := &SyntheticTree{
		Kind:         kind,
		Root:         root,
		baseClipPath: baseClip,
		episodes:     make(map[string]episodePosition),
	}
	ext := tree.mediaExtension()

	switch kind {
	case kindMovies:
		if err := populateSyntheticMovies(tree, cfg, ext); err != nil {
			return nil, err
		}
	case kindSeries:
		if err := populateSyntheticSeries(tree, cfg, ext); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported tree kind %q", kind)
	}

	if tree.SubtreeScope == "" && len(tree.Files) > 0 {
		tree.SubtreeScope = filepath.Dir(tree.Files[0])
	}
	return tree, nil
}

func populateSyntheticMovies(tree *SyntheticTree, cfg PipelineConfig, ext string) error {
	n := max(cfg.Movies, 1)
	tieCount := (n * cfg.TiePct) / 100
	if cfg.TiePct > 0 && tieCount == 0 && n >= 10 {
		tieCount = 1
	}
	for i := range n {
		title := SyntheticTitle{
			Title:       "Bench Movie " + syntheticCode(i),
			Year:        1985 + (i % 40),
			Kind:        kindMovie,
			ID:          strconv.Itoa(500000 + i),
			HasAmbigTie: i < tieCount,
		}
		stem := fmt.Sprintf("%s (%d)", title.Title, title.Year)
		folder := stem
		if !title.HasAmbigTie && i%5 == 4 {
			folder += " {tmdb-" + title.ID + "}"
		}
		title.Folder = folder
		tree.Titles = append(tree.Titles, title)
		dir := filepath.Join(tree.Root, folder)
		if i == n/2 {
			tree.SubtreeScope = dir
		}
		for _, suffix := range movieVariantSuffixes(i, n) {
			if err := tree.writeMediaFile(filepath.Join(dir, stem+suffix+ext)); err != nil {
				return err
			}
		}
		if i%4 == 0 {
			srtPath := filepath.Join(dir, stem+".en.srt")
			if err := os.WriteFile(srtPath, []byte("1\n00:00:01,000 --> 00:00:03,000\nLine 1\n\n"), 0o600); err != nil {
				return err
			}
		}
	}
	tree.ExpectedItems = n
	return nil
}

func movieVariantSuffixes(idx, total int) []string {
	if total < 10 {
		return []string{""}
	}
	switch idx {
	case total - 3:
		return []string{" - 1080p", " - 2160p"}
	case total - 2:
		return []string{" - cd1", " - cd2"}
	case total - 1:
		return []string{" {edition-Director's Cut}"}
	default:
		return []string{""}
	}
}

func populateSyntheticSeries(tree *SyntheticTree, cfg PipelineConfig, ext string) error {
	n := max(cfg.Series, 1)
	eps := max(cfg.EpisodesPerSeries, 2)
	incrementalSeries := max(1, n/4)
	for i := range n {
		title := SyntheticTitle{
			Title:        "Bench Show " + syntheticCode(i),
			Year:         1995 + (i % 30),
			Kind:         kindSeries,
			ID:           strconv.Itoa(700000 + i),
			Episodes:     eps,
			MultiEpFirst: i == 0 && eps >= 4,
		}
		if i < incrementalSeries {
			// The provider knows about this episode before the file arrives.
			title.incrementalEpisode = max(50+i, title.episodesInSeason(1)+1)
		}
		stem := fmt.Sprintf("%s (%d)", title.Title, title.Year)
		folder := stem
		if i%4 == 3 {
			folder += " {tvdb-" + title.ID + "}"
		}
		title.Folder = folder
		tree.Titles = append(tree.Titles, title)
		if err := writeSyntheticShowEpisodes(tree, title, i, ext); err != nil {
			return err
		}
	}
	tree.ExpectedItems = n
	return nil
}

func writeSyntheticShowEpisodes(tree *SyntheticTree, title SyntheticTitle, idx int, ext string) error {
	stem := fmt.Sprintf("%s (%d)", title.Title, title.Year)
	folder := title.Folder
	if folder == "" {
		folder = stem
		if idx%4 == 3 {
			folder += " {tvdb-" + title.ID + "}"
		}
	}
	for s := 1; s <= title.seasonCount(); s++ {
		seasonDir := filepath.Join(tree.Root, folder, fmt.Sprintf("Season %02d", s))
		if idx == 0 && s == 1 {
			tree.SubtreeScope = seasonDir
		}
		for e := 1; e <= title.episodesInSeason(s); e++ {
			if title.MultiEpFirst && s == 1 && e == 2 {
				continue
			}
			suffix := fmt.Sprintf(" - S%02dE%02d", s, e)
			if title.MultiEpFirst && s == 1 && e == 1 {
				suffix += "-E02"
			}
			path := filepath.Join(seasonDir, stem+suffix+ext)
			if err := tree.writeMediaFile(path); err != nil {
				return err
			}
			tree.episodes[path] = episodePosition{Season: s, Episode: e}
			tree.ExpectedEps++
		}
	}
	return nil
}

// AddIncrementalFiles simulates a library update with ~5% new movies or one
// new episode for about a quarter of the series.
func (t *SyntheticTree) AddIncrementalFiles(provider *benchProvider) (int, error) {
	ext := t.mediaExtension()
	added := 0
	if t.Kind == kindMovies {
		count := max(1, len(t.Titles)/20)
		baseIdx := len(t.Titles)
		for j := range count {
			idx := baseIdx + j
			title := SyntheticTitle{
				Title: "Bench Movie " + syntheticCode(idx),
				Year:  2020 + (j % 5),
				Kind:  kindMovie,
				ID:    strconv.Itoa(600000 + idx),
			}
			stem := fmt.Sprintf("%s (%d)", title.Title, title.Year)
			title.Folder = stem
			t.Titles = append(t.Titles, title)
			provider.addTitle(title)
			p := filepath.Join(t.Root, stem, stem+ext)
			if err := t.writeMediaFile(p); err != nil {
				return added, err
			}
			added++
		}
		t.ExpectedItems += added
		return added, nil
	}

	for i, st := range t.Titles {
		if st.incrementalEpisode == 0 {
			continue
		}
		stem := fmt.Sprintf("%s (%d)", st.Title, st.Year)
		folder := stem
		if i%4 == 3 {
			folder += " {tvdb-" + st.ID + "}"
		}
		seasonDir := filepath.Join(t.Root, folder, "Season 01")
		p := filepath.Join(seasonDir, fmt.Sprintf("%s - S01E%02d%s", stem, st.incrementalEpisode, ext))
		if err := t.writeMediaFile(p); err != nil {
			return added, err
		}
		t.episodes[p] = episodePosition{Season: 1, Episode: st.incrementalEpisode}
		t.ExpectedEps++
		added++
	}
	return added, nil
}

// addUnseenSeason puts a new show under the existing library root. The
// scoped pass must link it before returning, even though the queued show
// root is an ancestor of the season being scanned.
func (t *SyntheticTree) addUnseenSeason(provider *benchProvider) (string, error) {
	title := SyntheticTitle{Title: "New Arrival", Year: 2021, Kind: kindSeries, ID: "680001", Episodes: 4}
	title.Folder = "New Arrival (2021) {tvdb-680001}"
	ext := t.mediaExtension()
	if err := writeSyntheticShowEpisodes(t, title, len(t.Titles), ext); err != nil {
		return "", err
	}
	t.Titles = append(t.Titles, title)
	t.ExpectedItems++
	provider.addTitle(title)
	return filepath.Join(t.Root, title.Folder, "Season 01"), nil
}

func (t *SyntheticTree) writeMediaFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	idx := len(t.Files)
	if err := t.materializeMediaFile(path, idx); err != nil {
		return err
	}
	mtime := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		return err
	}
	t.Files = append(t.Files, path)
	return nil
}

func (t *SyntheticTree) materializeMediaFile(path string, idx int) error {
	if t.baseClipPath != "" {
		// Keep copies distinct across the movie and series trees in one run.
		uid := 2 * idx
		if t.Kind == kindSeries {
			uid++
		}
		return copyUniqueClip(t.baseClipPath, path, uid)
	}
	f, err := os.Create(path) //nolint:gosec // Synthetic temp dir path generated by harness.
	if err != nil {
		return err
	}
	err = f.Truncate(1<<20 + int64(idx)*17)
	return errors.Join(err, f.Close())
}

func syntheticCode(index int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz"
	const radix = len(alphabet)
	// Skip strings that the naming parser treats as release tags.
	for _, reserved := range [...]string{"aac", "dts", "hdr", "sdr", "vff"} {
		position := int(reserved[0]-'a')*radix*radix + int(reserved[1]-'a')*radix + int(reserved[2]-'a')
		if index >= position {
			index++
		}
	}
	var code []byte
	for len(code) < 3 || index > 0 {
		code = append(code, alphabet[index%radix])
		index /= radix
	}
	slices.Reverse(code)
	code[0] -= 'a' - 'A'
	return string(code)
}

// GenerateBaseClip encodes a 5-second 1080p H.264/AAC clip for probe benchmarks.
func GenerateBaseClip(ctx context.Context, ffmpegPath, outPath string) error {
	if ffmpegPath == "" {
		ffmpegPath = defaultFFmpeg
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return err
	}
	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=24000/1001:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=5:sample_rate=48000",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "32", "-pix_fmt", "yuv420p", "-g", "24",
		"-c:a", "aac", "-b:a", "96k",
		outPath,
	}
	cmd := fspath.CommandContext(ctx, ffmpegPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("generate base clip via %s: %w: %s", ffmpegPath, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func copyUniqueClip(srcPath, dstPath string, uid int) error {
	src, err := os.Open(srcPath) //nolint:gosec // Temp benchmark clip path generated by harness.
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	id, ebmlSize, ebmlHeader, err := matroska.ReadElementHeader(src, 0)
	if err != nil {
		return err
	}
	if id != matroska.IDEBML || ebmlSize < 0 || ebmlSize > info.Size()-ebmlHeader {
		return errors.New("invalid EBML header in base clip")
	}
	segmentAt := ebmlHeader + ebmlSize
	id, segmentSize, segmentHeader, err := matroska.ReadElementHeader(src, segmentAt)
	if err != nil {
		return err
	}
	segmentData := segmentAt + segmentHeader
	if id != matroska.IDSegment || segmentSize < 0 || segmentSize != info.Size()-segmentData {
		return errors.New("base clip must have a Matroska Segment ending at EOF")
	}

	// A Void inside the Segment gives each copy a unique size and digest.
	// Reserve an eight-byte size field and fill the padding sparsely. Seek
	// and cue offsets stay valid because they are relative to Segment data.
	const (
		sizeMarker = 1 << 56
		voidHeader = 1 + 8
		uidSize    = 8
	)
	// The largest 56-bit value is reserved for an unknown element size.
	if uid < 0 || int64(uid) > sizeMarker-2-segmentSize-voidHeader-uidSize {
		return errors.New("unique padding exceeds the Matroska Segment size limit")
	}
	padding := int64(uid) + uidSize
	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // Temp benchmark clip path generated by harness.
	if err != nil {
		return err
	}
	write := func() error {
		const segmentIDLength = 4
		if _, err := io.CopyN(dst, src, segmentAt+segmentIDLength); err != nil {
			return err
		}
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], sizeMarker|uint64(segmentSize+voidHeader+padding)) //nolint:gosec // Checked above against the EBML size limit.
		if _, err := dst.Write(size[:]); err != nil {
			return err
		}
		if _, err := src.Seek(segmentData, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(dst, src, segmentSize); err != nil {
			return err
		}
		var tail [voidHeader]byte
		tail[0] = matroska.IDVoid
		binary.BigEndian.PutUint64(tail[1:], sizeMarker|uint64(padding)) //nolint:gosec // Checked above against the EBML size limit.
		if _, err := dst.Write(tail[:]); err != nil {
			return err
		}
		if _, err := dst.Seek(int64(uid), io.SeekCurrent); err != nil {
			return err
		}
		binary.BigEndian.PutUint64(size[:], uint64(uid)) //nolint:gosec // uid was checked above.
		_, err := dst.Write(size[:])
		return err
	}
	return errors.Join(write(), dst.Close())
}

func pipelineProbePath(ctx context.Context, cfg PipelineConfig, dir, baseClip string) (string, error) {
	if cfg.RealProbe {
		path := cmp.Or(cfg.FFprobePath, defaultFFprobe)
		resolved, err := exec.LookPath(path)
		if err != nil {
			return "", fmt.Errorf("locate ffprobe %q: %w", path, err)
		}
		// The scanner recognizes the native ffprobe executable. Prime its
		// version check outside the measured passes so it counts only probes
		// invoked while scanning media files.
		if _, err := scanner.ProbeFile(ctx, resolved, baseClip); err != nil {
			return "", fmt.Errorf("probe base clip: %w", err)
		}
		return resolved, nil
	}
	path := filepath.Join(dir, "ffprobe-bench")
	script := "#!/bin/sh\ncat <<'SCANBENCH_FFPROBE'\n" + syntheticFakeProbeJSON + "\nSCANBENCH_FFPROBE\n"
	syscall.ForkLock.Lock()
	err := os.WriteFile(path, []byte(script), 0o700) //nolint:gosec // Executable fake probe in private temp dir.
	syscall.ForkLock.Unlock()
	return path, err
}

// completedPipelineProbes reads the process-wide scanner counter. Running the
// benchmark in its own process keeps the count scoped to the benchmark.
func completedPipelineProbes() (int64, error) {
	metrics, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return 0, fmt.Errorf("read probe process metrics: %w", err)
	}
	var count int64
	for _, family := range metrics {
		if family.GetName() != "silo_subprocess_exits_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "workload" && label.GetValue() == "probe" {
					count += int64(metric.GetCounter().GetValue())
				}
			}
		}
	}
	return count, nil
}

// --- Deterministic in-memory provider ---

type benchProvider struct {
	mu      sync.RWMutex
	byTitle map[string]SyntheticTitle
	byID    map[string]SyntheticTitle
	delay   time.Duration

	searchCalls   atomic.Int64
	metadataCalls atomic.Int64
	seasonCalls   atomic.Int64
	episodeCalls  atomic.Int64
	imageCalls    atomic.Int64
}

func newBenchProvider(titles []SyntheticTitle, delay time.Duration) *benchProvider {
	p := &benchProvider{
		byTitle: make(map[string]SyntheticTitle, len(titles)),
		byID:    make(map[string]SyntheticTitle, len(titles)*2),
		delay:   delay,
	}
	for _, t := range titles {
		p.addTitle(t)
	}
	return p
}

func (p *benchProvider) addTitle(t SyntheticTitle) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := strings.ToLower(t.Kind + "|" + t.Title + "|" + strconv.Itoa(t.Year))
	p.byTitle[key] = t
	for k, v := range t.providerIDs() {
		p.byID[t.Kind+"|"+k+"|"+v] = t
	}
}

func (p *benchProvider) snapshot() ProviderCallStats {
	return ProviderCallStats{
		Search:      p.searchCalls.Load(),
		GetMetadata: p.metadataCalls.Load(),
		GetSeasons:  p.seasonCalls.Load(),
		GetEpisodes: p.episodeCalls.Load(),
		GetImages:   p.imageCalls.Load(),
	}
}

func (p *benchProvider) sleep(ctx context.Context) error {
	if p.delay <= 0 {
		return nil
	}
	timer := time.NewTimer(p.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *benchProvider) Slug() string       { return providerTMDB }
func (p *benchProvider) Name() string       { return "ScanBench Provider" }
func (p *benchProvider) ForTypes() []string { return []string{kindMovie, kindSeries} }

func (p *benchProvider) lookupByID(kind string, ids map[string]string) (SyntheticTitle, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for k, v := range ids {
		if t, ok := p.byID[kind+"|"+strings.ToLower(k)+"|"+v]; ok {
			return t, true
		}
	}
	return SyntheticTitle{}, false
}

func (p *benchProvider) Search(ctx context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	p.searchCalls.Add(1)
	if err := p.sleep(ctx); err != nil {
		return nil, err
	}
	hasCanonicalID := query.ProviderIDs[providerTMDB] != "" || query.ProviderIDs["tvdb"] != "" || query.ProviderIDs["imdb"] != ""
	if hasCanonicalID {
		if t, ok := p.lookupByID(query.ContentType, query.ProviderIDs); ok {
			return []metadata.SearchResult{{
				Name:        t.Title,
				Year:        t.Year,
				Provider:    providerTMDB,
				ProviderIDs: t.providerIDs(),
				Overview:    "Synthetic benchmark overview for " + t.Title,
				ImageURL:    "https://image.tmdb.org/t/p/original/" + t.ID + ".jpg",
			}}, nil
		}
		return nil, nil
	}
	key := strings.ToLower(query.ContentType + "|" + strings.TrimSpace(query.Title) + "|" + strconv.Itoa(query.Year))
	p.mu.RLock()
	t, ok := p.byTitle[key]
	p.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	res := []metadata.SearchResult{{
		Name:        t.Title,
		Year:        t.Year,
		Provider:    providerTMDB,
		ProviderIDs: t.providerIDs(),
		Overview:    "Synthetic benchmark overview for " + t.Title,
		ImageURL:    "https://image.tmdb.org/t/p/original/" + t.ID + ".jpg",
	}}
	if t.HasAmbigTie {
		res = append(res, metadata.SearchResult{
			Name:        t.Title,
			Year:        t.Year,
			Provider:    providerTMDB,
			ProviderIDs: map[string]string{providerTMDB: "99" + t.ID},
			Overview:    "Competing obscure release sharing exact title and release year.",
			ImageURL:    "https://image.tmdb.org/t/p/original/tie-" + t.ID + ".jpg",
		})
	}
	return res, nil
}

func (p *benchProvider) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	p.metadataCalls.Add(1)
	if err := p.sleep(ctx); err != nil {
		return nil, err
	}
	t, ok := p.lookupByID(req.ContentType, req.ProviderIDs)
	if !ok {
		return &metadata.MetadataResult{}, nil
	}
	return &metadata.MetadataResult{
		HasMetadata: true,
		Title:       t.Title,
		Year:        t.Year,
		Overview:    "Synthetic metadata overview for " + t.Title,
		ReleaseDate: fmt.Sprintf("%d-06-15", t.Year),
		Genres:      []string{"Drama", "Sci-Fi"},
		ProviderIDs: t.providerIDs(),
	}, nil
}

func (p *benchProvider) GetSeasons(ctx context.Context, req metadata.SeasonsRequest) ([]metadata.SeasonResult, error) {
	p.seasonCalls.Add(1)
	if err := p.sleep(ctx); err != nil {
		return nil, err
	}
	t, ok := p.lookupByID(kindSeries, req.ProviderIDs)
	if !ok {
		return nil, nil
	}
	seasons := t.seasonCount()
	out := make([]metadata.SeasonResult, 0, seasons)
	for s := 1; s <= seasons; s++ {
		out = append(out, metadata.SeasonResult{
			SeasonNumber: s,
			Title:        fmt.Sprintf("Season %d", s),
		})
	}
	return out, nil
}

func (p *benchProvider) GetEpisodes(ctx context.Context, req metadata.EpisodesRequest) ([]metadata.EpisodeResult, error) {
	p.episodeCalls.Add(1)
	if err := p.sleep(ctx); err != nil {
		return nil, err
	}
	t, ok := p.lookupByID(kindSeries, req.ProviderIDs)
	if !ok {
		return nil, nil
	}
	seasons := t.seasonCount()
	if req.SeasonNumber < 1 || req.SeasonNumber > seasons {
		return nil, nil
	}
	count := t.episodesInSeason(req.SeasonNumber)
	out := make([]metadata.EpisodeResult, 0, count+1)
	for e := 1; e <= count; e++ {
		out = append(out, metadata.EpisodeResult{
			SeasonNumber:  req.SeasonNumber,
			EpisodeNumber: e,
			Title:         fmt.Sprintf("Episode %d", e),
		})
	}
	if req.SeasonNumber == 1 && t.incrementalEpisode > 0 {
		out = append(out, metadata.EpisodeResult{
			SeasonNumber:  1,
			EpisodeNumber: t.incrementalEpisode,
			Title:         fmt.Sprintf("Episode %d", t.incrementalEpisode),
		})
	}
	return out, nil
}

func (p *benchProvider) GetImages(ctx context.Context, _ metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	p.imageCalls.Add(1)
	if err := p.sleep(ctx); err != nil {
		return nil, err
	}
	return nil, nil
}
