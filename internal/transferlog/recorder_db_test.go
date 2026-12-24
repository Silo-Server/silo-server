package transferlog

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
)

// The record is what an administrator holds an account to, so bytes must be
// neither counted twice nor lost when telemetry repeats, resets or drops a
// transfer.
func TestRecordAccountsForEveryByteOnceDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	name := "transferlog-" + uuid.NewString()
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(email,role) VALUES($1,'user') RETURNING id`, name+"@example.test").Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user) })

	started := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	transfer := func(userID int, bytes int64, role streamtelemetry.Role) streamtelemetry.TransferView {
		return streamtelemetry.TransferView{
			ID: "user\x00" + strconv.Itoa(userID) + "\x00file\x00" + string(role), Subject: streamtelemetry.UserSubject(userID),
			MediaFileID: 7, Pattern: "/api/v2/direct-download", Role: role,
			StartedAt: started, BytesAccepted: bytes, RequestCount: 1, OpenObservations: 1, LastByteAccepted: started,
		}
	}
	r := NewRecorder(pool, nil)
	sequence := uint64(1)
	recordAt := func(at uint64, publisher string, transfers ...streamtelemetry.TransferView) {
		t.Helper()
		if err := r.Flush(ctx, streamtelemetry.Snapshot{PublisherID: publisher, NodeID: "node", Sequence: at, Transfers: transfers}); err != nil {
			t.Fatal(err)
		}
	}
	record := func(transfers ...streamtelemetry.TransferView) {
		t.Helper()
		sequence++
		recordAt(sequence, name, transfers...)
	}
	expect := func(step string, rows, live int, bytes int64) {
		t.Helper()
		var gotRows, gotLive int
		var gotBytes int64
		if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE ended_at IS NULL), COALESCE(sum(bytes_sent), 0)
			FROM media_transfers WHERE user_id = $1`, user).Scan(&gotRows, &gotLive, &gotBytes); err != nil {
			t.Fatal(err)
		}
		if gotRows != rows || gotLive != live || gotBytes != bytes {
			t.Fatalf("%s: got %d rows, %d live, %d bytes; want %d, %d, %d", step, gotRows, gotLive, gotBytes, rows, live, bytes)
		}
	}
	const viewer = streamtelemetry.RoleViewerEgress

	record(transfer(user, 100, viewer), transfer(user, 100, streamtelemetry.RoleInternalRelay))
	expect("a relay hop is not the viewer's traffic", 1, 1, 100)

	// Its last request ended after its last byte, so only the snapshot's
	// number tells the finished state from an older view saved later.
	finished := transfer(user, 250, viewer)
	finished.OpenObservations = 0
	record(finished)
	// Another server saves the last snapshot this one published before its Flush.
	late := []streamtelemetry.GlobalTransferView{{TransferView: transfer(user, 250, viewer), Publisher: streamtelemetry.PublisherRef{PublisherID: name, NodeID: "node"}}}
	if err := r.save(ctx, late, map[streamtelemetry.PublisherRef]uint64{late[0].Publisher: sequence}); err != nil {
		t.Fatal(err)
	}
	// A Redis failover can pair a new snapshot number with older counts.
	record(transfer(user, 100, viewer))
	expect("counts are cumulative", 1, 1, 250)
	var open int
	if err := pool.QueryRow(ctx, `SELECT open_requests FROM media_transfers WHERE user_id = $1`, user).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if open != 0 {
		t.Fatalf("an older view restored %d open requests", open)
	}

	// Telemetry forgot the first transfer, and the next one passed its count
	// before a round saw it. Neither a deleted account nor a node's impossible
	// file ID may stop that round.
	started = started.Add(30 * time.Minute)
	broken := transfer(user, 5, viewer)
	broken.ID, broken.MediaFileID = "broken", 1<<40
	record(transfer(1<<30, 5, viewer), broken, transfer(user, 400, viewer))
	expect("the same file downloaded again is a new transfer", 2, 2, 650)

	keep := func() {
		t.Helper()
		if err := maintain(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	keep()
	expect("a transfer missing for a moment stays open", 2, 2, 650)

	// Nothing records any more, as after telemetry is turned off.
	if _, err := pool.Exec(ctx, `UPDATE media_transfers SET seen_at = now() - interval '3 minutes' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	keep()
	expect("abandoned transfers close", 2, 0, 650)

	record(transfer(user, 500, viewer))
	expect("a transfer back after an outage continues its row", 2, 1, 750)

	store := NewStore(pool)
	list := func(q Query) []Transfer {
		t.Helper()
		got, err := store.List(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := list(Query{UserID: user, Limit: 1})
	if len(first) != 1 || first[0].BytesSent != 500 {
		t.Fatalf("first page = %+v, want the newest transfer", first)
	}
	rest := list(Query{UserID: user, Limit: 5, After: Position{StartedAt: first[0].StartedAt, ID: first[0].ID}})
	if len(rest) != 1 || rest[0].BytesSent != 250 {
		t.Fatalf("second page = %+v, want the older transfer", rest)
	}
	// IDs outgrow an integer on a busy server.
	if past := list(Query{UserID: user, Limit: 5, After: Position{StartedAt: rest[0].StartedAt.Add(-time.Second), ID: 1 << 40}}); len(past) != 0 {
		t.Fatalf("page past the end = %+v", past)
	}
	if active, other := list(Query{UserID: user, Active: true, Limit: 5}), list(Query{UserID: 1 << 30, Limit: 5}); len(active) != 1 || len(other) != 0 {
		t.Fatalf("list: %d active, %d of another account; want 1, 0", len(active), len(other))
	}

	// A server that shares no telemetry sees only its own transfers, and must
	// save them however recently another server saved.
	other := streamtelemetry.PublisherRef{PublisherID: name + "-other", NodeID: "other"}
	mine := []streamtelemetry.GlobalTransferView{{TransferView: transfer(user, 70, viewer), Publisher: other}}
	if err := r.save(ctx, mine, map[streamtelemetry.PublisherRef]uint64{other: 1}); err != nil {
		t.Fatal(err)
	}
	expect("another server's own transfer", 3, 2, 820)

	if _, err := pool.Exec(ctx, `UPDATE media_transfers SET ended_at = now() - interval '91 days' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	keep()
	expect("old transfers go", 0, 0, 0)
}
