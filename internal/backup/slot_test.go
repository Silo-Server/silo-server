package backup

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/Silo-Server/silo-server/internal/config"
)

// Every night gets one scheduled backup, also on the nights the clocks
// change: the first server to fire takes the night's backup, and another
// server firing later that night skips it. On the spring-forward night a
// backup.time in the skipped hour (02:30 in New York and Berlin, 00:30 in
// Havana, whose clocks change at midnight) doesn't exist; the previous
// night's slot still has to come out a calendar day earlier, not a day
// before tonight's moved slot (#4707).
func TestNightlySlotBacksUpEveryNightAcrossDaylightSaving(t *testing.T) {
	nights := [][2]time.Time{
		{time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC)},
		{time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)},
	}
	for _, zone := range []string{"America/New_York", "Europe/Berlin", "America/Havana"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatalf("load %s: %v", zone, err)
		}
		for _, at := range []string{"00:30", "01:30", "02:30", "03:30", "04:00"} {
			hour, minute, _ := config.ParseBackupTime(at)
			var last *time.Time
			for _, span := range nights {
				for day := span[0]; day.Before(span[1]); day = day.AddDate(0, 0, 1) {
					fire := triggerFires(day, hour, minute, loc).Add(30 * time.Second)
					slot, done := nightlySlotDone(fire, at, loc, last)
					if done {
						t.Errorf("%s %s: the run at %v skipped the night (slot %v, last %v)", zone, at, fire, slot, last)
						continue
					}
					last = &slot
					if _, done := nightlySlotDone(fire.Add(20*time.Minute), at, loc, last); !done {
						t.Errorf("%s %s: a second server at %v backed up the night again (slot %v)", zone, at, fire.Add(20*time.Minute), slot)
					}
				}
				last = nil
			}
		}
	}
}

// triggerFires is when the daily trigger fires for hour:minute on day's date,
// as taskmanager.WallClock computes it: time.Date's instant, or the clock jump
// when time.Date moves a skipped time back (New York's 02:30 to 01:30 EST,
// Havana's 00:30 to 23:30 the day before).
func triggerFires(day time.Time, hour, minute int, loc *time.Location) time.Time {
	at := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, loc)
	asked := time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, time.UTC)
	got := time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), 0, 0, time.UTC)
	if got.Before(asked) {
		_, jump := at.ZoneBounds()
		return jump
	}
	return at
}

// nightlySlotDone is the slot a run at now records and whether a backup
// already took that night, given the last recorded slot.
func nightlySlotDone(now time.Time, at string, loc *time.Location, last *time.Time) (time.Time, bool) {
	slot, prev := nightlySlot(now, at, loc)
	return slot, slotDone(last, prev)
}
