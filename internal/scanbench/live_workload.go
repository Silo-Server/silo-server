package scanbench

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// LiveWorkload identifies the scanned inputs independently of catalog matches.
// Reinstalling the same fixture can change library IDs and mount paths.
type LiveWorkload struct {
	FilesSHA256    string `json:"files_sha256"`
	SkipCreate     bool   `json:"skip_create"`
	WaitPeople     bool   `json:"wait_people"`
	PeopleSampleNS int64  `json:"people_sample_ns,omitempty"`
}

func collectLiveWorkload(ctx context.Context, db liveSQL, cfg LiveConfig, libraryIDs []string) (LiveWorkload, error) {
	ids, err := liveLibraryIDs(libraryIDs)
	if err != nil {
		return LiveWorkload{}, err
	}
	if len(ids) == 0 {
		return LiveWorkload{}, errors.New("no scanned libraries")
	}
	var libraries [][sha256.Size]byte
	for batch := range slices.Chunk(ids, 128) {
		files, err := liveFileDigests(ctx, db, batch)
		if err != nil {
			return LiveWorkload{}, err
		}
		for _, id := range batch {
			libraries = append(libraries, digestSet(files[id]))
		}
	}
	digest := digestSet(libraries)
	workload := LiveWorkload{FilesSHA256: hex.EncodeToString(digest[:]), SkipCreate: cfg.SkipCreate, WaitPeople: cfg.WaitPeople}
	if !cfg.WaitPeople && cfg.PeopleSample > 0 {
		workload.PeopleSampleNS = cfg.PeopleSample.Nanoseconds()
	}
	return workload, nil
}

// Retain one digest per file, including duplicate copies. Bound the size of
// each psql result and keep file names out of the benchmark report.
func liveFileDigests(ctx context.Context, db liveSQL, ids []string) (map[string][][sha256.Size]byte, error) {
	list := strings.Join(ids, ",")
	roots, err := liveRoots(ctx, db, list)
	if err != nil {
		return nil, err
	}
	const batchSize = 2048
	const query = `SELECT json_build_object('id', id, 'library', media_folder_id::text,
        'path', file_path, 'kind', base_type, 'size', file_size)::text
        FROM media_files
        WHERE missing_since IS NULL AND media_folder_id IN (%s) AND id > %d
        ORDER BY id LIMIT %d`
	files := make(map[string][][sha256.Size]byte)
	var lastID int64
	for {
		lines, err := db.queryLines(ctx, fmt.Sprintf(query, list, lastID, batchSize))
		if err != nil {
			return nil, err
		}
		for _, line := range lines {
			var f struct {
				ID, Size            int64
				Library, Path, Kind string
			}
			if err := json.Unmarshal([]byte(line), &f); err != nil {
				return nil, err
			}
			if f.ID <= lastID {
				return nil, errors.New("live file listing did not advance")
			}
			lastID = f.ID
			file, root := fileAndRoot(f.Path, roots[f.Library])
			relative := strings.TrimPrefix(file, root)
			digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", f.Kind, f.Size, relative)))
			files[f.Library] = append(files[f.Library], digest)
		}
		if len(lines) < batchSize {
			return files, nil
		}
	}
}

// Sorting makes comparisons independent of the order in which the scanner
// discovered files and assigned database IDs.
func digestSet(values [][sha256.Size]byte) [sha256.Size]byte {
	slices.SortFunc(values, func(a, b [sha256.Size]byte) int { return bytes.Compare(a[:], b[:]) })
	h := sha256.New()
	for i := range values {
		_, _ = h.Write(values[i][:])
	}
	return [sha256.Size]byte(h.Sum(nil))
}
