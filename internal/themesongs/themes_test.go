package themesongs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/golang-jwt/jwt/v5"
)

type fixedStore struct{ files []File }

func (s *fixedStore) Resolve(_ context.Context, id string, _ bool, _ catalog.AccessFilter) (string, []File, error) {
	return id, s.files, nil
}

func testFile(t *testing.T) File {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "theme.mp3")
	if err := os.WriteFile(path, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return File{Song: Song{ID: "1", Title: "Theme", Container: "mp3"}, OwnerPath: dir, Path: path, Size: info.Size(), Modified: info.ModTime().Truncate(time.Microsecond)}
}

func TestGrantBindsIdentityOwnerAndFile(t *testing.T) {
	file := testFile(t)
	svc := NewService(&fixedStore{[]File{file}}, "secret")
	identity := Identity{UserID: 7, ProfileID: "profile", SessionID: "session", PolicyRevision: 3}
	token, expiry, err := svc.Mint(identity, "movie", file, DeliveryOriginal, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(expiry) > time.Minute {
		t.Fatal("grant exceeds login lifetime")
	}
	grant, err := svc.Validate(token, "movie", "1")
	if err != nil || grant.Identity != identity || grant.Size != file.Size || grant.Modified != file.Modified.UnixNano() || grant.Delivery != DeliveryOriginal {
		t.Fatalf("grant=%+v err=%v", grant, err)
	}
	for _, pair := range [][2]string{{"other", "1"}, {"movie", "2"}} {
		if _, err := svc.Validate(token, pair[0], pair[1]); !errors.Is(err, ErrGrant) {
			t.Fatal("cross-resource grant accepted")
		}
	}
	if _, err := NewService(&fixedStore{}, "other secret").Validate(token, "movie", "1"); !errors.Is(err, ErrGrant) {
		t.Fatal("wrong key accepted")
	}
	if _, _, err := svc.Mint(identity, "movie", file, DeliveryOriginal, time.Now().Add(-time.Second)); !errors.Is(err, ErrGrant) {
		t.Fatal("expired identity accepted")
	}
	converted, _, err := svc.Mint(identity, "movie", file, DeliveryConverted, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if grant, err := svc.Validate(converted, "movie", "1"); err != nil || grant.Delivery != DeliveryConverted {
		t.Fatalf("converted grant=%+v err=%v", grant, err)
	}
	// An API that predates conversion validates only the original audience, so
	// it must refuse a converted grant rather than serve the original bytes.
	if _, err := jwt.ParseWithClaims(converted, &Grant{}, func(*jwt.Token) (any, error) { return svc.key, nil }, jwt.WithAudience(grantAudienceOriginal)); err == nil {
		t.Fatal("converted grant carries the original audience")
	}
}

func TestOriginalAudioHTTPAndStaleFile(t *testing.T) {
	file := testFile(t)
	for _, tc := range []struct {
		method, header, value string
		status                int
		body                  string
	}{
		{"GET", "Range", "bytes=2-5", 206, "2345"},
		{"HEAD", "", "", 200, ""},
		{"GET", "Range", "bytes=99-", 416, "invalid range: failed to overlap\n"},
	} {
		t.Run(tc.method+tc.value, func(t *testing.T) {
			f, err := Open(file)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			r := httptest.NewRequest(tc.method, "/audio", nil)
			if tc.header != "" {
				r.Header.Set(tc.header, tc.value)
			}
			w := httptest.NewRecorder()
			Serve(w, r, file, f)
			if w.Code != tc.status || w.Body.String() != tc.body {
				t.Fatalf("%d %q", w.Code, w.Body.String())
			}
			if tc.status == 200 && w.Header().Get("Content-Length") != "10" {
				t.Fatal(w.Header())
			}
		})
	}
	f, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	Serve(w, httptest.NewRequest("GET", "/audio", nil), file, f)
	_ = f.Close()
	if got := w.Header().Get("Cache-Control"); got != "private, max-age=86400" {
		t.Fatalf("Cache-Control = %q, want private, max-age=86400", got)
	}
	r := httptest.NewRequest("GET", "/audio", nil)
	r.Header.Set("If-None-Match", w.Header().Get("ETag"))
	f, err = Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	w = httptest.NewRecorder()
	Serve(w, r, file, f)
	if w.Code != 304 {
		t.Fatal(w.Code)
	}
	if err := os.WriteFile(file.Path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if f, err := Open(file); !errors.Is(err, ErrUnavailable) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatal("replacement accepted", err)
	}
}

func TestServeReplacesAbsoluteWriteDeadline(t *testing.T) {
	file := testFile(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := Open(file)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer func() { _ = f.Close() }()
		// Simulate the listener's absolute timeout having elapsed before the
		// next body write, without waiting for the production timeout.
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
			t.Error(err)
			return
		}
		Serve(w, r, file, f)
	}))
	defer server.Close()
	response, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || string(body) != "0123456789" {
		t.Fatalf("status=%d body=%q err=%v", response.StatusCode, body, err)
	}
}

func TestOpenRefusesEscapingSymlink(t *testing.T) {
	file := testFile(t)
	outside := filepath.Join(t.TempDir(), "secret.mp3")
	if err := os.Rename(file.Path, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, file.Path); err != nil {
		t.Fatal(err)
	}
	if f, err := Open(file); !errors.Is(err, ErrUnavailable) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatal("escaping symlink accepted", err)
	}
}

// Catalog paths are fspath-encoded; Open must reach a theme whose owner
// directory and file name are not UTF-8.
func TestOpenEncodedNonUTF8Path(t *testing.T) {
	owner := filepath.Join(t.TempDir(), "B\xe5rd")
	if err := os.Mkdir(owner, 0o755); err != nil {
		t.Skipf("file system rejects non-UTF-8 names: %v", err)
	}
	path := filepath.Join(owner, "theme-music", "Ylvis\xe5ker.mp3")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Open(File{OwnerPath: fspath.Encode(owner), Path: fspath.Encode(path), Size: info.Size(), Modified: info.ModTime().Truncate(time.Microsecond)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = f.Close()
}

func TestMintBucketsOriginalGrantsWithinWindow(t *testing.T) {
	file := testFile(t)
	svc := NewService(&fixedStore{[]File{file}}, "secret")
	identity := Identity{UserID: 7, ProfileID: "profile", SessionID: "session", PolicyRevision: 3}

	base := time.Now().UTC().Truncate(GrantBucket)
	t1 := base.Add(12 * time.Second)
	t2 := base.Add(3*time.Minute + 47*time.Second)
	tNext := base.Add(GrantBucket + 5*time.Second)
	loginExpiry := base.Add(2 * time.Hour)

	tok1, exp1, err := svc.mintAt(t1, identity, "series:1", file, DeliveryOriginal, loginExpiry)
	if err != nil {
		t.Fatalf("mintAt t1: %v", err)
	}
	tok2, exp2, err := svc.mintAt(t2, identity, "series:1", file, DeliveryOriginal, loginExpiry)
	if err != nil {
		t.Fatalf("mintAt t2: %v", err)
	}
	if tok1 != tok2 || !exp1.Equal(exp2) {
		t.Fatalf("grants within the same %s bucket differed: tok1==tok2:%v exp1=%v exp2=%v", GrantBucket, tok1 == tok2, exp1, exp2)
	}
	if wantExp := base.Add(GrantBucket + GrantLifetime); !exp1.Equal(wantExp) {
		t.Fatalf("exp = %v, want %v", exp1, wantExp)
	}
	if remaining := exp1.Sub(t2); remaining < GrantLifetime {
		t.Fatalf("remaining lifetime at end of bucket = %s, want >= %s", remaining, GrantLifetime)
	}
	if _, err := svc.Validate(tok1, "series:1", file.ID); err != nil {
		t.Fatalf("Validate bucketed token: %v", err)
	}

	// Next bucket rotates cleanly.
	tokNext, expNext, err := svc.mintAt(tNext, identity, "series:1", file, DeliveryOriginal, loginExpiry)
	if err != nil {
		t.Fatalf("mintAt tNext: %v", err)
	}
	if tokNext == tok1 || !expNext.Equal(base.Add(2*GrantBucket+GrantLifetime)) {
		t.Fatalf("next bucket did not rotate: same=%v expNext=%v", tokNext == tok1, expNext)
	}

	// Shorter login lifetime clamps expiry while remaining deterministic within the bucket.
	shortLogin := base.Add(4 * time.Minute)
	short1, sexp1, err := svc.mintAt(t1, identity, "series:1", file, DeliveryOriginal, shortLogin)
	if err != nil {
		t.Fatalf("mintAt short1: %v", err)
	}
	short2, sexp2, err := svc.mintAt(base.Add(2*time.Minute), identity, "series:1", file, DeliveryOriginal, shortLogin)
	if err != nil {
		t.Fatalf("mintAt short2: %v", err)
	}
	if short1 != short2 || !sexp1.Equal(shortLogin) || !sexp2.Equal(shortLogin) {
		t.Fatalf("short login clamp = same:%v exp1=%v exp2=%v want %v", short1 == short2, sexp1, sexp2, shortLogin)
	}

	// Converted delivery stays fresh per issuance rather than reusing a bucketed grant.
	conv1, _, err := svc.mintAt(t1, identity, "series:1", file, DeliveryConverted, loginExpiry)
	if err != nil {
		t.Fatalf("mintAt conv1: %v", err)
	}
	conv2, _, err := svc.mintAt(t2, identity, "series:1", file, DeliveryConverted, loginExpiry)
	if err != nil {
		t.Fatalf("mintAt conv2: %v", err)
	}
	if conv1 == conv2 {
		t.Fatal("converted grants unexpectedly collapsed to the same token")
	}
}
