package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepairing"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// pairingBinaryFake serves one open pairing and this replica's binary, which
// is the pairing's unless otherBuild.
type pairingBinaryFake struct {
	NodePairingService
	pairing    nodepool.Pairing
	binary     string
	otherBuild bool
}

func (f *pairingBinaryFake) Get(_ context.Context, id string) (*nodepool.Pairing, error) {
	if id != f.pairing.ID {
		return nil, nodepool.ErrPairingNotFound
	}
	p := f.pairing
	return &p, nil
}

func (f *pairingBinaryFake) OpenBinary(want string) (*os.File, time.Time, error) {
	if f.otherBuild || !strings.EqualFold(want, f.pairing.BinarySHA256) {
		return nil, time.Time{}, nodepairing.ErrBinaryChanged
	}
	file, err := os.Open(f.binary)
	return file, time.Now(), err
}

// The binary download takes the pairing's digest in either letter case, as
// its contract's pattern allows, and every failure is the problem document
// the contract declares, so a client reads the 409's advice with the API's
// one error parser.
func TestNodePairingBinaryDownload(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "silo")
	if err := os.WriteFile(binary, []byte("node binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("ab", 32)
	pairing := nodepool.Pairing{ID: strings.Repeat("0f", 16), BinarySHA256: digest, ExpiresAt: time.Now().Add(time.Hour)}
	path := Prefix + "/node-pairings/" + pairing.ID + "/binary?sha256="
	for _, tc := range []struct {
		name       string
		otherBuild bool
		sha256     string
		status     int
		problem    string
	}{
		{"digest in upper case", false, strings.ToUpper(digest), http.StatusOK, ""},
		{"replica on another build", true, digest, http.StatusConflict, "conflict"},
		{"another digest", false, strings.Repeat("cd", 32), http.StatusNotFound, "not_found"},
	} {
		h := NewHandler(Dependencies{NodePairings: &pairingBinaryFake{pairing: pairing, binary: binary, otherBuild: tc.otherBuild}})
		got := do(t, h, http.MethodGet, path+tc.sha256, "", nil)
		if got.Code != tc.status {
			t.Errorf("%s: status %d, want %d (%s)", tc.name, got.Code, tc.status, got.Body.String())
			continue
		}
		if tc.problem == "" {
			if got.Body.String() != "node binary" {
				t.Errorf("%s: body %q, want the binary", tc.name, got.Body.String())
			}
			continue
		}
		var problem Problem
		if got.Header().Get("Content-Type") != problemContentType || json.Unmarshal(got.Body.Bytes(), &problem) != nil ||
			!strings.HasSuffix(problem.Type, "/"+tc.problem) {
			t.Errorf("%s: %s %q, want a %s problem document", tc.name, got.Header().Get("Content-Type"), got.Body.String(), tc.problem)
		}
	}
}
