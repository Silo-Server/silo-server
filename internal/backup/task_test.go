package backup

import (
	"testing"
	"time"
)

// TestAnyTimeCutoffCoversEveryBackupTime: on the night Antarctica/Troll moves
// from +00 to +02, the 04:00 slot comes 22 hours after the previous night's,
// so that slot must not count as covering tonight when backup.time can't be
// read; the readable path would back up.
func TestAnyTimeCutoffCoversEveryBackupTime(t *testing.T) {
	troll, err := time.LoadLocation("Antarctica/Troll")
	if err != nil {
		t.Skipf("time zone data: %v", err)
	}
	now := time.Date(2026, 3, 29, 4, 0, 30, 0, troll)
	previous := nightlySlot(now, "04:00", troll).AddDate(0, 0, -1)
	if cutoff := anyTimeCutoff(now, troll); previous.After(cutoff) {
		t.Fatalf("anyTimeCutoff(%v) = %v; the previous night's slot %v must not cover tonight", now, cutoff, previous)
	}
}
