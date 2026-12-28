package dialogue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// maxScanTerms is the most terms one ScanTerms call takes.
const maxScanTerms = 4

// parseTermFrame parses a frame that holds a term; tests count its calls.
var parseTermFrame = parseFrame

// PayloadReader reads stored transcripts, as Store.Payloads does.
type PayloadReader interface {
	Payloads(ctx context.Context, fileIDs []int, language string,
		each func(fileID int, ident Identity, src Source, payload []byte) error) error
}

// ReadBudget is what a scan may still spend.
type ReadBudget struct {
	// Deadline ends the scan; the zero time is already past.
	Deadline time.Time
	// Bytes is counted in inflated transcript bytes. It ends the scan only past
	// the first batch of files, which is read whatever Bytes holds.
	Bytes int
}

// TermFile is a file whose stored transcript holds at least one of the terms.
type TermFile struct {
	FileID int
	// Source is what the stored transcript was read from.
	Source Source
	Cues   []Cue
	// Terms[i] holds the terms that start in Cues[i]: bit k is terms[k].
	Terms []uint8
}

// TermScan is the outcome of ScanTerms.
type TermScan struct {
	// Files are the files that hold a term, in the order asked.
	Files []TermFile
	// Unreached are the files the scan did not get to because the budget was
	// spent. It is empty when the scan was not cut.
	Unreached []int
}

// ScanTerms reads the stored transcripts of files in language, in order, and
// returns those that hold any of the terms. A term is in the form Normalize
// leaves and matches at word edges, or anywhere for a term of only Han and
// kana, and a phrase counts for the cue it starts in. A file is passed over
// when it has no complete transcript, when the stored one was read from another
// state of the file, or when it is damaged.
//
// Each transcript is inflated once, and parsed only when it holds a term.
func ScanTerms(ctx context.Context, store PayloadReader, files []*models.MediaFile, language string,
	terms []string, budget ReadBudget,
) (TermScan, error) {
	if len(terms) > maxScanTerms {
		return TermScan{}, fmt.Errorf("scan transcript terms: %d terms, at most %d", len(terms), maxScanTerms)
	}
	dec, err := transcriptDecoder()
	if err != nil {
		return TermScan{}, fmt.Errorf("scan transcript terms: %w", err)
	}
	scanners := make([]*scanner, len(terms))
	for k, term := range terms {
		scanners[k] = newScanner(term)
	}
	ids := make([]int, len(files))
	idents := make(map[int]Identity, len(files))
	for i, f := range files {
		ids[i], idents[f.ID] = f.ID, IdentityOf(f)
	}

	var (
		out      TermScan
		inflated []byte
		spent    int
		next     int // the first of ids the scan has not got to
		cut      bool
	)
	readCtx, cancel := context.WithDeadline(ctx, budget.Deadline)
	defer cancel()
	err = store.Payloads(readCtx, ids, language, func(id int, ident Identity, src Source, payload []byte) error {
		// Files with no complete transcript are not passed here.
		for ids[next] != id {
			next++
		}
		if next >= payloadBatch && spent >= budget.Bytes {
			cut = true
			return errStop
		}
		next++
		if ident != idents[id] {
			return nil
		}
		var (
			cues  []Cue
			marks []uint8
			err   error
		)
		inflated, err = dec.DecodeAll(payload, inflated[:0])
		if err == nil {
			spent += len(inflated)
			cues, marks, err = matchTerms(inflated, scanners)
		}
		if err != nil {
			slog.WarnContext(ctx, "dialogue transcript unreadable", "component", "dialogue", "file_id", id, "error", err)
			return nil
		}
		if marks != nil {
			out.Files = append(out.Files, TermFile{FileID: id, Source: src, Cues: cues, Terms: marks})
		}
		return nil
	})
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		// The budget's deadline, not the caller's.
		cut = true
	default:
		return TermScan{}, fmt.Errorf("scan transcript terms: %w", err)
	}
	if cut {
		out.Unreached = ids[next:]
	}
	return out, nil
}

// matchTerms returns the cues of an inflated frame and, for each cue, the terms
// that start in it. Both are nil, and the frame is not parsed, when its run
// text holds no term.
func matchTerms(inflated []byte, terms []*scanner) ([]Cue, []uint8, error) {
	s, err := readSections(inflated)
	if err != nil {
		return nil, nil, err
	}
	var (
		f     frame
		marks []uint8
	)
	for k, sc := range terms {
		if len(sc.query) == 0 {
			continue
		}
		hay, first := sc.find(s.runText)
		if first < 0 {
			continue
		}
		if marks == nil {
			if f, err = parseTermFrame(inflated); err != nil {
				return nil, nil, err
			}
			marks = make([]uint8, len(f.cues))
		}
		for _, cue := range sc.cuesFrom(f, hay, first) {
			marks[cue] |= 1 << k
		}
	}
	return f.cues, marks, nil
}

// DecodeSized is Decode that also reports how many bytes the payload inflated
// to, which is what a ReadBudget counts.
func DecodeSized(payload []byte) (Transcript, int, error) {
	dec, err := transcriptDecoder()
	if err != nil {
		return Transcript{}, 0, fmt.Errorf("decode transcript: %w", err)
	}
	raw, err := dec.DecodeAll(payload, nil)
	if err != nil {
		return Transcript{}, 0, fmt.Errorf("decode transcript: %w", err)
	}
	f, err := parseFrame(raw)
	if err != nil {
		return Transcript{}, 0, fmt.Errorf("decode transcript: %w", err)
	}
	return Transcript{Cues: f.cues}, len(raw), nil
}

// maxMatchTerms is the most terms one MatchTerms call takes: the bits of a mark.
const maxMatchTerms = 8

// MatchTerms returns, for each of cues, the terms that start in it: bit k is
// terms[k]. It matches as ScanTerms does, a term being in the form Normalize
// leaves, and takes at most 8. It returns nil when no cue holds a term.
func MatchTerms(cues []Cue, terms []string) ([]uint8, error) {
	if len(terms) > maxMatchTerms {
		return nil, fmt.Errorf("match terms: %d terms, at most %d", len(terms), maxMatchTerms)
	}
	raw, err := encodeRaw(Transcript{Cues: cues})
	if err != nil {
		return nil, fmt.Errorf("match terms: %w", err)
	}
	scanners := make([]*scanner, len(terms))
	for k, term := range terms {
		scanners[k] = newScanner(term)
	}
	_, marks, err := matchTerms(raw, scanners)
	if err != nil {
		return nil, fmt.Errorf("match terms: %w", err)
	}
	return marks, nil
}

// RunePairs returns every adjacent pair of Han or kana runes in s, in order:
// spaces are passed over, and any other rune ends the chain.
func RunePairs(s string) []string {
	var (
		pairs []string
		prev  rune
	)
	chained := false
	for _, r := range s {
		if r == ' ' {
			continue
		}
		if !isKanaOrHan(r) {
			chained = false
			continue
		}
		if chained {
			pairs = append(pairs, string([]rune{prev, r}))
		}
		prev, chained = r, true
	}
	return pairs
}
