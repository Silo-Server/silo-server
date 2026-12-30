package scanner

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/naming"
)

func TestIdentityEvidenceEqualIgnoresOnlyLayout(t *testing.T) {
	const stored = `{"title": "A \" , B", "reasons": []}`
	for _, tc := range []struct {
		name, produced string
		want           bool
	}{
		{"spacing", `{"title":"A \" , B","reasons":[]}`, true},
		{"key order", `{"reasons":[],"title":"A \" , B"}`, true},
		{"space inside a string", `{"title":"A \" ,B","reasons":[]}`, false},
		{"missing key", `{"title":"A \" , B"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := identityEvidenceEqual([]byte(stored), []byte(tc.produced)); got != tc.want {
				t.Errorf("equal = %t, want %t", got, tc.want)
			}
		})
	}
}

// Every unchanged file of a rescan compares its evidence, so the text naming
// writes has to match what PostgreSQL returns without parsing either.
func TestIdentityEvidenceKeepsStoredLayoutDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for libraryType, path := range map[string]string{
		"movies":  `/m/L'été <1> & "Son" \ Co (2001)/L'été 1 & Son (2001) 1080p.mkv`,
		"tvshows": `/m/L'été <1> & "Son" (2001)/Season 01/L'été - S01E01.mkv`,
	} {
		t.Run(libraryType, func(t *testing.T) {
			assignment := naming.NewRootInference(libraryType, "/m").Add(path)
			produced := naming.InferGroupIdentity(path, libraryType, assignment).EvidenceJSON
			var stored []byte
			if err := pool.QueryRow(t.Context(), `SELECT $1::jsonb`, produced).Scan(&stored); err != nil {
				t.Fatalf("store evidence: %v", err)
			}
			equal := false
			allocs := testing.AllocsPerRun(10, func() { equal = identityEvidenceEqual(stored, produced) })
			if !equal || allocs != 0 {
				t.Errorf("equal = %t with %.0f allocations, want true with none\nstored   %s\nproduced %s", equal, allocs, stored, produced)
			}
		})
	}
}
