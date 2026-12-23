package scanbench_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/scanbench"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func BenchmarkNamingParse(b *testing.B) {
	movieRoot := "/media/movies"
	tvRoot := "/media/tv"
	moviePaths := []string{
		"/media/movies/Interstellar (2014)/Interstellar (2014).mkv",
		"/media/movies/Inception.2010.2160p.UHD.BluRay.REMUX.HDR.DTS-HD.MA.5.1-FGT.mkv",
		"/media/movies/Blade Runner (1982)/Blade Runner (1982) {edition-Final Cut} - 2160p.mkv",
		"/media/movies/Arrival (2016) {tmdb-329865}/Arrival (2016) - cd1.mkv",
	}
	tvPaths := []string{
		"/media/tv/Game of Thrones (2011)/Season 01/Game of Thrones - S01E01.mkv",
		"/media/tv/Stranger Things (2016)/Season 04/Stranger Things - S04E01-E02.mkv",
		"/media/tv/The Daily Show (1996)/Season 2024/The Daily Show - 2024-03-15.mkv",
		"/media/tv/Solo Leveling (2024)/Season 01/[SubsPlease] Solo Leveling - 05 (1080p).mkv",
	}

	b.Run("movie_full_pass", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, p := range moviePaths {
				ctx := naming.ResolvePathContext(p, "movies", movieRoot)
				_ = naming.ParseVariantHints(p, "movies", movieRoot)
				_ = naming.InferGroupIdentity(p, "movies", naming.RootAssignment{
					FilePath:        p,
					RootPath:        ctx.RootPath,
					LibraryRootPath: movieRoot,
					InferredType:    ctx.Type,
					Title:           ctx.Title,
					Year:            ctx.Year,
				})
			}
		}
	})

	b.Run("series_full_pass", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, p := range tvPaths {
				ctx := naming.ResolvePathContext(p, "series", tvRoot)
				_ = naming.ParseVariantHints(p, "series", tvRoot)
				_ = naming.InferGroupIdentity(p, "series", naming.RootAssignment{
					FilePath:        p,
					RootPath:        ctx.RootPath,
					LibraryRootPath: tvRoot,
					InferredType:    ctx.Type,
					Title:           ctx.Title,
					Year:            ctx.Year,
				})
			}
		}
	})

	// Infer the roots of 200 paths (simulates a batch in full scan).
	bulkPaths := make([]string, 0, 200)
	for i := range 200 {
		bulkPaths = append(bulkPaths, fmt.Sprintf("/media/movies/Bench Film %03d (%d)/Bench Film %03d (%d).mkv", i, 1980+i%45, i, 1980+i%45))
	}
	b.Run("infer_roots_200_movies", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			inference := naming.NewRootInference("movies", movieRoot)
			for _, path := range bulkPaths {
				inference.Add(path)
			}
		}
	})
}

func BenchmarkMatchScoring(b *testing.B) {
	corpus, err := scanbench.LoadDefaultMatchCorpus()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, mc := range corpus.Cases {
			_, _, _, _, _, _, _ = scanbench.EvaluateMatchCase(mc)
		}
	}
	b.ReportMetric(float64(len(corpus.Cases)), "cases/op")
}

func makeSyntheticJPEG(tb testing.TB, width, height int) []byte {
	tb.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*255)/max(width, 1) ^ (y & 0x3f)),
				G: uint8((y*255)/max(height, 1) ^ (x & 0x3f)),
				B: uint8(((x + y) * 127) / max(width+height, 1)),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 88}); err != nil {
		tb.Fatalf("encode synthetic jpeg %dx%d: %v", width, height, err)
	}
	return buf.Bytes()
}

func BenchmarkImagePipeline(b *testing.B) {
	// Representative TMDB artwork dimensions:
	// - poster: 2000x3000 (TMDB original poster)
	// - backdrop: 3840x2160 (4K TMDB backdrop)
	// - still: 1920x1080 (episode still)
	// - profile: 1000x1500 (cast/crew headshot)
	posterJPEG := makeSyntheticJPEG(b, 2000, 3000)
	backdropJPEG := makeSyntheticJPEG(b, 3840, 2160)
	stillJPEG := makeSyntheticJPEG(b, 1920, 1080)
	profileJPEG := makeSyntheticJPEG(b, 1000, 1500)

	cases := []struct {
		name      string
		imageType string
		data      []byte
	}{
		{"poster_2000x3000", "poster", posterJPEG},
		{"backdrop_3840x2160", "backdrop", backdropJPEG},
		{"still_1920x1080", "still", stillJPEG},
		{"profile_1000x1500", "profile", profileJPEG},
	}

	for _, tc := range cases {
		widths := artworkkey.VariantWidths(tc.imageType)
		b.Run(tc.name+"/thumbhash", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := imageutil.Thumbhash(tc.data); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/variants", func(b *testing.B) {
			b.ReportAllocs()
			var totalOutBytes int64
			for b.Loop() {
				res, err := imageutil.GenerateVariants(tc.data, widths)
				if err != nil {
					b.Fatal(err)
				}
				for _, v := range res.Variants {
					totalOutBytes += int64(len(v.Data))
				}
			}
			b.ReportMetric(float64(totalOutBytes)/float64(b.N)/1024.0, "out_KB/op")
		})
		b.Run(tc.name+"/full_cache_step", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := imageutil.GenerateVariants(tc.data, widths); err != nil {
					b.Fatal(err)
				}
				if _, err := imageutil.Thumbhash(tc.data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkProbeFile(b *testing.B) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		b.Skip("ffmpeg not installed")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		b.Skip("ffprobe not installed")
	}

	dir := b.TempDir()
	mkvPath := filepath.Join(dir, "clip.mkv")
	if err := scanbench.GenerateBaseClip(context.Background(), ffmpegPath, mkvPath); err != nil {
		b.Fatal(err)
	}
	mp4Path := filepath.Join(dir, "clip.mp4")
	cmd := fspath.CommandContext(b.Context(), ffmpegPath, "-y", "-hide_banner", "-loglevel", "error", "-i", mkvPath, "-c", "copy", "-movflags", "+faststart", mp4Path)
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("remux mp4: %v: %s", err, string(out))
	}

	b.Run("mkv_1080p", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := scanner.ProbeFile(context.Background(), ffprobePath, mkvPath); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("mp4_1080p", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := scanner.ProbeFile(context.Background(), ffprobePath, mp4Path); err != nil {
				b.Fatal(err)
			}
		}
	})
}
