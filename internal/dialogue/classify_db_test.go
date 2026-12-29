package dialogue

import (
	"cmp"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestClassifyAgreesWithClaimDB pins that a read and the store decide
// "missing" by one rule: a file a read sends to the build queue is a file
// Claim takes, and a file a read leaves alone is one Claim refuses. Each case
// seeds one row, asks classify, then asks the real Claim with the descriptor a
// build would claim with (the one a read finds). The server is at payload
// version 2, so rows at versions 1 and 3 cover a row an older and a newer
// server wrote.
func TestClassifyAgreesWithClaimDB(t *testing.T) {
	pool := openTestPool(t)
	store := &Store{pool: pool, version: classifyServerVersion}
	ctx := t.Context()
	cases := classifyCases()

	ids := seedMediaFiles(t, pool, len(cases))
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := ids[i]
			stored := fileIdentity(id)
			if tc.row != nil {
				version := cmp.Or(tc.row.version, classifyServerVersion)
				seedClassifyRow(t, pool, id, version, stored, tc.row.status, tc.row.source, tc.row.retryIn, tc.row.leaseIn)
			}
			current := stored
			if tc.fileChanged != nil {
				current = tc.fileChanged(stored)
			}

			rows, now, err := store.Status(ctx, []int{id}, describeLanguage)
			if err != nil {
				t.Fatal(err)
			}
			stateRow, found := rows[id]
			if got := classify(stateRow, found, now, current, tc.cur, classifyServerVersion); got != tc.want {
				t.Errorf("classify = %v, want %v", got, tc.want)
			}
			won, err := store.Claim(ctx, Key{MediaFileID: id, Language: describeLanguage}, "probe", current, tc.cur, stateRow.UpdatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if won != tc.claimWins {
				t.Errorf("Claim won = %v, want %v", won, tc.claimWins)
			}
		})
	}
}

// classifyRow is the row a case seeds.
type classifyRow struct {
	status string
	source Source
	// version is the row's payload version; 0 is the server's own.
	version int
	// retryIn and leaseIn are seconds from the database's now(); nil is NULL.
	retryIn, leaseIn *float64
}

// classifyCase is one row, the file as a read finds it, and what both
// deciders must say.
type classifyCase struct {
	name string
	row  *classifyRow
	// fileChanged is the file as a read finds it.
	fileChanged func(Identity) Identity
	cur         Source
	want        fileState
	// claimWins is what the claim statement's clauses say, stated here
	// from the "missing" rule and not computed from classify.
	claimWins bool
}

// classifyServerVersion is the payload version of the store the cases run on.
const classifyServerVersion = 2

// classifyCases lists the rows at versions 1 and 3 beside the server's own.
func classifyCases() []classifyCase {
	embedded := SourceRef{Kind: KindEmbedded, StreamIndex: 0, ContainerTrackID: "1", Codec: "subrip"}
	sidecar := SourceRef{Kind: KindSidecar, Path: "/m/e1.en.srt", Size: 10, ModifiedAt: 5}
	chosen := Source{Chosen: &embedded}
	otherChosen := Source{Chosen: &sidecar}
	allFailed := Source{Skipped: []SourceRef{embedded}}
	newSourceAfterFailure := Source{Chosen: &sidecar, Skipped: []SourceRef{embedded}}
	in := func(seconds float64) *float64 { return &seconds }
	return []classifyCase{
		{name: "no row", cur: chosen, want: stateMissing, claimWins: true},
		{name: "complete and unchanged", row: &classifyRow{status: "complete", source: chosen}, cur: chosen, want: stateReady},
		{
			name: "complete, file hash changed", row: &classifyRow{status: "complete", source: chosen}, cur: chosen, want: stateMissing, claimWins: true,
			fileChanged: func(i Identity) Identity { i.FileHash += "x"; return i },
		},
		{
			name: "complete, file size changed", row: &classifyRow{status: "complete", source: chosen}, cur: chosen, want: stateMissing, claimWins: true,
			fileChanged: func(i Identity) Identity { i.FileSize++; return i },
		},
		{
			name: "complete, duration changed", row: &classifyRow{status: "complete", source: chosen}, cur: chosen, want: stateMissing, claimWins: true,
			fileChanged: func(i Identity) Identity { i.DurationSeconds++; return i },
		},
		{name: "complete, source changed", row: &classifyRow{status: "complete", source: chosen}, cur: otherChosen, want: stateMissing, claimWins: true},
		{name: "failed, backing off", row: &classifyRow{status: "failed", source: allFailed, retryIn: in(3600)}, cur: allFailed, want: stateFailed},
		{name: "failed, backoff over", row: &classifyRow{status: "failed", source: allFailed, retryIn: in(-1)}, cur: allFailed, want: stateMissing, claimWins: true},
		{
			name: "failed, backing off, a new source ranks first", row: &classifyRow{status: "failed", source: allFailed, retryIn: in(3600)},
			cur: newSourceAfterFailure, want: stateMissing, claimWins: true,
		},
		{
			name: "failed, backing off, file changed", row: &classifyRow{status: "failed", source: allFailed, retryIn: in(3600)}, cur: allFailed,
			fileChanged: func(i Identity) Identity { i.FileSize++; return i }, want: stateMissing, claimWins: true,
		},
		{name: "building under a live lease", row: &classifyRow{status: "building", source: chosen, leaseIn: in(300)}, cur: chosen, want: statePreparing},
		{name: "building, lease expired", row: &classifyRow{status: "building", source: chosen, leaseIn: in(-1)}, cur: chosen, want: stateMissing, claimWins: true},
		{
			name: "building under a live lease, file changed", row: &classifyRow{status: "building", source: chosen, leaseIn: in(300)}, cur: chosen,
			fileChanged: func(i Identity) Identity { i.DurationSeconds++; return i }, want: stateMissing, claimWins: true,
		},

		// A row an older server wrote is rebuilt, except under a live lease.
		{name: "older, complete", row: &classifyRow{status: "complete", version: 1, source: chosen}, cur: chosen, want: stateMissing, claimWins: true},
		{name: "older, complete, source changed", row: &classifyRow{status: "complete", version: 1, source: chosen}, cur: otherChosen, want: stateMissing, claimWins: true},
		{name: "older, failed, backing off", row: &classifyRow{status: "failed", version: 1, source: allFailed, retryIn: in(3600)}, cur: allFailed, want: stateMissing, claimWins: true},
		{name: "older, failed, backoff over", row: &classifyRow{status: "failed", version: 1, source: allFailed, retryIn: in(-1)}, cur: allFailed, want: stateMissing, claimWins: true},
		{name: "older, building under a live lease", row: &classifyRow{status: "building", version: 1, source: chosen, leaseIn: in(300)}, cur: chosen, want: statePreparing},
		{name: "older, building, lease expired", row: &classifyRow{status: "building", version: 1, source: chosen, leaseIn: in(-1)}, cur: chosen, want: stateMissing, claimWins: true},
		{
			name: "older, building under a live lease, source changed", row: &classifyRow{status: "building", version: 1, source: chosen, leaseIn: in(300)}, cur: otherChosen,
			want: stateMissing, claimWins: true,
		},
		{
			name: "older, building under a live lease, file changed", row: &classifyRow{status: "building", version: 1, source: chosen, leaseIn: in(300)}, cur: chosen,
			fileChanged: func(i Identity) Identity { i.FileSize++; return i }, want: stateMissing, claimWins: true,
		},

		// A row a newer server wrote is never claimed and counts failed, whatever its state.
		{name: "newer, complete", row: &classifyRow{status: "complete", version: 3, source: chosen}, cur: chosen, want: stateFailed},
		{name: "newer, complete, source changed", row: &classifyRow{status: "complete", version: 3, source: chosen}, cur: otherChosen, want: stateFailed},
		{
			name: "newer, complete, file changed", row: &classifyRow{status: "complete", version: 3, source: chosen}, cur: chosen,
			fileChanged: func(i Identity) Identity { i.FileHash += "x"; return i }, want: stateFailed,
		},
		{name: "newer, failed, backing off", row: &classifyRow{status: "failed", version: 3, source: allFailed, retryIn: in(3600)}, cur: allFailed, want: stateFailed},
		{name: "newer, failed, backoff over", row: &classifyRow{status: "failed", version: 3, source: allFailed, retryIn: in(-1)}, cur: allFailed, want: stateFailed},
		{name: "newer, building under a live lease", row: &classifyRow{status: "building", version: 3, source: chosen, leaseIn: in(300)}, cur: chosen, want: stateFailed},
		{name: "newer, building, lease expired", row: &classifyRow{status: "building", version: 3, source: chosen, leaseIn: in(-1)}, cur: chosen, want: stateFailed},
		{
			name: "newer, building under a live lease, source changed", row: &classifyRow{status: "building", version: 3, source: chosen, leaseIn: in(300)}, cur: otherChosen,
			want: stateFailed,
		},
	}
}

// seedClassifyRow inserts one dialogue_transcripts row in the given state.
func seedClassifyRow(t *testing.T, pool *pgxpool.Pool, id, version int, ident Identity, status string, src Source, retryIn, leaseIn *float64) {
	t.Helper()
	var payload []byte
	var cues *int
	if status == "complete" {
		payload = []byte("x")
		n := 1
		cues = &n
	}
	_, err := pool.Exec(t.Context(), `
		INSERT INTO dialogue_transcripts
		       (media_file_id, language, status, payload_version, file_hash, file_size, duration_seconds, source,
		        cue_count, payload, failure_count, retry_after, claimed_by, claim_expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11,
		        CASE WHEN $12::float8 IS NULL THEN NULL ELSE now() + make_interval(secs => $12::float8) END,
		        CASE WHEN $3 = 'building' THEN 'other-node' END,
		        CASE WHEN $13::float8 IS NULL THEN NULL ELSE now() + make_interval(secs => $13::float8) END)`,
		id, describeLanguage, status, version, ident.FileHash, ident.FileSize, ident.DurationSeconds, marshalSource(src),
		cues, payload, map[bool]int{true: 1, false: 0}[status == "failed"], retryIn, leaseIn)
	if err != nil {
		t.Fatalf("seed %s row: %v", status, err)
	}
}
