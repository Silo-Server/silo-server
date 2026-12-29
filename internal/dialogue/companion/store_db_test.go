package companion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/migrations"
)

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.RunMigrations(t.Context(), pool, migrations.FS, "sql"); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	return pool
}

// fixture is the store under test and the rows its keys point at: one media
// file, and one series with a season and an episode.
type fixture struct {
	pool    *pgxpool.Pool
	store   *Store
	file    int
	episode string
	season  string
	tags    int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := openTestPool(t)
	sfx := strconv.FormatInt(time.Now().UnixNano(), 36)
	f := &fixture{pool: pool, store: NewStore(pool), episode: "companion-episode-" + sfx, season: "companion-season-" + sfx}
	series := "companion-series-" + sfx
	var folder int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name) VALUES ('series', $1) RETURNING id`, "companion-"+sfx).Scan(&folder); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	t.Cleanup(func() {
		for _, stmt := range []struct {
			query string
			arg   any
		}{
			{`DELETE FROM media_items WHERE content_id = $1`, series},
			{`DELETE FROM media_files WHERE media_folder_id = $1`, folder},
			{`DELETE FROM media_folders WHERE id = $1`, folder},
		} {
			if _, err := pool.Exec(context.Background(), stmt.query, stmt.arg); err != nil {
				t.Errorf("clean companion fixture: %v", err)
			}
		}
	})
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_files (media_folder_id, file_path) VALUES ($1, $2) RETURNING id`,
		folder, "/companion-"+sfx+"/e1.mkv").Scan(&f.file); err != nil {
		t.Fatalf("seed media file: %v", err)
	}
	f.exec(t, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Companion')`, series)
	f.exec(t, `INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1)`, f.season, series)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number) VALUES ($1, $2, $3, 1, 1)`,
		f.episode, series, f.season)
	return f
}

// tag returns a name no other case of the fixture uses, for a language and a
// source key, so each case has its own rows.
func (f *fixture) tag() string {
	f.tags++
	return "t" + strconv.Itoa(f.tags)
}

func (f *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// shape is a key of each of the four kinds of claimed row, built under one tag.
type shape struct {
	name string
	key  func(tag, fingerprint string) Key
}

func (f *fixture) shapes() []shape {
	return []shape{
		{"digest", func(tag, fp string) Key {
			return DigestKey{MediaFileID: f.file, Language: tag, Fingerprint: fp}
		}},
		{"previously", func(tag, fp string) Key {
			return RecapKey{Kind: KindPreviously, EpisodeID: f.episode, Language: tag, SourceKey: tag, Fingerprint: fp}
		}},
		{"last_season", func(tag, fp string) Key {
			return RecapKey{Kind: KindLastSeason, SeasonID: f.season, Language: tag, SourceKey: tag, Fingerprint: fp}
		}},
		{"so_far", func(tag, fp string) Key { return f.soFar(tag, 120, fp) }},
	}
}

func (f *fixture) soFar(tag string, point int, fingerprint string) RecapKey {
	return RecapKey{Kind: KindSoFar, MediaFileID: f.file, PointSeconds: point, Language: tag, SourceKey: tag, Fingerprint: fingerprint}
}

func (f *fixture) claim(t *testing.T, key Key, node string) (*Claim, bool) {
	t.Helper()
	c, ok, err := f.store.Claim(t.Context(), key, node)
	if err != nil {
		t.Fatalf("Claim(%s): %v", node, err)
	}
	return c, ok
}

func (f *fixture) mustClaim(t *testing.T, key Key, node string) *Claim {
	t.Helper()
	c, ok := f.claim(t, key, node)
	if !ok {
		t.Fatalf("%s could not claim %+v", node, key)
	}
	return c
}

func (f *fixture) read(t *testing.T, key Key) Row {
	t.Helper()
	row, err := f.store.Read(t.Context(), key)
	if err != nil {
		t.Fatalf("Read(%+v): %v", key, err)
	}
	return row
}

func complete(t *testing.T, c *Claim, fingerprint, payload string) bool {
	t.Helper()
	ok, err := c.Complete(t.Context(), Result{Fingerprint: fingerprint, Payload: json.RawMessage(payload), Model: "m"})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	return ok
}

func fail(t *testing.T, c *Claim) bool {
	t.Helper()
	ok, err := c.Fail(t.Context(), errors.New("provider refused"))
	if err != nil {
		t.Fatalf("Fail: %v", err)
	}
	return ok
}

func renew(t *testing.T, c *Claim) bool {
	t.Helper()
	ok, err := c.Renew(t.Context())
	if err != nil {
		t.Fatalf("Renew: %v", err)
	}
	return ok
}

// expireLease ends the lease of the "so far" recaps written under tag.
func (f *fixture) expireLease(t *testing.T, tag string) {
	t.Helper()
	f.exec(t, `UPDATE dialogue_recaps SET claim_expires_at = now() - interval '1 minute' WHERE source_key = $1`, tag)
}

func (f *fixture) twoClaimersOneKeyOneWins(t *testing.T) {
	for _, s := range f.shapes() {
		t.Run(s.name, func(t *testing.T) {
			key := s.key(f.tag(), "")
			f.mustClaim(t, key, "n1")
			if _, ok := f.claim(t, key, "n2"); ok {
				t.Fatal("n2 claimed a key n1 holds")
			}
		})
	}
}

func (f *fixture) changedFingerprintReadsNotStarted(t *testing.T) {
	for _, s := range f.shapes() {
		t.Run(s.name, func(t *testing.T) {
			tag := f.tag()
			c := f.mustClaim(t, s.key(tag, ""), "n1")
			if got := f.read(t, s.key(tag, "")).State; got != StateWriting {
				t.Fatalf("a claimed key reads %s, want writing", got)
			}
			if !complete(t, c, "fp1", `["one"]`) {
				t.Fatal("n1 could not complete its claim")
			}
			row := f.read(t, s.key(tag, "fp1"))
			if row.State != StateComplete || string(row.Payload) != `["one"]` || row.Model != "m" {
				t.Fatalf("read = %+v, want the complete row with its payload and model", row)
			}
			for _, fp := range []string{"fp2", ""} {
				if got := f.read(t, s.key(tag, fp)).State; got != StateNotStarted {
					t.Errorf("read with fingerprint %q = %s, want not_started", fp, got)
				}
			}
			if _, ok := f.claim(t, s.key(tag, "fp1"), "n2"); ok {
				t.Fatal("n2 claimed a complete row whose inputs did not change")
			}
			if _, ok := f.claim(t, s.key(tag, "fp2"), "n2"); !ok {
				t.Fatal("n2 could not claim a complete row whose inputs changed")
			}
		})
	}
}

func (f *fixture) expiredLeaseIsTakenOverAndTheOldHolderFenced(t *testing.T) {
	tag := f.tag()
	key := f.soFar(tag, 120, "")
	a := f.mustClaim(t, key, "n1")

	// A renewal pushes the lease out to a full ClaimLease.
	f.exec(t, `UPDATE dialogue_recaps SET claim_expires_at = now() + interval '5 seconds' WHERE source_key = $1`, tag)
	if !renew(t, a) {
		t.Fatal("n1 could not renew its own live claim")
	}
	var left float64
	if err := f.pool.QueryRow(t.Context(), `SELECT extract(epoch FROM claim_expires_at - now())::float8 FROM dialogue_recaps WHERE source_key = $1`, tag).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left < ClaimLease.Seconds()/2 {
		t.Fatalf("the lease ends in %.0f s after a renewal, want about %.0f", left, ClaimLease.Seconds())
	}

	f.expireLease(t, tag)
	if got := f.read(t, key).State; got != StateNotStarted {
		t.Fatalf("a key whose lease ended reads %s, want not_started", got)
	}
	b := f.mustClaim(t, key, "n2")
	if renew(t, a) {
		t.Error("the old holder renewed a lease another run took")
	}
	if complete(t, a, "fp-a", `["a"]`) {
		t.Error("the old holder completed a row another run holds")
	}
	if fail(t, a) {
		t.Error("the old holder failed a row another run holds")
	}
	if got := f.read(t, key).State; got != StateWriting {
		t.Fatalf("the new holder's row reads %s after the old holder's writes, want writing", got)
	}
	if !complete(t, b, "fp-b", `["b"]`) {
		t.Fatal("the new holder could not complete the row it took")
	}
}

func (f *fixture) failureStartsTheCooldown(t *testing.T) {
	tag := f.tag()
	key := f.soFar(tag, 150, "")
	a := f.mustClaim(t, key, "n1")
	if !fail(t, a) {
		t.Fatal("n1 could not fail its own claim")
	}
	row := f.read(t, key)
	if row.State != StateFailed || row.RetryIn > FailureCooldown || row.RetryIn < FailureCooldown-time.Minute {
		t.Fatalf("a failed row reads %s with %v left, want failed with about %v", row.State, row.RetryIn, FailureCooldown)
	}
	if _, ok := f.claim(t, key, "n2"); ok {
		t.Fatal("n2 claimed a failed row inside its cooldown")
	}

	f.exec(t, `UPDATE dialogue_recaps SET retry_after = now() - interval '1 minute' WHERE source_key = $1`, tag)
	if got := f.read(t, key).State; got != StateNotStarted {
		t.Fatalf("a failed row past its cooldown reads %s, want not_started", got)
	}
	f.mustClaim(t, key, "n2")
	var failures int
	if err := f.pool.QueryRow(t.Context(), `SELECT failure_count FROM dialogue_recaps WHERE source_key = $1`, tag).Scan(&failures); err != nil {
		t.Fatal(err)
	}
	if failures != 1 {
		t.Fatalf("failure_count after the next claim = %d, want 1 (a claim keeps it)", failures)
	}
}

func (f *fixture) releasedClaimIsClaimableAtOnce(t *testing.T) {
	key := f.soFar(f.tag(), 180, "")
	a := f.mustClaim(t, key, "n1")
	if err := a.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, key).State; got != StateNotStarted {
		t.Fatalf("a released key reads %s, want not_started", got)
	}
	f.mustClaim(t, key, "n2")
}

func (f *fixture) lateLoserWritesNothing(t *testing.T) {
	tag := f.tag()
	key := f.soFar(tag, 210, "")
	a := f.mustClaim(t, key, "n1")
	f.expireLease(t, tag)
	b := f.mustClaim(t, key, "n2")

	if err := a.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, key).State; got != StateWriting {
		t.Fatalf("the new holder's row reads %s after the old holder released, want writing", got)
	}
	if !complete(t, b, "fp-b", `["b"]`) {
		t.Fatal("the new holder could not complete the row it took")
	}
	if complete(t, a, "fp-a", `["a"]`) {
		t.Error("a late loser completed a row that was complete")
	}
	if fail(t, a) {
		t.Error("a late loser failed a row that was complete")
	}
	if row := f.read(t, f.soFar(tag, 210, "fp-b")); row.State != StateComplete || string(row.Payload) != `["b"]` {
		t.Fatalf("read = %+v, want the new holder's result untouched", row)
	}
}

func (f *fixture) nearestSoFarPointMatchesTheFingerprint(t *testing.T) {
	tag := f.tag()
	for _, w := range []struct {
		point       int
		fingerprint string
	}{{120, "F"}, {300, "F"}, {360, "G"}, {600, "F"}} {
		c := f.mustClaim(t, f.soFar(tag, w.point, ""), "n1")
		if !complete(t, c, w.fingerprint, fmt.Sprintf(`["p%d"]`, w.point)) {
			t.Fatalf("could not write the point at %d s", w.point)
		}
	}
	for _, c := range []struct {
		at          int
		fingerprint string
		want        int // 0: none
	}{
		{400, "F", 300}, // the latest point at or before 400 s with this fingerprint; 360 s is another's
		{300, "F", 300}, // a point at the playhead counts
		{700, "F", 600},
		{90, "F", 0}, // every point is later
		{400, "G", 360},
		{400, "H", 0},
	} {
		row, found, err := f.store.NearestSoFar(t.Context(), f.soFar(tag, c.at, c.fingerprint))
		if err != nil {
			t.Fatal(err)
		}
		if found != (c.want != 0) || (found && (row.PointSeconds != c.want || string(row.Payload) != fmt.Sprintf(`["p%d"]`, c.want))) {
			t.Errorf("nearest to %d s with fingerprint %s = %+v (found %t), want the point at %d s", c.at, c.fingerprint, row, found, c.want)
		}
	}
}

// TestRecapStoreClaimAndFenceDB pins the store's claim rules against Postgres:
// one run holds a key, a changed fingerprint reads as not started, a lease that
// ended is taken over and the old holder writes nothing, a failure starts the
// cooldown, a released claim is free at once, and the nearest "so far" point
// is the latest one at or before the playhead that matches the inputs.
func TestRecapStoreClaimAndFenceDB(t *testing.T) {
	f := newFixture(t)
	t.Run("two_claimers_one_key_one_wins", f.twoClaimersOneKeyOneWins)
	t.Run("a_changed_fingerprint_reads_not_started", f.changedFingerprintReadsNotStarted)
	t.Run("an_expired_lease_is_taken_over_and_the_old_holder_fenced", f.expiredLeaseIsTakenOverAndTheOldHolderFenced)
	t.Run("a_failure_starts_the_cooldown", f.failureStartsTheCooldown)
	t.Run("a_released_claim_is_claimable_at_once", f.releasedClaimIsClaimableAtOnce)
	t.Run("a_late_loser_writes_nothing", f.lateLoserWritesNothing)
	t.Run("the_nearest_so_far_point_matches_the_fingerprint", f.nearestSoFarPointMatchesTheFingerprint)
}

// recap writes a "so far" recap under a fresh tag and returns its key and what
// a reader of its inputs sees.
func (f *fixture) recap(t *testing.T, fingerprint string) (RecapKey, Row) {
	t.Helper()
	tag := f.tag()
	c := f.mustClaim(t, f.soFar(tag, 120, ""), "n1")
	if !complete(t, c, fingerprint, `["recap"]`) {
		t.Fatal("could not write the recap")
	}
	key := f.soFar(tag, 120, fingerprint)
	return key, f.read(t, key)
}

// rewrite writes the recap of key again from inputs that hash to fingerprint.
func (f *fixture) rewrite(t *testing.T, key RecapKey, fingerprint string) Row {
	t.Helper()
	key.Fingerprint = fingerprint
	c := f.mustClaim(t, key, "n1")
	if !complete(t, c, fingerprint, `["rewritten"]`) {
		t.Fatal("could not rewrite the recap")
	}
	return f.read(t, key)
}

// translationOf names the translation of the recap row into language.
func translationOf(row Row, language string) TranslationKey {
	return TranslationKey{RecapID: row.ID, Language: language, RecapRevision: row.Revision}
}

func (f *fixture) twoTranslationClaimersOneWins(t *testing.T) {
	_, row := f.recap(t, "A")
	key := translationOf(row, f.tag())
	f.mustClaim(t, key, "n1")
	if _, ok := f.claim(t, key, "n2"); ok {
		t.Fatal("n2 claimed a translation n1 holds")
	}
}

func (f *fixture) recapRewrittenInFlightRefusesItsTranslation(t *testing.T) {
	key, row := f.recap(t, "A")
	tr := translationOf(row, f.tag())
	c := f.mustClaim(t, tr, "n1")
	rewritten := f.rewrite(t, key, "B")
	if complete(t, c, "", `["traduit"]`) {
		t.Fatal("a translation completed after its recap was rewritten")
	}
	if err := c.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	tr = translationOf(rewritten, tr.Language)
	if !complete(t, f.mustClaim(t, tr, "n1"), "", `["retraduit"]`) {
		t.Fatal("could not write the translation of the rewritten recap")
	}
	if got := f.read(t, tr); got.State != StateComplete || string(got.Payload) != `["retraduit"]` {
		t.Fatalf("read = %+v, want the translation of the rewritten recap", got)
	}
}

func (f *fixture) rewriteBackDoesNotBringBackAnOldTranslation(t *testing.T) {
	key, row := f.recap(t, "A")
	tr := translationOf(row, f.tag())
	if !complete(t, f.mustClaim(t, tr, "n1"), "", `["traduit"]`) {
		t.Fatal("could not write the translation")
	}
	if got := f.read(t, tr); got.State != StateComplete || string(got.Payload) != `["traduit"]` {
		t.Fatalf("read = %+v, want the translation of the recap it was written for", got)
	}

	f.rewrite(t, key, "B")
	back := f.rewrite(t, key, "A")
	if back.Revision <= row.Revision {
		t.Fatalf("the recap's revision after two rewrites is %d, want above %d", back.Revision, row.Revision)
	}
	tr = translationOf(back, tr.Language)
	if got := f.read(t, tr).State; got != StateNotStarted {
		t.Fatalf("after a rewrite back to the first inputs the old translation reads %s, want not_started", got)
	}
	if !complete(t, f.mustClaim(t, tr, "n1"), "", `["retraduit"]`) {
		t.Fatal("could not write the translation of the rewritten recap")
	}
	if got := f.read(t, tr); got.State != StateComplete || string(got.Payload) != `["retraduit"]` {
		t.Fatalf("read = %+v, want the new translation", got)
	}
}

// TestRecapTranslationsFollowTheirRecapDB pins that a translation is claimed
// once, and is served or written only for the revision of the recap it
// translated: a recap rewritten while its translation is in flight refuses
// it, and a rewrite back to the first inputs does not revive an old one.
func TestRecapTranslationsFollowTheirRecapDB(t *testing.T) {
	f := newFixture(t)
	t.Run("two_claimers_one_wins", f.twoTranslationClaimersOneWins)
	t.Run("a_recap_rewritten_in_flight_refuses_its_translation", f.recapRewrittenInFlightRefusesItsTranslation)
	t.Run("a_rewrite_back_does_not_bring_back_an_old_translation", f.rewriteBackDoesNotBringBackAnOldTranslation)
}

// TestRecapCascadesUseAnIndexDB: a cascade finds a deleted episode's, season's
// or file's recaps by that column alone. Without an index it can use, removing
// a library reads every stored recap once per deleted row.
func TestRecapCascadesUseAnIndexDB(t *testing.T) {
	f := newFixture(t)
	conn, err := f.pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// An empty table is read whole whatever its indexes; this leaves the
	// planner a scan only when no index can answer.
	if _, err := tx.Exec(t.Context(), `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	for column, value := range map[string]string{"episode_id": "'e'", "season_id": "'s'", "media_file_id": "1"} {
		var plan []byte
		if err := tx.QueryRow(t.Context(), `EXPLAIN (FORMAT JSON) DELETE FROM dialogue_recaps WHERE `+column+` = `+value).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(plan), `"Seq Scan"`) {
			t.Errorf("a cascade on %s reads the whole table: %s", column, plan)
		}
	}
}
