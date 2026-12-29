package userstore_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestMergeSectionOverrides pins the scoped-save merge, one row per branch. It
// catches a merge that drops a row the save neither lists nor names, keeps a
// row it should drop, lets a write shadow a kept row's id, or lets a page pass
// 500 entries.
func TestMergeSectionOverrides(t *testing.T) {
	kept := userstore.SectionOverride{
		ID: "k", IsUserAdded: true, UserTitle: "Kept",
		CreatedAt: "2020-01-02T03:04:05Z", UpdatedAt: "2020-01-03T03:04:05Z",
	}
	adminEntry := userstore.SectionOverride{ID: "a1", SectionID: "sec-a", Hidden: true}
	profileBuilt := userstore.SectionOverride{ID: "p", IsUserAdded: true, UserTitle: "Built"}
	stored := []userstore.SectionOverride{kept, adminEntry, profileBuilt}

	adminWrite := func(id, sectionID string) userstore.SectionOverride {
		return userstore.SectionOverride{ID: id, SectionID: sectionID}
	}
	bulk := func(n int) []userstore.SectionOverride {
		rows := make([]userstore.SectionOverride, n)
		for i := range rows {
			rows[i] = userstore.SectionOverride{ID: fmt.Sprintf("bulk-%03d", i), IsUserAdded: true}
		}
		return rows
	}

	tests := []struct {
		name    string
		stored  []userstore.SectionOverride
		listed  []string
		writes  []userstore.SectionOverride
		want    []userstore.SectionOverride
		wantErr error
	}{
		{
			name:   "a: listed admin and profile-built rows, no writes, both dropped",
			stored: stored, listed: []string{"sec-a", "p"},
			want: []userstore.SectionOverride{kept},
		},
		{
			name:   "b: an admin write replaces the entry its section names",
			stored: stored, listed: []string{"sec-a"},
			writes: []userstore.SectionOverride{adminWrite("a2", "sec-a")},
			want:   []userstore.SectionOverride{kept, profileBuilt, adminWrite("a2", "sec-a")},
		},
		{
			name:   "c: present empty list keeps every entry unchanged",
			stored: stored, listed: []string{},
			want: []userstore.SectionOverride{kept, adminEntry, profileBuilt},
		},
		{
			name:   "d: a write reusing a kept entry's id is refused",
			stored: stored, listed: []string{},
			writes:  []userstore.SectionOverride{adminWrite("k", "sec-b")},
			wantErr: userstore.ErrSectionOverrideIDInUse,
		},
		{
			name:   "e: a result of 501 entries is refused",
			stored: bulk(500), listed: []string{},
			writes:  []userstore.SectionOverride{adminWrite("", "sec-new")},
			wantErr: userstore.ErrSectionOverrideLimit,
		},
		{
			name:   "e2: a result of exactly 500 entries is stored",
			stored: bulk(499), listed: []string{},
			writes: []userstore.SectionOverride{adminWrite("", "sec-new")},
			want:   append(bulk(499), adminWrite("", "sec-new")),
		},
		{
			name:   "f: no list replaces the whole page",
			stored: stored, listed: nil,
			writes: []userstore.SectionOverride{adminWrite("w1", "sec-1"), adminWrite("w2", "sec-2")},
			want:   []userstore.SectionOverride{adminWrite("w1", "sec-1"), adminWrite("w2", "sec-2")},
		},
		{
			name:   "g: an admin write drops the entry it names even when unlisted",
			stored: stored, listed: []string{},
			writes: []userstore.SectionOverride{adminWrite("a3", "sec-a")},
			want:   []userstore.SectionOverride{kept, profileBuilt, adminWrite("a3", "sec-a")},
		},
		{
			name:   "h: a profile-built write replaces the entry with its id, not refused",
			stored: stored, listed: []string{},
			writes: []userstore.SectionOverride{{ID: "p", IsUserAdded: true, UserTitle: "Renamed"}},
			want:   []userstore.SectionOverride{kept, adminEntry, {ID: "p", IsUserAdded: true, UserTitle: "Renamed"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := userstore.MergeSectionOverrides(tc.stored, tc.listed, tc.writes)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("MergeSectionOverrides error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if got != nil {
					t.Errorf("MergeSectionOverrides result = %+v, want nil with a refusal", got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("MergeSectionOverrides result = %+v, want %+v", got, tc.want)
			}
		})
	}
}
