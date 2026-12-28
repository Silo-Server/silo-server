package transferlog

import (
	"context"
	"math"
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

	// A paused player leaves its transfer open without moving it. Rounds go on
	// saving it, or its row would close.
	stalled := transfer(user, 400, viewer)
	record(stalled)
	if _, err := pool.Exec(ctx, `UPDATE media_transfers SET seen_at = now() - interval '90 seconds' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	record(stalled)
	var fresh int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_transfers WHERE user_id = $1 AND seen_at > now() - interval '1 minute'`, user).Scan(&fresh); err != nil || fresh != 1 {
		t.Fatalf("%d of the open transfers were kept alive, %v; want 1", fresh, err)
	}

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

	// Telemetry keeps a finished transfer for minutes. Saving it again, on this
	// server or one that has not seen it yet, must not reopen its row.
	started = started.Add(-30 * time.Minute)
	finished = transfer(user, 250, viewer)
	finished.OpenObservations = 0
	if _, err := pool.Exec(ctx, `UPDATE media_transfers SET open_requests = 0 WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	record(finished)
	r = NewRecorder(pool, nil)
	record(finished)
	expect("a finished transfer stays closed", 2, 0, 650)
	started = started.Add(30 * time.Minute)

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

	// Watching a file sends it as fast as it plays; downloading it is over
	// sooner. A converted copy has another size, so its pace is unknown, even
	// after the copy is gone, unless the route only sends the library file.
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(name,type) VALUES($1,'movies') RETURNING id`, name).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder) })
	var film int
	if err := pool.QueryRow(ctx, `INSERT INTO media_files(media_folder_id,file_path,file_size,duration) VALUES($1,$2,7200000,7200) RETURNING id`, folder, "/"+name+".mkv").Scan(&film); err != nil {
		t.Fatal(err)
	}
	year := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	sent := func(route string, minutes int, bytes int64) {
		t.Helper()
		v := transfer(user, bytes, viewer)
		v.ID, v.MediaFileID, v.Pattern, v.OpenObservations = uuid.NewString(), film, route, 0
		v.StartedAt, v.LastByteAccepted = year, year.Add(time.Duration(minutes)*time.Minute)
		record(v)
	}
	paced := func(step string, pace float64, atPlaybackSpeed bool) {
		t.Helper()
		window := Query{UserID: user, From: year, To: year.AddDate(1, 0, 0), Limit: 5}
		got := list(window)
		if len(got) != 1 {
			t.Fatalf("%s: the window holds %d transfers, want 1", step, len(got))
		}
		if (got[0].Pace == nil) != (pace == 0) || got[0].Pace != nil && math.Abs(*got[0].Pace-pace) > 0.01 || got[0].AtPlaybackSpeed != atPlaybackSpeed {
			t.Fatalf("%s: got %+v, want pace %v and playback speed %v", step, got[0], pace, atPlaybackSpeed)
		}
		if whole := got[0].FileSize > 0 && got[0].BytesSent >= got[0].FileSize; (got[0].EndedAt != nil) != whole {
			t.Fatalf("%s: ended = %v with the whole file sent = %v", step, got[0].EndedAt, whole)
		}
		if window.AtPlaybackSpeed = true; len(list(window)) == 1 != atPlaybackSpeed {
			t.Fatalf("%s: the playback-speed filter disagrees with the row", step)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM media_transfers WHERE id = $1`, got[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	const direct, managed = "/api/v2/direct-download", "/api/v2/downloads/{id}/file"
	sent(direct, 60, 3_960_000)
	paced("streamed", 1.1, true)
	sent(managed, 6, 7_200_000)
	paced("downloaded", 20, false)
	if _, err := pool.Exec(ctx, `INSERT INTO downloads(id,user_id,media_file_id,content_id,format) VALUES($1,$2,$3,'','transcode')`, name, user, film); err != nil {
		t.Fatal(err)
	}
	sent(managed, 60, 3_960_000)
	if _, err := pool.Exec(ctx, `DELETE FROM downloads WHERE id = $1`, name); err != nil {
		t.Fatal(err)
	}
	paced("possibly a converted copy", 0, false)

	// A server that shares no telemetry sees only its own transfers, and must
	// save them however recently another server saved.
	other := streamtelemetry.PublisherRef{PublisherID: name + "-other", NodeID: "other"}
	mine := []streamtelemetry.GlobalTransferView{{TransferView: transfer(user, 70, viewer), Publisher: other}}
	if err := r.save(ctx, mine, map[streamtelemetry.PublisherRef]uint64{other: 1}); err != nil {
		t.Fatal(err)
	}
	expect("another server's own transfer", 3, 2, 820)

	// An account that floods the record loses its smallest finished rows, not
	// the ones that sent a file.
	for range 3 {
		sent(direct, 1, 1)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_transfers SET ended_at = now() WHERE user_id = $1 AND bytes_sent = 1`, user); err != nil {
		t.Fatal(err)
	}
	expect("flooded", 6, 2, 823)
	if err := trim(ctx, pool, 1); err != nil {
		t.Fatal(err)
	}
	expect("trimmed to one finished row", 3, 2, 820)

	if _, err := pool.Exec(ctx, `UPDATE media_transfers SET ended_at = now() - interval '91 days' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	keep()
	expect("old transfers go", 0, 0, 0)
}
