package livetvtest_test

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
)

func fetch(client *http.Client, address string) error {
	res, err := client.Get(address)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

// TestGuardedClientReachesOnlyTheNamedServer pins the seam: a guarded
// client reaches the test server it was given and still refuses another
// local server, a redirect to one, and the first again once the test that
// named it has ended.
func TestGuardedClientReachesOnlyTheNamedServer(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "document")
	})
	named, other := httptest.NewServer(handler), httptest.NewServer(handler)
	defer named.Close()
	defer other.Close()

	t.Run("while named", func(t *testing.T) {
		client := livetvtest.GuardedClient(t, livetv.AddressPolicy{}, 5*time.Second, named)
		if err := fetch(client, named.URL+"/guide.xml"); err != nil {
			t.Fatalf("the named server: %v", err)
		}
		if err := fetch(client, other.URL+"/guide.xml"); !errors.Is(err, livetv.ErrBlockedAddress) {
			t.Errorf("another local server: %v, want it refused", err)
		}
		if err := fetch(client, named.URL+"/?to="+other.URL); !errors.Is(err, livetv.ErrBlockedAddress) {
			t.Errorf("a redirect to another local server: %v, want it refused", err)
		}
		// A client the code under test makes for itself is let through too.
		if err := fetch(livetv.GuardedClient(livetv.AddressPolicy{AllowPrivate: true}, 5*time.Second), named.URL); err != nil {
			t.Errorf("a guarded client made elsewhere: %v", err)
		}
	})
	if err := fetch(livetv.GuardedClient(livetv.AddressPolicy{AllowPrivate: true}, 5*time.Second), named.URL); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("the server after the test that named it ended: %v, want it refused", err)
	}
}

// TestOnlyTestsAllowATestServer reads every Go file of the server and fails
// when production code could let a guarded client reach a loopback address:
// a file that is not a test names livetv.AllowTestServer or imports this
// package. With the panic outside a test binary in AllowTestServer itself,
// that is the whole of how the seam stays out of a server build.
func TestOnlyTestsAllowATestServer(t *testing.T) {
	root := "../../.."
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("the repository root is not where this test expects it: %v", err)
	}
	allowed := map[string]bool{
		filepath.Join("internal", "livetv", "address_testing.go"):          true, // defines it
		filepath.Join("internal", "livetv", "livetvtest", "livetvtest.go"): true, // the one caller
	}
	files := 0
	for _, dir := range []string{"internal", "cmd", "pkg", "web"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				// A directory this checkout does not have.
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || allowed[rel] {
				return nil
			}
			files++
			source, err := os.ReadFile(path)
			if err != nil {
				t.Errorf("%s: %v", rel, err)
				return nil
			}
			if strings.Contains(string(source), "AllowTestServer") || strings.Contains(string(source), "internal/livetv/livetvtest") {
				t.Errorf("%s is not a test and reaches the test-only loopback seam", rel)
			}
			return nil
		})
	}
	if files < 500 {
		t.Fatalf("only %d Go files were read; the walk did not cover the server", files)
	}
}
