package api

import (
	"context"
	"errors"
	"testing"
)

type settingRow struct {
	value string
	err   error
}

func (r *settingRow) Get(context.Context, string) (string, error) { return r.value, r.err }

// TestStoredWatchCompanionEnabledFollowsTheRow: the consent check sees a save at
// once, a switch nobody has set is off, and a setting that cannot be read is an
// error and never on.
func TestStoredWatchCompanionEnabledFollowsTheRow(t *testing.T) {
	row := &settingRow{}
	enabled := storedWatchCompanionEnabled(row)
	for _, tc := range []struct {
		row     settingRow
		want    bool
		wantErr bool
	}{
		{settingRow{}, false, false},
		{settingRow{value: "true"}, true, false},
		{settingRow{value: "false"}, false, false},
		{settingRow{value: "maybe"}, false, true},
		{settingRow{value: "true", err: errors.New("no connection")}, false, true},
	} {
		*row = tc.row
		if got, err := enabled(t.Context()); got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("row %+v: enabled = %v, %v; want %v, error %v", tc.row, got, err, tc.want, tc.wantErr)
		}
	}
}
