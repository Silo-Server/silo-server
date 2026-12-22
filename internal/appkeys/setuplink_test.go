package appkeys

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// setupLinkVectors is contracts/setup-links/v1/vectors.json, the setup link
// cases the server, the web panel, the apps and the connect site share.
type setupLinkVectors struct {
	Format string `json:"format"`
	Cases  []struct {
		Name    string `json:"name"`
		Valid   bool   `json:"valid"`
		Link    string `json:"link"`
		Address string `json:"address"`
		Code    string `json:"code"`
		Error   Code   `json:"error"`
	} `json:"cases"`
}

func setupLinkVectorFile(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "contracts", "setup-links", "v1", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Every shared vector builds and parses as it says: a valid link parses to
// its address and code and is built back from them; an invalid one is
// refused with its error code.
func TestSetupLinkVectors(t *testing.T) {
	var vectors setupLinkVectors
	if err := json.Unmarshal(setupLinkVectorFile(t), &vectors); err != nil {
		t.Fatal(err)
	}
	if vectors.Format != "setup-link-v1" || len(vectors.Cases) == 0 {
		t.Fatalf("vectors = %+v", vectors)
	}
	for _, c := range vectors.Cases {
		got, err := ParseSetupLink(c.Link)
		if !c.Valid {
			if CodeOf(err) != c.Error {
				t.Errorf("%s: ParseSetupLink = %+v, %v; want error %q", c.Name, got, err, c.Error)
			}
			continue
		}
		if err != nil || got.Address != c.Address || got.AppCode != c.Code {
			t.Errorf("%s: ParseSetupLink = %+v, %v; want %s and %s", c.Name, got, err, c.Address, c.Code)
		}
		if built := (SetupLink{Address: c.Address, AppCode: c.Code}).String(); built != c.Link {
			t.Errorf("%s: String() = %s, want %s", c.Name, built, c.Link)
		}
	}
}

// The web tests run in a checkout with only web/, so they read a copy of the
// vectors; this fails when the copy drifts.
func TestWebSetupLinkVectorsMatch(t *testing.T) {
	web, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "lib", "setupLink.vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(web, setupLinkVectorFile(t)) {
		t.Fatal("web/src/lib/setupLink.vectors.json differs from contracts/setup-links/v1/vectors.json; copy it again")
	}
}
