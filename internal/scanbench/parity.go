package scanbench

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// RandomRunConfig describes one build's scans of one random library.
type RandomRunConfig struct {
	Pipeline PipelineConfig
	Seed     uint64
	Files    int
	Rounds   int
	Dir      string // the library; its path is stored in the catalog, so both builds use the same one
	ClipsDir string
	DumpDir  string
	// FilmsInShows puts films into shows' folders in the mixed library. Off by
	// default, because Silo then links the episodes to one or the other by
	// chance, and a build differs from itself.
	FilmsInShows bool
	Log          io.Writer
}

// RunRandomLibrary scans a random library, changes it, scans again, and dumps
// the catalog after every round. Rounds differ in what scans them: the whole
// library, or only the changed folders. The last round changes nothing and
// scans everything, because some effects of a change show only then: an extra
// moves to its folder's new film after that film has been matched.
func RunRandomLibrary(ctx context.Context, cfg RandomRunConfig) (err error) {
	if cfg.Dir, err = filepath.Abs(cfg.Dir); err != nil { // Links in the library point at its files.
		return err
	}
	if _, err := os.Stat(cfg.Dir); err == nil {
		return fmt.Errorf("%s already exists", cfg.Dir)
	}
	if does := cfg.Pipeline.SecondServer; does != "" && does != SecondMatches {
		return fmt.Errorf("in random libraries a second server can only %s", SecondMatches)
	}
	if _, err := ffprobeVersion(ctx, cfg.Pipeline.FFprobePath); err != nil {
		return err
	}
	workDir, err := os.MkdirTemp("", "silo-scanbench-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(workDir), os.RemoveAll(cfg.Dir)) }()
	warnings, restoreLog := countWarnings()
	defer func() {
		restoreLog()
		_, _ = io.WriteString(cfg.Log, formatWarnings(warnings.snapshot()))
	}()
	clips, err := loadClips(ctx, cfg.Pipeline.FFmpegPath, cfg.ClipsDir)
	if err != nil {
		return err
	}
	library, err := newRandomLibrary(cfg, clips)
	if err != nil {
		return fmt.Errorf("generate the library: %w", err)
	}
	catalogPath := filepath.Join(workDir, "providers.jsonl")
	if err := library.writeCatalog(catalogPath); err != nil {
		return err
	}
	roots := make(map[string][]string)
	for _, kind := range randomKinds {
		roots[kind] = []string{library.path(kind)}
	}
	cfg.Pipeline.Seed, cfg.Pipeline.MatchTaskEvery = cfg.Seed, matchTaskEveryParity
	b, err := newBench(ctx, cfg.Pipeline, workDir, catalogPath, roots)
	if err != nil {
		return err
	}
	defer b.close()
	conn, err := pgx.ConnectConfig(ctx, b.dbCfg.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if err := seedUsers(ctx, conn, 3, 100); err != nil {
		return err
	}
	for round := range cfg.Rounds {
		last := round == cfg.Rounds-1
		full := round == 0 || last || library.chance(0.5)
		library.nextRound()
		if round > 0 && !last {
			if err := library.change(6 + library.r.IntN(10)); err != nil {
				return fmt.Errorf("round %d: %w", round, err)
			}
			if err := library.writeCatalog(catalogPath); err != nil {
				return err
			}
			if err := b.plugins.reload(ctx); err != nil {
				return err
			}
			if b.second != nil {
				if _, err := b.second.ask(ctx, secondCommand{Do: secondReload}); err != nil {
					return err
				}
			}
			if library.chance(0.5) {
				library.log = append(library.log, "three days pass")
				if err := passDays(ctx, conn, 3); err != nil {
					return err
				}
			}
		}
		returning := ""
		if round > 0 && !last {
			if library.chance(0.5) {
				if err := library.rematch(ctx, conn, cfg.Seed, round); err != nil {
					return fmt.Errorf("round %d: %w", round, err)
				}
			}
			if library.chance(0.3) {
				returning = pickOne(library.r, randomKinds)
				library.log = append(library.log, "the library leaves and comes back: "+returning)
				if err := b.recreateFolder(ctx, returning, roots[returning]); err != nil {
					return fmt.Errorf("round %d: %w", round, err)
				}
			}
		}
		for _, kind := range randomKinds {
			scopes := []string{""}
			if !full && kind != returning {
				scopes = library.scopes(kind)
			}
			for _, scope := range scopes {
				if _, _, err := b.scanTogether(ctx, []string{kind}, []string{scope}); err != nil {
					return fmt.Errorf("round %d, scan %s %q: %w", round, kind, scope, err)
				}
				if _, err := b.waitAllQuiet(ctx); err != nil {
					return err
				}
			}
			_, _ = fmt.Fprintf(cfg.Log, "round %d %s: scans %q\n", round, kind, scopes)
		}
		if b.second != nil {
			_, _ = fmt.Fprintf(cfg.Log, "round %d: the second server matched %d files so far\n", round, b.secondMatched)
		}
		for _, line := range library.log {
			_, _ = fmt.Fprintf(cfg.Log, "round %d: %s\n", round, line)
		}
		if err := dumpCatalogFile(ctx, conn, filepath.Join(cfg.DumpDir, fmt.Sprintf("round-%02d.dump", round)), 1); err != nil {
			return err
		}
		if round == 0 {
			if err := seedLibraryHistory(ctx, conn, 3, 2, 3); err != nil {
				return err
			}
		}
	}
	return nil
}

// recreateFolder deletes a library as an administrator does and adds it again.
func (b *bench) recreateFolder(ctx context.Context, kind string, paths []string) error {
	if err := catalog.NewFolderRepository(b.pool).Delete(ctx, b.folders[kind].ID); err != nil {
		return fmt.Errorf("delete the %s library: %w", kind, err)
	}
	var err error
	b.folders[kind], err = b.openFolder(ctx, b.control, kind, paths)
	return err
}

// rematch gives the videos of one film with extras to another film, and leaves
// the extras behind. The next scan has to notice although no file changed. The
// choice depends on the catalog, so it leaves the library's random source
// alone: builds that disagree here still see the same changes later.
func (l *randomLibrary) rematch(ctx context.Context, conn *pgx.Conn, seed uint64, round int) error {
	rows, err := conn.Query(ctx, `SELECT DISTINCT e.parent_id FROM media_extras e
		JOIN media_items i ON i.content_id = e.parent_id AND i.type = 'movie' AND i.status = 'matched'
		WHERE i.content_id LIKE 'movie-%'`)
	if err != nil {
		return err
	}
	owners, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(owners) == 0 {
		return err
	}
	// The lowest number wins, so another film with extras changes the choice only
	// if it wins itself.
	from := slices.MinFunc(owners, func(a, b string) int {
		return cmp.Compare(titleRand(seed, "rematch "+a, round).Uint64(), titleRand(seed, "rematch "+b, round).Uint64())
	})
	to := fmt.Sprintf("movie-tmdb-%d", 9_800_000+round)
	l.log = append(l.log, "rematched: the files of "+from+" now belong to "+to)
	for _, sql := range []string{
		`INSERT INTO media_items (content_id, type, title, status, tmdb_id) SELECT $2::text, 'movie', 'Rematched from ' || $1::text, 'matched', substr($2::text, 12)`,
		`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $2::text, media_folder_id FROM media_item_libraries WHERE content_id = $1`,
		`UPDATE media_files SET content_id = $2 WHERE content_id = $1 AND extra_id IS NULL`,
	} {
		if _, err := conn.Exec(ctx, sql, from, to); err != nil {
			return fmt.Errorf("rematch %s: %w", from, err)
		}
	}
	return nil
}

// passDays moves what scans compare with the clock into the past: when a file
// went missing, and when a failed match may be tried again.
func passDays(ctx context.Context, conn *pgx.Conn, days int) error {
	for _, sql := range []string{
		`UPDATE media_files SET missing_since = missing_since - $1 * interval '1 day' WHERE missing_since IS NOT NULL`,
		`UPDATE movie_match_queue SET available_at = available_at - $1 * interval '1 day', last_attempted_at = last_attempted_at - $1 * interval '1 day'`,
		`UPDATE series_root_match_queue SET available_at = available_at - $1 * interval '1 day', last_attempted_at = last_attempted_at - $1 * interval '1 day'`,
	} {
		if _, err := conn.Exec(ctx, sql, days); err != nil {
			return fmt.Errorf("let time pass: %w", err)
		}
	}
	return nil
}

// ParityConfig compares two builds on random libraries.
type ParityConfig struct {
	Base, Head string // scanbench binaries
	Seeds      []uint64
	Files      int
	Rounds     int
	Tries      int // runs of each build before a difference counts
	Parallel   int // seeds at once
	Dir        string
	Args       []string // extra flags for scanbench random, such as -db
	Progress   io.Writer

	FilmsInShows bool
}

// RunDiff compares the catalogs of several runs of two builds.
type RunDiff struct {
	// Diff compares the first base run with the first head run, or with the one
	// that decided the outcome. Later runs can agree even when it has differences.
	Diff *DumpDiff
	Same bool // head runs gave exactly what some base run gave: one of them, or all, as the caller asked
	// Matched of the head's Runs gave exactly what some base run gave.
	Matched, Runs int
	// Pieced of the Matched runs gave what the base did only piece by piece: no
	// base run is the same throughout, but each table after each round is what
	// one of them gave, and the linkedTables together are. Several races in one
	// library rarely fall the same way at once.
	Pieced int
	// Unstable means no runs agreed, but the base's own runs also differ from
	// each other in every table that Diff names. That proves nothing.
	Unstable bool
}

// Verdict names the outcome.
func (d *RunDiff) Verdict() string {
	switch {
	case d.Same && len(d.Diff.OneSided) > 0:
		return "same in what both sides have"
	case d.Same:
		return "same"
	case d.Matched > 0:
		return fmt.Sprintf("same in %d of %d head runs", d.Matched, d.Runs)
	case d.Unstable:
		return "inconclusive"
	default:
		return "DIFFERENT"
	}
}

// Format renders the outcome with at most examples differing rows per table.
func (d *RunDiff) Format(examples int) string {
	head := fmt.Sprintf("**Catalogs: %s.** %d catalogs, %d rows compared per run.\n", d.Verdict(), d.Diff.Dumps, d.Diff.Rows)
	if !d.Same && d.Matched > 0 {
		head += "No base run gave what the others did. Either the change does this now and then, or a rare race in both builds does:\n" +
			"look at the rows, and at base against base.\n"
	}
	if d.Pieced > 0 {
		head += fmt.Sprintf("%d of %d head runs match the base table by table, each table after each round with one of the base runs, but none of them throughout.\n", d.Pieced, d.Runs)
	}
	if !d.Same {
		head += fmt.Sprintf("The rows below are from %s and %s.\n", filepath.Base(d.Diff.Base), filepath.Base(d.Diff.Head))
	}
	notes := d.Diff.formatNotes()
	switch {
	case d.Same && d.Diff.Same():
		return head + notes
	case d.Same:
		return head + "The first runs differed in " + d.Diff.tableNames() + ", as runs of one build can. Later ones agreed.\n" + notes
	case d.Unstable && d.Matched == 0:
		return head + "The base differs from itself in the same tables: " + d.Diff.tableNames() + ".\n" + notes + "\n" + d.Diff.formatTables(examples)
	default:
		return head + notes + "\n" + d.Diff.formatTables(examples)
	}
}

// compareRuns compares every head run with the base runs, each a directory of
// dumps, until one is the same, or until each table was the same in one of
// them. With all, every head run must match that way. Without it one is enough,
// which suits libraries so odd that a build often differs from itself.
func compareRuns(base, head []string, all bool) (*RunDiff, error) {
	if len(base) == 0 || len(head) == 0 {
		return nil, errors.New("no catalogs to compare")
	}
	result := &RunDiff{Runs: len(head)}
	var first *DumpDiff
	var unmatched []*DumpDiff
	for _, h := range head {
		var closest *DumpDiff
		matched := false
		differs := make(map[dumpPlace]bool) // in every base run so far
		for _, b := range base {
			diff, err := DiffDumpDirs(b, h)
			if err != nil {
				return nil, err
			}
			places := diff.pieces()
			if closest == nil {
				closest, differs = diff, places
			}
			maps.DeleteFunc(differs, func(p dumpPlace, _ bool) bool { return !places[p] })
			if matched = diff.Same(); matched {
				break
			}
		}
		if first == nil {
			first = closest
		}
		switch {
		case matched:
			result.Matched++
		case len(differs) == 0:
			result.Matched++
			result.Pieced++
		default:
			unmatched = append(unmatched, closest)
		}
	}
	if result.Same = result.Matched == result.Runs || (!all && result.Matched > 0); result.Same {
		result.Diff = first
		return result, nil
	}
	// One run that differs where the base never does is enough to tell.
	for _, diff := range unmatched {
		var err error
		result.Diff = diff
		if result.Unstable, err = coversDiff(base, diff); err != nil || !result.Unstable {
			return result, err
		}
	}
	return result, nil
}

// ParityResult is one seed's comparison.
type ParityResult struct {
	RunDiff
	Seed  uint64
	Tries int
}

// ParityResults holds the comparison of every seed.
type ParityResults struct {
	Seeds  []ParityResult
	builds *comparedBuilds
}

// RunParity runs both builds over each seed's library, one after the other at
// the same path, and compares the catalogs.
//
// Silo's workers race, so one build can catalog an odd library in two ways.
// When the first runs differ, both builds run again, and the seed passes if
// any head run gave exactly what some base run gave in every round. A change
// that is wrong only now and then can pass that way, which is why the result
// names every seed that needed another try.
func RunParity(ctx context.Context, cfg ParityConfig) (*ParityResults, error) {
	if err := os.MkdirAll(cfg.Dir, 0o750); err != nil {
		return nil, err
	}
	// The clips must exist before the seeds start sharing them.
	if _, err := loadClips(ctx, defaultFFmpeg, filepath.Join(cfg.Dir, "clips")); err != nil {
		return nil, err
	}
	builds, err := prepareBuilds(ctx, cfg.Base, cfg.Head, cfg.Dir, cfg.Args)
	if err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintln(cfg.Progress, builds)
	cfg.Args = slices.Concat(cfg.Args, []string{"-shared-migrations", builds.shared})
	seeds := make([]ParityResult, len(cfg.Seeds))
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(max(cfg.Parallel, 1))
	for i, seed := range cfg.Seeds {
		group.Go(func() error {
			started := time.Now()
			result, err := cfg.compareSeed(ctx, seed)
			if err != nil {
				return err
			}
			seeds[i] = *result
			_, _ = fmt.Fprintf(cfg.Progress, "seed %d: %s after %d tries, %d catalogs, %d rows, %s\n",
				seed, result.Verdict(), result.Tries, result.Diff.Dumps, result.Diff.Rows, time.Since(started).Round(time.Second))
			return nil
		})
	}
	return &ParityResults{builds: builds, Seeds: seeds}, group.Wait()
}

func (cfg ParityConfig) compareSeed(ctx context.Context, seed uint64) (*ParityResult, error) {
	dir := filepath.Join(cfg.Dir, "seed-"+strconv.FormatUint(seed, 10))
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	result := &ParityResult{Seed: seed}
	var base, head []string
	defer func() {
		// Catalogs are large. Only the two whose rows the report of a seed that
		// didn't pass shows are worth keeping. All logs stay.
		for _, dumps := range slices.Concat(base, head) {
			reported := result.Diff == nil || dumps == result.Diff.Base || dumps == result.Diff.Head
			if result.Same || !reported {
				_ = os.RemoveAll(dumps)
			}
		}
	}()
	for result.Tries < max(cfg.Tries, 1) && !result.Same {
		result.Tries++
		for _, side := range []struct {
			name, binary string
			dumps        *[]string
		}{{"base", cfg.Base, &base}, {"head", cfg.Head, &head}} {
			dumps := filepath.Join(dir, fmt.Sprintf("%s-%d", side.name, result.Tries))
			if err := cfg.runSeed(ctx, seed, side.binary, dir, dumps); err != nil {
				return nil, fmt.Errorf("seed %d, %s: %w", seed, side.name, err)
			}
			*side.dumps = append(*side.dumps, dumps)
		}
		diff, err := compareRuns(base, head, false)
		if err != nil {
			return nil, err
		}
		result.RunDiff = *diff
	}
	return result, nil
}

// coversDiff reports whether runs of one build differ from each other in every
// table, after every round, that diff names.
func coversDiff(runs []string, diff *DumpDiff) (bool, error) {
	unstable := make(map[dumpPlace]bool)
	for i, a := range runs {
		for _, b := range runs[i+1:] {
			own, err := DiffDumpDirs(a, b)
			if err != nil {
				return false, err
			}
			maps.Copy(unstable, own.places())
		}
	}
	for place := range diff.places() {
		if !unstable[place] {
			return false, nil
		}
	}
	return true, nil
}

// linkedTables say together which file belongs to which title. Each can be what
// some base run gave while one contradicts the other, such as a folder claimed
// for another film than the one its file has.
var linkedTables = map[string]bool{
	"media_files": true, "media_items": true, "media_item_roots": true, "media_item_groups": true, "media_item_libraries": true,
	"media_item_provider_ids": true, "media_extras": true, "seasons": true, "episodes": true, "episode_libraries": true,
}

type dumpPlace struct{ dump, table string }

// pieces names what differs and has to match in one run: the linkedTables of a
// dump together, any other table by itself.
func (d *DumpDiff) pieces() map[dumpPlace]bool {
	pieces := make(map[dumpPlace]bool)
	for place := range d.places() {
		if linkedTables[place.table] {
			place.table = "linked"
		}
		pieces[place] = true
	}
	return pieces
}

// places names the tables that differ and the dumps they differ in.
func (d *DumpDiff) places() map[dumpPlace]bool {
	places := make(map[dumpPlace]bool)
	for _, t := range d.Tables {
		places[dumpPlace{t.Dump, t.Table}] = true
	}
	return places
}

func (cfg ParityConfig) runSeed(ctx context.Context, seed uint64, binary, dir, dumps string) error {
	args := slices.Concat([]string{"random", "-seed", strconv.FormatUint(seed, 10), "-files", strconv.Itoa(cfg.Files),
		"-rounds", strconv.Itoa(cfg.Rounds), "-dir", filepath.Join(dir, "library"), "-clips-dir", filepath.Join(cfg.Dir, "clips"),
		"-dump-dir", dumps, "-films-in-shows=" + strconv.FormatBool(cfg.FilmsInShows)}, cfg.Args)
	output, err := gentleCommand(ctx, binary, args...).CombinedOutput()
	if writeErr := os.WriteFile(dumps+".log", output, 0o600); writeErr != nil {
		return writeErr
	}
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(output, 5))
	}
	return nil
}

// oneSided lists what could not be compared on any seed.
func (p *ParityResults) oneSided() string {
	all := &DumpDiff{OneSided: make(map[string]int)}
	for _, r := range p.Seeds {
		for name, count := range r.Diff.OneSided {
			all.oneSided(name, count)
		}
	}
	return all.formatNotes()
}

// racing adds up the rows that depend on which worker was first. In a single
// seed a difference is chance. One in most of them is the change's doing.
func (p *ParityResults) racing() string {
	sums, more := make(map[string][2]int), make(map[string][2]int)
	for _, r := range p.Seeds {
		for table, rows := range r.Diff.Racing {
			sum, seeds := sums[table], more[table]
			sum[0], sum[1] = sum[0]+rows.Base, sum[1]+rows.Head
			switch {
			case rows.Base > rows.Head:
				seeds[0]++
			case rows.Head > rows.Base:
				seeds[1]++
			}
			sums[table], more[table] = sum, seeds
		}
	}
	var b strings.Builder
	for _, table := range slices.Sorted(maps.Keys(sums)) {
		fmt.Fprintf(&b, "- `%s`, %s: %d in base, %d in head. More in base on %d seeds, in head on %d\n",
			table, dumpRacingRows[table], sums[table][0], sums[table][1], more[table][0], more[table][1])
	}
	if b.Len() == 0 {
		return ""
	}
	return "\nCounted, not compared, because two workers race for them. If one side has more on most seeds, the change did that:\n" + b.String()
}

// Format renders the results as Markdown.
func (p *ParityResults) Format() string {
	var b strings.Builder
	same, retried, pieced, unstable := 0, 0, 0, 0
	for _, r := range p.Seeds {
		if r.Same && r.Pieced == r.Matched {
			pieced++
		}
		if r.Same {
			same++
			if r.Tries > 1 {
				retried++
			}
		}
		switch {
		case r.Unstable:
			unstable++
			fmt.Fprintf(&b, "\nSeed %d is inconclusive: the base differs from itself in the same tables, %s.\n", r.Seed, r.Diff.tableNames())
		case !r.Same:
			fmt.Fprintf(&b, "\n### Seed %d differs in %d tries\n\n%s", r.Seed, r.Tries, r.Format(10))
		case r.Tries > 1:
			fmt.Fprintf(&b, "\nSeed %d agreed only on try %d. The first runs differed in %s.\n", r.Seed, r.Tries, r.Diff.tableNames())
		}
	}
	summary := fmt.Sprintf("%d of %d random libraries gave the same catalog in every round, %d of them only when they ran again. %d differ, %d are inconclusive.\n",
		same, len(p.Seeds), retried, len(p.Seeds)-same-unstable, unstable)
	if pieced > 0 {
		summary += fmt.Sprintf("%d of them matched only table by table: each table after each round is what some base run gave, but no base run is the same throughout.\n", pieced)
	}
	if retried+unstable > 0 {
		summary += "Compare the number that ran again or are inconclusive with base against base: a mistake that shows only now and then looks like this.\n"
	}
	return p.builds.String() + "\n" + summary + p.oneSided() + p.racing() + b.String()
}
