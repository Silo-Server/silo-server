package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

type fakeProgramImageStorage struct{ status tv.ProgramImageStatus }

func (f *fakeProgramImageStorage) ProgramImageStatus(context.Context, tv.Settings) (tv.ProgramImageStatus, error) {
	return f.status, nil
}

// A write that would save pictures where they cannot be is refused, naming
// its member, before anything is stored; one that leaves those settings as
// they are is not checked.
func TestProgramImageSettingsAreRefusedWhereTheyCannotWork(t *testing.T) {
	refusedDir := fieldError(fieldProgramImageDir, "no")
	for name, c := range map[string]struct {
		stored map[string]string
		status tv.ProgramImageStatus
		patch  tv.SettingsPatch
		field  string
	}{
		"a bucket without one":    {patch: tv.SettingsPatch{ProgramImageStorage: new(tv.ProgramImagesInBucket)}, field: fieldProgramImageStorage},
		"a bucket":                {status: tv.ProgramImageStatus{BucketAvailable: true}, patch: tv.SettingsPatch{ProgramImageStorage: new(tv.ProgramImagesInBucket)}},
		"ahead on the server":     {patch: tv.SettingsPatch{ProgramImageSaving: new(tv.ProgramImagesAhead)}},
		"ahead to a bucket":       {stored: map[string]string{tv.SettingProgramImageStorage: "bucket"}, patch: tv.SettingsPatch{ProgramImageSaving: new(tv.ProgramImagesAhead)}, field: fieldProgramImageSaving},
		"a bucket while ahead":    {stored: map[string]string{tv.SettingProgramImageSaving: "ahead"}, status: tv.ProgramImageStatus{BucketAvailable: true}, patch: tv.SettingsPatch{ProgramImageStorage: new(tv.ProgramImagesInBucket)}, field: fieldProgramImageSaving},
		"a folder that is no use": {patch: tv.SettingsPatch{ProgramImageDir: new("/refused")}, field: fieldProgramImageDir},
		"a folder":                {patch: tv.SettingsPatch{ProgramImageDir: new("/pictures")}},
		"the environment's":       {status: tv.ProgramImageStatus{DirLocked: true}, patch: tv.SettingsPatch{ProgramImageDir: new("/pictures")}, field: fieldProgramImageDir},
		"the folder as it is":     {stored: map[string]string{tv.SettingProgramImageDir: "/refused"}, patch: tv.SettingsPatch{ProgramImageDir: new("/refused"), Enabled: new(true)}},
		"a limit too small":       {patch: tv.SettingsPatch{ProgramImageMaxBytes: new(int64(1))}, field: "program_image_max_bytes"},
	} {
		store := &tvSettingsMap{rows: c.stored}
		h := NewTVSettingsHandler(store)
		h.SetProgramImages(&fakeProgramImageStorage{c.status}, func(_ context.Context, dir string) error {
			if dir == "/refused" {
				return refusedDir
			}
			return nil
		})
		_, err := h.UpdateAdminTVSettings(t.Context(), c.patch, nil)
		refusal, refused := errors.AsType[*APIError](err)
		switch {
		case c.field == "" && err != nil:
			t.Errorf("%s: %v; want it saved", name, err)
		case c.field != "" && (!refused || refusal.Field != c.field || store.writes != 0):
			t.Errorf("%s: %v after %d writes; want %s refused", name, err, store.writes, c.field)
		}
	}
}

// Clearing is told to every server through the settings, and is no change to
// what an administrator set.
func TestClearingProgramImagesIsStoredForEveryServer(t *testing.T) {
	store := &tvSettingsMap{}
	h := NewTVSettingsHandler(store)
	told := 0
	h.SetSettingsWritten(func(context.Context) { told++ })
	if _, err := h.ClearTVProgramImages(t.Context()); err != nil {
		t.Fatal(err)
	}
	settings := tv.SettingsFromStored(store.rows)
	if settings.ProgramImagesClearedAt == 0 || told != 1 || len(store.rows) != 1 {
		t.Errorf("stored %v, told %d times; want the one row, and this server told", store.rows, told)
	}
}

// tvSettingsMap is a settings store in memory that counts its writes.
type tvSettingsMap struct {
	rows   map[string]string
	writes int
}

func (m *tvSettingsMap) GetAll(context.Context) (map[string]string, error) { return m.rows, nil }

func (m *tvSettingsMap) UpdateAtomic(_ context.Context, update func(map[string]string) (map[string]string, error)) error {
	values, err := update(m.rows)
	if err != nil {
		return err
	}
	if m.rows == nil {
		m.rows = map[string]string{}
	}
	for key, value := range values {
		m.rows[key] = value
		m.writes++
	}
	return nil
}
