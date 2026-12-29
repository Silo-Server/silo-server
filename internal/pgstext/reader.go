package pgstext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/procgroup"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

const (
	// workers is how many Tesseract processes a node runs at once, each on
	// one CPU thread.
	workers = 2
	// batchSize is how many pictures one process reads. Each process loads
	// the language model again, so a batch is worth more than that costs.
	batchSize = 64
	// batchBytes ends a batch early, so the pictures on disk stay under about
	// three batches of it: one being written and one per process. Plain
	// subtitles are a few kilobytes each.
	batchBytes = 32 << 20
	// processNice keeps Tesseract behind playback for the CPU.
	processNice = 10
	// minConfidence is the mean word confidence, of 100, below which a track
	// counts as unreadable. Clean discs read at 90 and over.
	minConfidence = 70
	// repeatGap is how far apart two subtitles with the same text may be and
	// still be one: a disc redraws a long subtitle so players can seek.
	repeatGap = 100 * time.Millisecond
)

// ErrUnreadable means the pictures hold too little text Tesseract is sure of.
var ErrUnreadable = errors.New("pgstext: picture subtitles are not readable")

// models maps a transcript language to the Tesseract model that reads it.
// Only English is supported and shipped.
var models = map[string]string{"en": "eng"}

// Reader reads PGS subtitles with the tesseract command. The zero value is not
// usable; use NewReader.
type Reader struct {
	slots chan struct{}
	// batchBytes is the constant; tests lower it.
	batchBytes int
	// installed lists the models the command found on this server has, and is
	// empty when there is no command.
	installed func() []string
}

// NewReader returns a Reader that runs the tesseract on PATH.
func NewReader() *Reader {
	return &Reader{slots: make(chan struct{}, workers), batchBytes: batchBytes, installed: sync.OnceValue(installedModels)}
}

// Reads reports whether this server can read pictures in language, a
// dialogue.LanguageKey.
func (r *Reader) Reads(language string) bool {
	model, ok := models[language]
	return ok && slices.Contains(r.installed(), model)
}

func installedModels() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := procgroup.CommandContext(ctx, "tesseract", "--list-langs").Output()
	if err != nil {
		if !errors.Is(err, exec.ErrNotFound) {
			slog.Warn("tesseract does not run; picture subtitles stay unread", "component", "dialogue", "error", err)
		}
		return nil
	}
	return strings.Fields(string(out))
}

// ReadCues reads the subtitles in packets, a track's whole PGS stream in
// order, in language. Times are the packets' own.
func (r *Reader) ReadCues(ctx context.Context, packets []embeddedsub.Packet, language string) ([]subtitles.SubtitleCue, error) {
	dir, err := os.MkdirTemp("", "silo-pgstext-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		group, gctx = errgroup.WithContext(ctx)
		mu          sync.Mutex
		read        = map[int]page{}
		times       []subtitles.SubtitleCue
		// names are the pictures written and not yet given to a process. Each
		// is written as it is drawn: some discs draw full frames, and a batch
		// of those is too much to hold.
		names []string
		size  int
	)
	flush := func() error {
		select {
		case r.slots <- struct{}{}:
		case <-gctx.Done():
			return context.Cause(gctx)
		}
		first, batch := len(times)-len(names), names
		names, size = nil, 0
		group.Go(func() error {
			defer func() { <-r.slots }()
			pages, err := readBatch(gctx, filepath.Join(dir, fmt.Sprintf("%d.txt", first)), batch, models[language])
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			for i, p := range pages {
				read[first+i] = p
			}
			return nil
		})
		return nil
	}
	for pic := range pictures(packets) {
		// The cause is the error of the process that failed, if one did.
		if err = context.Cause(gctx); err != nil {
			break
		}
		name := filepath.Join(dir, fmt.Sprintf("%d.png", len(times)))
		var written int
		if written, err = writePicture(name, pic.image); err != nil {
			break
		}
		size += written
		times = append(times, subtitles.SubtitleCue{Start: pic.start, End: pic.end})
		if names = append(names, name); len(names) == batchSize || size >= r.batchBytes {
			if err = flush(); err != nil {
				break
			}
		}
	}
	if err == nil && len(names) > 0 {
		err = flush()
	}
	if err != nil {
		cancel()
		_ = group.Wait()
		return nil, err
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return assemble(times, read)
}

// writePicture writes img to the file name and returns its size in bytes.
func writePicture(name string, img *image.Gray) (int, error) {
	var data bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&data, img); err != nil {
		return 0, err
	}
	return data.Len(), os.WriteFile(name, data.Bytes(), 0o600)
}

// assemble joins the pages read, keyed by the index of their picture, to the
// times of their pictures.
func assemble(times []subtitles.SubtitleCue, read map[int]page) ([]subtitles.SubtitleCue, error) {
	var (
		cues              []subtitles.SubtitleCue
		words, confidence float64
	)
	for i, cue := range times {
		p := read[i]
		words += float64(p.words)
		confidence += p.confidence
		if len(p.lines) == 0 {
			continue
		}
		if n := len(cues); n > 0 && slices.Equal(cues[n-1].Lines, p.lines) && cue.Start-cues[n-1].End <= repeatGap {
			cues[n-1].End = cue.End
			continue
		}
		cue.Lines = p.lines
		cues = append(cues, cue)
	}
	if words == 0 || confidence/words < minConfidence {
		return nil, fmt.Errorf("%w: %.0f words at %.0f%% confidence", ErrUnreadable, words, confidence/max(words, 1))
	}
	return cues, nil
}

// page is what Tesseract read from one picture. confidence is the sum over
// its words.
type page struct {
	lines      []string
	words      int
	confidence float64
}

// readBatch reads the pictures named with one process, given to it in the file
// list, and removes them.
func readBatch(ctx context.Context, list string, names []string, model string) ([]page, error) {
	defer func() {
		for _, name := range names {
			_ = os.Remove(name)
		}
	}()
	if err := os.WriteFile(list, []byte(strings.Join(names, "\n")+"\n"), 0o600); err != nil {
		return nil, err
	}
	// Page segmentation mode 6 reads each picture as one block of text.
	cmd := procgroup.CommandContext(ctx, "tesseract", list, "stdout", "-l", model, "--psm", "6", "tsv")
	cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start tesseract: %w", err)
	}
	if err := procgroup.Renice(cmd, processNice); err != nil {
		slog.DebugContext(ctx, "could not lower tesseract's priority", "component", "dialogue", "error", err)
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("tesseract: %w (%.300s)", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return parsePages(stdout.String(), len(names))
}

// parsePages reads Tesseract's TSV output for count pictures. Its columns are
// level, page, block, paragraph, line, word, left, top, width, height,
// confidence and text; level 5 is a word, and pages count from 1.
func parsePages(tsv string, count int) ([]page, error) {
	pages := make([]page, count)
	line := ""
	for row := range strings.Lines(tsv) {
		f := strings.SplitN(strings.TrimRight(row, "\r\n"), "\t", 12)
		if len(f) < 12 || f[0] != "5" {
			continue
		}
		text := strings.TrimSpace(f[11])
		if text == "" {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n < 1 || n > count {
			return nil, fmt.Errorf("tesseract: page %q of %d", f[1], count)
		}
		confidence, err := strconv.ParseFloat(f[10], 64)
		if err != nil {
			return nil, fmt.Errorf("tesseract: confidence %q", f[10])
		}
		// A capital I in a sans-serif face often reads as a bar, which no
		// subtitle holds.
		text = strings.ReplaceAll(text, "|", "I")
		p := &pages[n-1]
		p.words++
		p.confidence += confidence
		if key := strings.Join(f[1:5], "."); key != line {
			line = key
			p.lines = append(p.lines, text)
		} else {
			p.lines[len(p.lines)-1] += " " + text
		}
	}
	return pages, nil
}
