// Command catalogsynth writes a synthetic catalog seed bundle: movies, series,
// seasons, episodes, files and credits in the sizes of a standard tier, or
// any other. Import the bundle into a disposable deployment through the
// catalog import (Admin > Catalog, or POST /api/v2/admin/catalog/import-jobs
// with local_path) to test the API, the web app and clients against a
// library of that size without media files.
//
// Usage:
//
//	go run ./cmd/catalogsynth -tier large -root /synthetic-media -out large.json.gz
//	go run ./cmd/catalogsynth -movies 5000 -series 500 -episodes 20000 -root /data -out custom.json.gz
//
// The two library folders, <root>/movies and <root>/tv, must exist on the
// importing server and stay empty. A scan of an empty folder that still has
// cataloged files leaves them in place and reports an empty_root warning.
// The same flags always write the same catalog: dates count back from -now,
// which defaults to a fixed day rather than today.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalogseed"
)

func main() {
	tier := flag.String("tier", "", "standard size: "+strings.Join(catalogseed.SyntheticTierNames, ", "))
	movies := flag.Int("movies", -1, "number of movies (overrides the tier)")
	series := flag.Int("series", -1, "number of series (overrides the tier)")
	episodes := flag.Int("episodes", -1, "total episodes across all series (overrides the tier)")
	people := flag.Int("people", 0, "size of the cast and crew pool (0 sizes it from the item count)")
	root := flag.String("root", "", "directory on the importing server that holds the movies and tv library folders (required)")
	seed := flag.Uint64("seed", 1, "random seed")
	out := flag.String("out", "", "path of the .json.gz bundle to write (required)")
	now := flag.String("now", "2026-01-01", "date every generated date counts back from (YYYY-MM-DD)")
	flag.Parse()

	spec, err := buildSpec(*tier, *movies, *series, *episodes)
	if err == nil && (*root == "" || *out == "") {
		err = errors.New("-root and -out are required")
	}
	if err == nil {
		spec.Now, err = time.Parse(time.DateOnly, *now)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "catalogsynth:", err)
		flag.Usage()
		os.Exit(2)
	}
	spec.People, spec.Root, spec.Seed = *people, *root, *seed

	if err := write(*out, spec); err != nil {
		fmt.Fprintln(os.Stderr, "catalogsynth:", err)
		os.Exit(1)
	}
}

func buildSpec(tier string, movies, series, episodes int) (catalogseed.SyntheticSpec, error) {
	var spec catalogseed.SyntheticSpec
	if tier != "" {
		var ok bool
		if spec, ok = catalogseed.SyntheticTiers[tier]; !ok {
			return spec, fmt.Errorf("unknown tier %q", tier)
		}
	}
	for _, override := range []struct {
		value int
		field *int
	}{{movies, &spec.Movies}, {series, &spec.Series}, {episodes, &spec.Episodes}} {
		if override.value >= 0 {
			*override.field = override.value
		}
	}
	if spec.Movies+spec.Series == 0 {
		return spec, errors.New("choose a -tier or give -movies or -series")
	}
	return spec, nil
}

func write(path string, spec catalogseed.SyntheticSpec) error {
	start := time.Now()
	file, err := os.Create(path) //nolint:gosec // G304: the output path the operator chose
	if err != nil {
		return err
	}
	summary, err := catalogseed.WriteSyntheticBundle(file, spec)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %s in %s: %d items, %d seasons, %d episodes, %d files, %d credits, %.1f MiB\n",
		path, time.Since(start).Round(time.Millisecond), summary.ItemsExported, summary.SeasonsExported,
		summary.EpisodesExported, summary.FilesExported, summary.PeopleExported, float64(info.Size())/(1<<20))
	return nil
}
