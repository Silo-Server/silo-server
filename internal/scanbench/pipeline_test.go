package scanbench

import (
	"bytes"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/matroska"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func TestSyntheticMatroskaCopiesAreValidAndDistinct(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to generate a Matroska clip")
	}
	dir := t.TempDir()
	base := filepath.Join(dir, "base.mkv")
	if err := GenerateBaseClip(t.Context(), ffmpeg, base); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultPipelineConfig()
	cfg.Movies = 2
	cfg.Series = 1
	cfg.EpisodesPerSeries = 2
	movies, err := BuildSyntheticTree(dir, kindMovies, cfg, base)
	if err != nil {
		t.Fatal(err)
	}
	series, err := BuildSyntheticTree(dir, kindSeries, cfg, base)
	if err != nil {
		t.Fatal(err)
	}
	files := append(movies.Files, series.Files...)
	sizes := make(map[int]bool)
	digests := make(map[[sha256.Size]byte]bool)
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		id, _, _, err := matroska.ReadElementHeader(bytes.NewReader(data), 0)
		if err != nil || id != matroska.IDEBML {
			t.Fatalf("ReadElementHeader(%s) = (0x%x, %v), want EBML header", filepath.Base(path), id, err)
		}
		digest := sha256.Sum256(data)
		if sizes[len(data)] || digests[digest] {
			t.Fatalf("Matroska copy %s repeated a size or digest", filepath.Base(path))
		}
		sizes[len(data)] = true
		digests[digest] = true
	}
	t.Run("scanner", func(t *testing.T) {
		ffprobe, err := exec.LookPath("ffprobe")
		if err != nil {
			t.Skip("ffprobe is required to verify scanner probing")
		}
		cfg.RealProbe = true
		cfg.FFprobePath = ffprobe
		probePath, err := pipelineProbePath(t.Context(), cfg, dir, base)
		if err != nil {
			t.Fatal(err)
		}
		if probePath != ffprobe {
			t.Fatalf("real mode probe path = %q, want native executable %q", probePath, ffprobe)
		}
		for _, path := range files {
			res, err := scanner.ProbeFile(t.Context(), probePath, path)
			if err != nil || res == nil || res.Duration <= 0 {
				t.Fatalf("ProbeFile(%s) = (%+v, %v), want valid duration", filepath.Base(path), res, err)
			}
		}
	})
}
