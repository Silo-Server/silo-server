package epg

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// failWritesOn makes every write of a row of channelID fail until the test
// ends, the way a statement error or a lost connection would.
func (f *guideFixture) failWritesOn(channelID, origin string) {
	f.t.Helper()
	name := "epg_test_fail_" + f.sourceID[len("epg-"):len("epg-")+10]
	f.exec(`CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.channel_id = '` + channelID + `' AND NEW.origin = '` + origin + `' THEN
				RAISE EXCEPTION 'injected failure';
			END IF;
			RETURN NEW;
		END $$`)
	f.exec(`CREATE TRIGGER ` + name + ` BEFORE INSERT OR UPDATE ON tv_epg_programs FOR EACH ROW EXECUTE FUNCTION ` + name + `()`)
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS `+name+` ON tv_epg_programs`)
		_, _ = f.pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+name+`()`)
	})
}

// TestPublicationWaitsForAnotherWriterDB holds another publication's
// transaction open, the way one on another server would, while a publication
// of the same channel starts: it waits, and plans from what the other wrote,
// so the two never write the same time twice.
func TestPublicationWaitsForAnotherWriterDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	channel := f.channel("Race", "race.example")
	source := f.guideSource("race", "guide.xml")
	f.mapTo(channel, source, "race.example")
	next := f.now.Truncate(time.Hour).Add(time.Hour)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM tv_channels WHERE id = $1 FOR NO KEY UPDATE`, channel).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	theirs := programRow(keyed("race.example", "theirs", next, 60), source.ID, source.ConfigGeneration)
	theirs.ChannelID = channel
	if err := writeRows(ctx, tx, []row{theirs}, false); err != nil {
		t.Fatal(err)
	}
	published := make(chan error, 1)
	go func() {
		_, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration, programsOf(
			keyed("race.example", "p0", next.Add(-30*time.Minute), 60), keyed("race.example", "p1", next.Add(30*time.Minute), 60)))
		published <- err
	}()
	if waiting := f.waitBlockedBy(pid, published); !waiting {
		t.Error("the publication did not wait for the writer holding the channel")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-published; err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := f.rows(channel, f.now); len(got) != 2 || got[0].Title != "p0" || got[1].Title != "p1" {
		t.Errorf("rows %v; want the later publication's two alone", got)
	}
	f.noOverlaps(channel)
}

// waitBlockedBy reports whether some session ends up waiting on the
// session pid before done answers. A done answer is put back.
func (f *guideFixture) waitBlockedBy(pid int, done chan error) bool {
	f.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-done:
			done <- err
			return false
		case <-deadline:
			f.t.Fatal("neither waiting nor done")
		case <-time.After(5 * time.Millisecond):
		}
		if f.count(`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid) > 0 {
			return true
		}
	}
}

// TestAFailedPublicationLeavesNoHoleDB fails a batch while the first
// channel loses a show. A rollback must restore that show and send no cue.
func TestAFailedPublicationLeavesNoHoleDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	a, b := f.channel("Alpha", "a.example"), f.channel("Beta", "b.example")
	source := f.guideSource("partial", "guide.xml")
	f.mapTo(a, source, "a.example")
	f.mapTo(b, source, "b.example")
	hour := f.now.Truncate(time.Hour)
	// publish sends, for each key, hour-long programs one after the other
	// from the hour on air.
	publish := func(perKey map[string]int) error {
		var programs []livetv.GuideProgram
		for key, n := range perKey {
			for i := range n {
				programs = append(programs, keyed(key, fmt.Sprintf("%s %d", key, i), hour.Add(time.Duration(i)*time.Hour), 60))
			}
		}
		_, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration, programsOf(programs...))
		return err
	}
	if err := publish(map[string]int{"a.example": 3, "b.example": 1}); err != nil {
		t.Fatal(err)
	}
	f.changed = nil
	f.failWritesOn(b, "xmltv")
	// The second version drops a's third program and adds one to b, whose
	// write fails.
	if err := publish(map[string]int{"a.example": 2, "b.example": 2}); err == nil {
		t.Fatal("the injected failure did not fail the publication")
	}
	dropped := hour.Add(150 * time.Minute) // within a's third program
	if got := titles(f.rows(a, dropped))["a.example 2"]; got.Origin != "xmltv" || len(f.changed) != 0 {
		t.Errorf("failed batch left %v at the dropped program and sent %v", got, f.changed)
	}
	f.noOverlaps(a)
}
