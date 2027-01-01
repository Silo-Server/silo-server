package markerbench

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"

	"github.com/Silo-Server/silo-server/internal/intromarkers"
)

// The marker kinds, which are never scored together.
const (
	KindIntro        = "intro"
	KindCredits      = "credits"
	KindMovieCredits = "movie_credits"
)

var kinds = []string{KindIntro, KindCredits, KindMovieCredits}

// The files of a run directory.
const (
	markersFile = "markers.csv"
	rowsFile    = "files.jsonl"
	infoFile    = "run.json"
)

// setNoIntro is the set of files that have no intro.
const setNoIntro = "no_intro"

// Row is what the scorer needs to know about one file and kind: the exported
// facts and the evidence detection had. The marker itself is in markers.csv.
type Row struct {
	File          int     `json:"file"`
	Kind          string  `json:"kind"`
	Series        string  `json:"series"`
	Set           string  `json:"set"`
	Source        string  `json:"source"`
	Language      string  `json:"language"`
	Duration      float64 `json:"duration"`
	GenericTitles bool    `json:"generic_titles,omitempty"`
	Truth         *Range  `json:"truth,omitempty"`
	// Bounded reports a chapter after the true range.
	Bounded bool `json:"bounded,omitempty"`

	Stored    *Stored `json:"stored,omitempty"`
	Unchanged bool    `json:"unchanged,omitempty"`

	HeldOut     bool   `json:"held_out,omitempty"`
	Kept        bool   `json:"kept,omitempty"`
	Episodes    int    `json:"episodes"`
	Partners    int    `json:"partners"`
	Fingerprint bool   `json:"fingerprint"`
	Sample      Range  `json:"sample"`
	Silences    bool   `json:"silences"`
	Keyframes   int    `json:"keyframes"`
	TextRuns    int    `json:"text_runs"`
	Audio       string `json:"audio,omitempty"`
	StartFrom   string `json:"start_from,omitempty"`
}

// Marker is one line of markers.csv.
type Marker struct {
	Start, End, Confidence float64
	Algorithm              string
}

type rowKey struct {
	file int
	kind string
}

func (r *Row) key() rowKey { return rowKey{r.File, r.Kind} }

// Info describes a run.
type Info struct {
	Mode Mode `json:"mode"`
	// Input identifies everything the run read: every line it included, with
	// the files that have no truth. Two runs compare only when it is equal.
	Input   string `json:"input_sha256"`
	Seasons int    `json:"seasons"`
	Movies  int    `json:"movies"`
	Files   int    `json:"files"`
	// ChaptersMisread counts files whose class titles did not give the
	// exported intro, credits or recap. Replay only.
	ChaptersMisread int `json:"chapters_misread"`
	// RefusedFingerprints counts complete exported fingerprints detection
	// would not use, because their format or window is not the current one.
	// Not counted in replay, which leaves some unread on purpose.
	RefusedFingerprints int `json:"refused_fingerprints"`
}

// Run is a run read back from its directory.
type Run struct {
	Info    Info
	Rows    []Row
	Markers map[rowKey]Marker

	// lines are the digests of the input lines read so far.
	lines []string
}

// RunOptions selects what a run replays.
type RunOptions struct {
	Mode    Mode
	Seasons []string
	Movies  []string
	// Series limits the run to these series; nil includes all.
	Series  map[string]bool
	Workers int
}

type job struct {
	line  []byte
	movie bool
}

// Execute replays detection and returns the run, its rows sorted by file and
// kind.
func Execute(opts RunOptions) (*Run, error) {
	workers := max(1, opts.Workers)
	jobs := make(chan job, workers)
	run := &Run{Info: Info{Mode: opts.Mode}, Markers: map[rowKey]Marker{}}
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	for range workers {
		wg.Go(func() {
			for j := range jobs {
				part, err := replayLine(j, opts)
				mu.Lock()
				switch {
				case err == nil:
					run.merge(part)
				case firstErr == nil:
					firstErr = err
				}
				mu.Unlock()
			}
		})
	}
	read := func(paths []string, movie bool) error {
		for _, path := range paths {
			if err := eachLine(path, func(line []byte) error {
				jobs <- job{line: line, movie: movie}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}
	err := errors.Join(read(opts.Seasons, false), read(opts.Movies, true))
	close(jobs)
	wg.Wait()
	if err = errors.Join(err, firstErr); err != nil {
		return nil, err
	}
	run.Info.Input = inputDigest(run.lines)
	slices.SortFunc(run.Rows, func(a, b Row) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Kind, b.Kind))
	})
	for i := 1; i < len(run.Rows); i++ {
		if run.Rows[i].key() == run.Rows[i-1].key() {
			return nil, fmt.Errorf("file %d is in the input twice", run.Rows[i].File)
		}
	}
	return run, nil
}

// lineDigest identifies a line of an export. A movie never equals a season.
func lineDigest(j job) string {
	kind := "season\n"
	if j.movie {
		kind = "movie\n"
	}
	sum := sha256.New()
	sum.Write([]byte(kind))
	sum.Write(j.line)
	return hex.EncodeToString(sum.Sum(nil))
}

// inputDigest combines line digests whatever order the lines were read in.
func inputDigest(lines []string) string {
	slices.Sort(lines)
	sum := sha256.New()
	for _, line := range lines {
		sum.Write([]byte(line))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func (r *Run) merge(part *Run) {
	r.lines = append(r.lines, part.lines...)
	r.Info.Seasons += part.Info.Seasons
	r.Info.Movies += part.Info.Movies
	r.Info.Files += part.Info.Files
	r.Info.ChaptersMisread += part.Info.ChaptersMisread
	r.Info.RefusedFingerprints += part.Info.RefusedFingerprints
	r.Rows = append(r.Rows, part.Rows...)
	for key, marker := range part.Markers {
		r.Markers[key] = marker
	}
}

// replayLine replays one line of an export.
func replayLine(j job, opts RunOptions) (*Run, error) {
	season := &Season{}
	if err := json.Unmarshal(j.line, season); err != nil {
		return nil, err
	}
	if season.Series == "" && !j.movie {
		// The bootstrap would take each of its episodes for a series.
		return nil, fmt.Errorf("season %q has no series", season.Season)
	}
	for _, file := range season.Files {
		// Without them detection finds nothing, and the score blames it.
		if file.Duration <= 0 || (file.Episode == "" && !j.movie) {
			return nil, fmt.Errorf("file %d has no duration or no episode", file.File)
		}
	}
	if season.Series == "" && len(season.Files) > 0 {
		// A movie export may leave the series out; each is then its own.
		season.Series = "file" + strconv.Itoa(season.Files[0].File)
	}
	run := &Run{Markers: map[rowKey]Marker{}}
	if opts.Series != nil && !opts.Series[season.Series] {
		return run, nil
	}
	run.lines = []string{lineDigest(j)}
	files := season.replayFiles(opts.Mode)
	run.Info.Files = len(files)
	if opts.Mode == ModeReplay {
		run.Info.ChaptersMisread = season.misread(files, j.movie)
	}
	if j.movie {
		run.Info.Movies = 1
		for i, file := range files {
			run.add(season, &season.Files[i], KindMovieCredits, intromarkers.ReplayMovie(file))
		}
		return run, nil
	}
	run.Info.Seasons = 1
	intros, credits := intromarkers.ReplaySeason(files)
	for i := range files {
		f := &season.Files[i]
		run.add(season, f, KindIntro, intros[i])
		run.add(season, f, KindCredits, credits[i])
		if opts.Mode != ModeReplay {
			if f.Artifacts.Intro.complete() && !intros[i].Fingerprint {
				run.Info.RefusedFingerprints++
			}
			if f.Artifacts.Credits.complete() && !credits[i].Fingerprint {
				run.Info.RefusedFingerprints++
			}
		}
	}
	return run, nil
}

func (r *Run) add(season *Season, f *File, kind string, p intromarkers.ReplayPlacement) {
	row := Row{
		File: f.File, Kind: kind, Series: season.Series, Source: season.Source,
		Set: cmp.Or(season.Set, "main"), Language: cmp.Or(f.AudioLanguage, "und"),
		Duration: f.Duration, GenericTitles: f.GenericChapterTitles,
		Truth: f.TruthCredits, Stored: f.StoredCredits, Unchanged: f.Unchanged,
		HeldOut: p.HeldOut, Kept: p.Kept, Episodes: p.Episodes, Partners: p.Partners,
		Fingerprint: p.Fingerprint, Sample: Range{p.SampleStart, p.SampleEnd}, Silences: p.Silences,
		Keyframes: p.Keyframes, TextRuns: p.TextRuns, Audio: p.Audio, StartFrom: p.StartFrom,
	}
	kindUnchanged := f.UnchangedCredits
	switch kind {
	case KindIntro:
		row.Truth, row.Stored, kindUnchanged = f.TruthIntro, f.StoredIntro, f.UnchangedIntro
	case KindMovieCredits:
		row.Set = cmp.Or(season.Set, "movies")
	}
	if kindUnchanged != nil {
		row.Unchanged = *kindUnchanged
	}
	if row.Truth != nil {
		row.Bounded = slices.ContainsFunc(f.Chapters, func(c Chapter) bool { return c.Start >= row.Truth[1]-timeTolerance })
	}
	r.Rows = append(r.Rows, row)
	if p.Placed {
		r.Markers[row.key()] = Marker{
			Start: p.Segment.Start, End: p.Segment.End, Confidence: p.Segment.Confidence, Algorithm: p.Segment.Algorithm,
		}
	}
}

var markersHeader = []string{"file", "kind", "start", "end", "confidence", "algorithm"}

// Write stores the run in dir, creating it. A directory is a run once it holds
// infoFile, so that goes first when dir held an earlier run and is written last:
// a write that fails leaves no mix of the two that Load would accept.
func (r *Run) Write(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, infoFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := errors.Join(
		writeFile(filepath.Join(dir, markersFile), r.writeMarkers),
		writeFile(filepath.Join(dir, rowsFile), r.writeRows),
	); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, infoFile), func(w io.Writer) error {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(r.Info)
	})
}

func (r *Run) writeMarkers(w io.Writer) error {
	table := csv.NewWriter(w)
	_ = table.Write(markersHeader) // Flush reports the error.
	seconds := func(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }
	for i := range r.Rows {
		row := &r.Rows[i]
		if m, ok := r.Markers[row.key()]; ok {
			_ = table.Write([]string{
				strconv.Itoa(row.File), row.Kind, seconds(m.Start), seconds(m.End),
				strconv.FormatFloat(m.Confidence, 'f', -1, 64), m.Algorithm,
			})
		}
	}
	table.Flush()
	return table.Error()
}

func (r *Run) writeRows(w io.Writer) error {
	encoder := json.NewEncoder(w)
	for i := range r.Rows {
		if err := encoder.Encode(&r.Rows[i]); err != nil {
			return err
		}
	}
	return nil
}

func writeFile(path string, write func(io.Writer) error) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // G304: the operator names the output.
	if err != nil {
		return err
	}
	buffered := bufio.NewWriterSize(file, 1<<20)
	return errors.Join(write(buffered), buffered.Flush(), file.Close())
}

// Load reads a run from dir, limited to series unless that is nil.
func Load(dir string, series map[string]bool) (*Run, error) {
	run := &Run{Markers: map[rowKey]Marker{}}
	raw, err := os.ReadFile(filepath.Join(dir, infoFile)) //nolint:gosec // G304: the operator names the input.
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &run.Info); err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	if err := eachLine(filepath.Join(dir, rowsFile), func(line []byte) error {
		var row Row
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		if series == nil || series[row.Series] {
			run.Rows = append(run.Rows, row)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(run.Rows) == 0 {
		return nil, fmt.Errorf("%s has no files to score", dir)
	}
	records, err := readTable(filepath.Join(dir, markersFile), markersHeader)
	if err != nil {
		return nil, err
	}
	for i, record := range records {
		file, fileErr := strconv.Atoi(record["file"])
		start, startErr := strconv.ParseFloat(record["start"], 64)
		end, endErr := strconv.ParseFloat(record["end"], 64)
		confidence, confidenceErr := strconv.ParseFloat(record["confidence"], 64)
		if err := errors.Join(fileErr, startErr, endErr, confidenceErr); err != nil {
			return nil, fmt.Errorf("%s/%s line %d: %w", dir, markersFile, i+2, err)
		}
		run.Markers[rowKey{file, record["kind"]}] = Marker{Start: start, End: end, Confidence: confidence, Algorithm: record["algorithm"]}
	}
	return run, nil
}

// readTable reads a CSV file with a header that names at least columns, one
// map per line.
func readTable(path string, columns []string) (_ []map[string]string, err error) {
	file, err := os.Open(path) //nolint:gosec // G304: the operator names the input.
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	lines, err := csv.NewReader(bufio.NewReader(file)).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("%s has no header", path)
	}
	header := lines[0]
	for _, column := range columns {
		if !slices.Contains(header, column) {
			return nil, fmt.Errorf("%s has no %s column", path, column)
		}
	}
	records := make([]map[string]string, 0, len(lines)-1)
	for _, line := range lines[1:] {
		record := make(map[string]string, len(header))
		for i, value := range line {
			record[header[i]] = value
		}
		records = append(records, record)
	}
	return records, nil
}
