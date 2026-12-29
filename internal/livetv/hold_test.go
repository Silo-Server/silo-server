package livetv

import (
	"testing"
	"time"
)

// The lineup gate holds a refresh that would mark absent more than half the
// present channels, and at least HoldMinAbsent of them; exactly half, or
// fewer than HoldMinAbsent, is applied.
func TestShouldHoldLineupAtItsBounds(t *testing.T) {
	for _, c := range []struct {
		present, absent int
		held            bool
	}{
		{100, 50, false}, {100, 51, true}, {99, 50, true}, {60, 31, false}, {49, 49, false}, {200, 200, true}, {0, 0, false},
	} {
		if got := ShouldHoldLineup(c.present, c.absent); got != c.held {
			t.Errorf("ShouldHoldLineup(%d present, %d absent) = %t, want %t", c.present, c.absent, got, c.held)
		}
	}
}

// The guide gate holds a document with fewer than half the channels, or
// fewer than half the programs, of the published one, once that one had
// HoldMinGuideChannels channels or HoldMinGuidePrograms programs.
func TestShouldHoldGuideAtItsBounds(t *testing.T) {
	for _, c := range []struct {
		lastChannels, channels, lastPrograms, programs int
		held                                           bool
	}{
		{20, 10, 0, 0, false}, {20, 9, 0, 0, true}, {19, 1, 0, 0, false},
		{0, 0, 1000, 500, false}, {0, 0, 1000, 499, true}, {0, 0, 999, 0, false},
		{30, 30, 1200, 0, true}, {30, 15, 1200, 600, false},
	} {
		if got := ShouldHoldGuide(c.lastChannels, c.channels, c.lastPrograms, c.programs); got != c.held {
			t.Errorf("ShouldHoldGuide(%d→%d channels, %d→%d programs) = %t, want %t", c.lastChannels, c.channels, c.lastPrograms,
				c.programs, got, c.held)
		}
	}
}

// A held lineup is rekeyed when none of the present channels is listed and
// as many new ones or more are.
func TestRekeyedNeedsEveryChannelGoneAndAsManyNew(t *testing.T) {
	for _, c := range []struct {
		present, absent, added int
		rekeyed                bool
	}{
		{200, 200, 250, true}, {200, 200, 200, true}, {200, 200, 199, false}, {200, 199, 300, false}, {200, 200, 0, false},
	} {
		if got := Rekeyed(c.present, c.absent, c.added); got != c.rekeyed {
			t.Errorf("Rekeyed(%d present, %d absent, %d new) = %t, want %t", c.present, c.absent, c.added, got, c.rekeyed)
		}
	}
}

// A hold starts at its first held refresh and keeps that start; it is
// reported then and on the first refresh of each day after.
func TestHoldStartKeepsTheFirstAndReportsDaily(t *testing.T) {
	start := time.Date(2026, 12, 1, 6, 0, 0, 123456789, time.UTC)
	since, report := HoldStart(SourceOK, nil, nil, start)
	if !since.Equal(start.Truncate(time.Microsecond)) || !report {
		t.Fatalf("a new hold: %s %t; want it started now and reported", since, report)
	}
	at := func(h time.Duration) *time.Time { v := since.Add(h); return &v }
	for _, c := range []struct {
		last, now time.Duration
		report    bool
	}{
		{0, 12 * time.Hour, false}, {12 * time.Hour, 24 * time.Hour, true}, {24 * time.Hour, 30 * time.Hour, false},
		{30 * time.Hour, 72 * time.Hour, true},
	} {
		got, report := HoldStart(SourceHeld, &since, at(c.last), *at(c.now))
		if !got.Equal(since) || report != c.report {
			t.Errorf("held %s, last at %s, read at %s: %s %t; want %s %t", since, c.last, c.now, got, report, since, c.report)
		}
	}
	// A failed refresh between ends the hold: the next one starts anew.
	if got, report := HoldStart(SourceFailed, &since, at(time.Hour), *at(48 * time.Hour)); !got.Equal(*at(48 * time.Hour)) || !report {
		t.Errorf("after a failure: %s %t; want a new hold", got, report)
	}
}
