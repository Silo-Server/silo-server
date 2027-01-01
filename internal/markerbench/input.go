// Package markerbench replays Silo's intro and credits detection over exported
// evidence and scores the result. README.md describes the files it reads and
// writes. Production code does not import it.
package markerbench

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Silo-Server/silo-server/internal/intromarkers"
	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Season is one line of an export: the files of one season of one library, or
// one movie.
type Season struct {
	Season       string `json:"season"`
	Series       string `json:"series"`
	SeasonNumber int    `json:"season_number"`
	Set          string `json:"set"`
	Source       string `json:"source"`
	OpeningNamed bool   `json:"opening_named"`
	Files        []File `json:"files"`
}

// File is one media file of an export.
type File struct {
	File                 int       `json:"file"`
	Episode              string    `json:"episode"`
	EpisodeNumber        int       `json:"episode_number"`
	Duration             float64   `json:"duration"`
	Edition              string    `json:"edition"`
	AudioLanguage        string    `json:"audio_language"`
	CodecVideo           string    `json:"codec_video"`
	CodecAudio           string    `json:"codec_audio"`
	Chapters             []Chapter `json:"chapters"`
	GenericChapterTitles bool      `json:"generic_chapter_titles"`
	RecapPrefix          float64   `json:"recap_prefix"`
	TruthIntro           *Range    `json:"truth_intro"`
	TruthCredits         *Range    `json:"truth_credits"`
	StoredIntro          *Stored   `json:"stored_intro"`
	StoredCredits        *Stored   `json:"stored_credits"`
	PreviewStart         *float64  `json:"preview_start"`
	Unchanged            bool      `json:"unchanged"`
	UnchangedIntro       *bool     `json:"unchanged_intro"`
	UnchangedCredits     *bool     `json:"unchanged_credits"`
	Artifacts            struct {
		Intro   *Artifact `json:"intro"`
		Credits *Artifact `json:"credits"`
		Tail    *Artifact `json:"tail"`
	} `json:"artifacts"`
	// MovieSilences are the silences of a movie's tail window, null when they
	// were not recorded.
	MovieSilences []Range `json:"movie_silences"`
}

// Range is a start and an end in seconds.
type Range [2]float64

// Chapter is an authored chapter. Title is its class, never the real title.
type Chapter struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Title string  `json:"title"`
}

const (
	chapterIntro   = "intro"
	chapterCredits = "credits"
)

// Stored is the marker the server holds for a file.
type Stored struct {
	Start      *float64 `json:"start"`
	End        *float64 `json:"end"`
	Source     string   `json:"source"`
	Algorithm  string   `json:"algorithm"`
	Confidence *float64 `json:"confidence"`
}

// Artifact is a stored analysis payload, still packed.
type Artifact struct {
	Status      string  `json:"status"`
	Format      string  `json:"format"`
	WindowStart float64 `json:"window_start"`
	WindowEnd   float64 `json:"window_end"`
	Duration    float64 `json:"duration"`
	PointCount  int     `json:"point_count"`
	Payload     []byte  `json:"payload"`
}

func (a *Artifact) complete() bool { return a != nil && a.Status == mediaartifact.StatusComplete }

func (a *Artifact) artifact(fileID int) *mediaartifact.Artifact {
	if a == nil {
		return nil
	}
	return &mediaartifact.Artifact{
		MediaFileID: fileID,
		Identity: mediaartifact.Identity{
			DurationSeconds: a.Duration, WindowStartSeconds: a.WindowStart, WindowEndSeconds: a.WindowEnd,
		},
		Status: a.Status, PayloadFormat: a.Format, ItemCount: a.PointCount, Payload: a.Payload,
	}
}

// Mode is what a run lets detection see of a file's chapters.
type Mode string

const (
	// ModeReplay keeps the chapters and stored markers, to compare with what
	// the server holds.
	ModeReplay Mode = "replay"
	// ModeHidden removes the chapters. It gives the main score.
	ModeHidden Mode = "hidden"
	// ModeRenamed keeps the chapter times under titles that say nothing.
	ModeRenamed Mode = "renamed"
)

// ParseMode reads a mode by name.
func ParseMode(name string) (Mode, error) {
	switch mode := Mode(name); mode {
	case ModeReplay, ModeHidden, ModeRenamed:
		return mode, nil
	}
	return "", fmt.Errorf("unknown mode %q, want %s, %s or %s", name, ModeReplay, ModeHidden, ModeRenamed)
}

// replayFiles builds what detection reads for a season's files. Outside
// replay, nothing the chapters or a stored marker say about the file is left.
func (s *Season) replayFiles(mode Mode) []intromarkers.ReplayFile {
	files := make([]intromarkers.ReplayFile, len(s.Files))
	var chapters [][]models.MediaChapter
	if mode == ModeReplay {
		chapters = s.canonicalChapters()
	}
	for i := range s.Files {
		f := &s.Files[i]
		candidate := s.candidate(f)
		switch mode {
		case ModeReplay:
			candidate.Chapters = chapters[i]
			candidate.PreviewStart = f.PreviewStart
			if m := f.StoredIntro; m != nil {
				candidate.IntroStart, candidate.IntroEnd, candidate.IntroMarkersConfidence = m.Start, m.End, m.Confidence
				candidate.IntroMarkersSource, candidate.IntroMarkersAlgorithm = &m.Source, &m.Algorithm
			}
			if m := f.StoredCredits; m != nil {
				candidate.CreditsStart, candidate.CreditsEnd, candidate.CreditsMarkersConfidence = m.Start, m.End, m.Confidence
				candidate.CreditsMarkersSource, candidate.CreditsMarkersAlgorithm = &m.Source, &m.Algorithm
			}
		case ModeRenamed:
			candidate.Chapters = f.namedChapters(func(i int) string { return fmt.Sprintf("Chapter %02d", i+1) })
		case ModeHidden:
		}
		files[i] = intromarkers.ReplayFile{
			Candidate: candidate,
			Intro:     f.Artifacts.Intro.artifact(f.File),
			Credits:   f.Artifacts.Credits.artifact(f.File),
			Tail:      f.Artifacts.Tail.artifact(f.File),

			MovieSilences: intervals(f.MovieSilences),
		}
	}
	return files
}

// intervals converts ranges, keeping nil, which means not recorded.
func intervals(ranges []Range) []mediasample.Interval {
	if ranges == nil {
		return nil
	}
	converted := make([]mediasample.Interval, len(ranges))
	for i, r := range ranges {
		converted[i] = mediasample.Interval{Start: r[0], End: r[1]}
	}
	return converted
}

// candidate is what detection reads of a file besides its chapters, markers and
// artifacts.
func (s *Season) candidate(f *File) intromarkers.Candidate {
	return intromarkers.Candidate{
		FileID: f.File, SeasonID: s.Season, SeasonNumber: s.SeasonNumber,
		EpisodeID: f.Episode, EpisodeNumber: f.EpisodeNumber,
		DurationSeconds: f.Duration, EditionKey: f.Edition, AudioLanguage: f.AudioLanguage,
		CodecVideo: f.CodecVideo, CodecAudio: f.CodecAudio,
	}
}

func (f *File) namedChapters(title func(i int) string) []models.MediaChapter {
	if len(f.Chapters) == 0 {
		return nil
	}
	chapters := make([]models.MediaChapter, len(f.Chapters))
	for i, chapter := range f.Chapters {
		chapters[i] = models.MediaChapter{Title: title(i), StartSeconds: chapter.Start, EndSeconds: chapter.End}
	}
	return chapters
}

// maximumOutroSeconds is above the longest chapter the credits rules accept
// under a title such as "Outro".
const maximumOutroSeconds = 180

// The titles canonicalChapters gives intro chapters: the opening song's, and
// one a season that names its opening song uses for a cold open.
const (
	titleOpening = "OP"
	titleIntro   = "Intro"
)

// canonicalChapters gives each chapter of the season's files a title the
// production rules read the way they read the real one. A class leaves readings
// open, and the exported results settle them: a credits chapter too long for a
// title such as "Outro" keeps that title unless the real one gave credits, and
// a season group that names its opening song needs a chapter that does.
func (s *Season) canonicalChapters() [][]models.MediaChapter {
	chapters := make([][]models.MediaChapter, len(s.Files))
	candidates := make([]intromarkers.Candidate, len(s.Files))
	for i := range s.Files {
		chapters[i] = s.Files[i].canonicalChapters()
		candidates[i] = s.candidate(&s.Files[i])
	}
	if s.OpeningNamed {
		for _, group := range intromarkers.ReplayGroups(candidates) {
			s.nameOpenings(group.Files, chapters)
		}
	}
	return chapters
}

// nameOpenings titles the opening song chapters of one season group. Each file's
// own intro is one. A group without any still names its opening song somewhere,
// in a chapter that gives no intro, such as an OP right after an Intro: the
// first chapter that can take the title without changing its file's intro gets
// it. Without that the group's other Intro chapters would stop being cold opens.
func (s *Season) nameOpenings(files []int, chapters [][]models.MediaChapter) {
	named := false
	for _, i := range files {
		for c := range chapters[i] {
			truth := s.Files[i].TruthIntro
			if chapters[i][c].Title == titleIntro && truth != nil && near(truth[0], chapters[i][c].StartSeconds) {
				chapters[i][c].Title, named = titleOpening, true
			}
		}
	}
	if named {
		return
	}
	for _, i := range files {
		for c := range chapters[i] {
			if chapters[i][c].Title != titleIntro {
				continue
			}
			chapters[i][c].Title = titleOpening
			if s.Files[i].readsAsExported(chapters[i], false, true) {
				return
			}
			chapters[i][c].Title = titleIntro
		}
	}
}

// canonicalChapters titles a file's chapters on their own.
func (f *File) canonicalChapters() []models.MediaChapter {
	recap := false
	return f.namedChapters(func(i int) string {
		chapter := f.Chapters[i]
		end := chapter.End
		if i+1 < len(f.Chapters) && f.Chapters[i+1].Start > chapter.Start {
			end = f.Chapters[i+1].Start
		}
		// As chapterSpan in internal/intromarkers reads a last chapter without an end.
		if end <= 0 || end > f.Duration {
			end = f.Duration
		}
		switch {
		case chapter.Title == chapterIntro:
			return titleIntro
		case chapter.Title == chapterCredits:
			if t := f.TruthCredits; end-chapter.Start > maximumOutroSeconds && (t == nil || chapter.Start < t[0]-timeTolerance || chapter.Start >= t[1]) {
				return "Outro"
			}
			return "End Credits"
		case f.RecapPrefix > 0 && !recap && near(end, f.RecapPrefix):
			recap = true
			return "Recap"
		}
		return fmt.Sprintf("Chapter %02d", i+1)
	})
}

// misread counts the files whose canonical titles do not give the intro,
// credits and recap the real ones gave, read against the groups detection forms.
func (s *Season) misread(files []intromarkers.ReplayFile, movie bool) int {
	candidates := make([]intromarkers.Candidate, len(files))
	for i := range files {
		candidates[i] = files[i].Candidate
	}
	n := 0
	for _, group := range intromarkers.ReplayGroups(candidates) {
		for _, i := range group.Files {
			if !s.Files[i].readsAsExported(candidates[i].Chapters, movie, group.OpeningNamed) {
				n++
			}
		}
	}
	return n
}

// readsAsExported reports whether chapters give the intro, credits and recap the
// real titles gave, in a season group that names its opening song or does not.
func (f *File) readsAsExported(chapters []models.MediaChapter, movie, openingNamed bool) bool {
	same := func(segment intromarkers.Segment, found bool, truth *Range) bool {
		if !found || truth == nil {
			return found == (truth != nil)
		}
		return near(segment.Start, truth[0]) && near(segment.End, truth[1])
	}
	credits, creditsFound := intromarkers.DetectChapterCredits(chapters, f.Duration, movie)
	if !same(credits, creditsFound, f.TruthCredits) {
		return false
	}
	if movie {
		return true
	}
	intro, introFound := intromarkers.DetectChapterIntro(chapters, openingNamed)
	if !same(intro, introFound, f.TruthIntro) {
		return false
	}
	return f.RecapPrefix <= 0 || near(markers.LeadingRecapEnd(chapters, f.Duration), f.RecapPrefix)
}

// timeTolerance forgives rounding between exported times.
const timeTolerance = 0.05

func near(a, b float64) bool { return a-b <= timeTolerance && b-a <= timeTolerance }

// eachLine calls fn with every line of a JSON Lines file, gzipped when its
// name ends in .gz. fn may keep the line.
func eachLine(path string, fn func(line []byte) error) (err error) {
	file, err := os.Open(path) //nolint:gosec // G304: the operator names the input.
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	var reader io.Reader = file
	if strings.HasSuffix(path, ".gz") {
		unzipped, err := gzip.NewReader(bufio.NewReaderSize(file, 1<<20))
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		reader = unzipped
	}
	lines := bufio.NewReaderSize(reader, 1<<20)
	for n := 1; ; n++ {
		line, readErr := lines.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("%s: %w", path, readErr)
		}
		if line = bytes.TrimSpace(line); len(line) > 0 {
			if err := fn(line); err != nil {
				return fmt.Errorf("%s line %d: %w", path, n, err)
			}
		}
		if readErr != nil {
			return nil
		}
	}
}

// ReadList reads a file of one name per line, such as the series a run is
// limited to. An empty path gives nil, which includes everything.
func ReadList(path string) (map[string]bool, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the operator names the input.
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for name := range strings.FieldsSeq(string(raw)) {
		names[name] = true
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%s names nothing", path)
	}
	return names, nil
}
