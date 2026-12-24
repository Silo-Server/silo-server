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
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, name).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user) })

	started := time.Now().Add(-time.Hour)
	transfer := func(userID int, bytes int64, role streamtelemetry.Role) streamtelemetry.GlobalTransferView {
		return streamtelemetry.GlobalTransferView{
			Publisher: streamtelemetry.PublisherRef{PublisherID: name, NodeID: "node"},
			TransferView: streamtelemetry.TransferView{
				ID: "user\x00" + strconv.Itoa(userID) + "\x00file\x00" + string(role), Subject: streamtelemetry.UserSubject(userID),
				MediaFileID: 7, Pattern: "/api/v2/direct-download", Role: role,
				StartedAt: started, BytesAccepted: bytes, RequestCount: 1, OpenObservations: 1, LastByteAccepted: time.Now(),
			},
		}
	}
	r := NewRecorder(pool, nil)
	record := func(transfers ...streamtelemetry.GlobalTransferView) {
		t.Helper()
		if err := r.record(ctx, transfers); err != nil {
			t.Fatal(err)
		}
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

	record(transfer(user, 250, viewer))
	record(transfer(user, 200, viewer))
	expect("counts are cumulative, and an older view lowers none", 1, 1, 250)

	// Telemetry forgot the first transfer, and the next one passed its count
	// before a round saw it. A deleted account must not stop that round.
	started = started.Add(30 * time.Minute)
	record(transfer(1<<30, 5, viewer), transfer(user, 400, viewer))
	expect("the same file downloaded again is a new transfer", 2, 2, 650)

	record()
	expect("a transfer missing for a moment stays open", 2, 2, 650)

	unseen := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE media_transfers SET seen_at = now() - interval '3 minutes' WHERE user_id = $1`, user); err != nil {
			t.Fatal(err)
		}
		record()
	}
	unseen()
	expect("transfers gone from the view close", 2, 0, 650)

	record(transfer(user, 500, viewer))
	expect("a transfer back after an outage continues its row", 2, 1, 750)

	store := NewStore(pool)
	list := func(q Query) int {
		t.Helper()
		got, err := store.List(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if all, active, other := list(Query{UserID: user, Limit: 10}), list(Query{UserID: user, Active: true, Limit: 10}),
		list(Query{UserID: 1 << 30, Limit: 10}); all != 2 || active != 1 || other != 0 {
		t.Fatalf("list: %d all, %d active, %d of another account; want 2, 1, 0", all, active, other)
	}
}
