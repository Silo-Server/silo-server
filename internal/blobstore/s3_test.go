package blobstore

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/s3client"
)

func fakeArtworkS3(t *testing.T) *S3 {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	modified := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/artwork/")
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			var request struct {
				Objects []struct{ Key string } `xml:"Object"`
			}
			if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode delete: %v", err)
				w.WriteHeader(400)
				return
			}
			type deleted struct {
				Key string `xml:"Key"`
			}
			response := struct {
				XMLName xml.Name  `xml:"DeleteResult"`
				Deleted []deleted `xml:"Deleted"`
			}{}
			for _, obj := range request.Objects {
				delete(objects, obj.Key)
				response.Deleted = append(response.Deleted, deleted{obj.Key})
			}
			_ = xml.NewEncoder(w).Encode(response)
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			q := r.URL.Query()
			after := q.Get("start-after")
			if q.Get("continuation-token") != "" {
				after = q.Get("continuation-token")
			}
			keys := []string{}
			for k := range objects {
				if strings.HasPrefix(k, q.Get("prefix")) && k > after {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			limit, _ := strconv.Atoi(q.Get("max-keys"))
			if limit <= 0 {
				limit = 1000
			}
			type entry struct {
				Key          string
				Size         int
				LastModified string
				ETag         string
			}
			response := struct {
				XMLName               xml.Name `xml:"ListBucketResult"`
				IsTruncated           bool
				NextContinuationToken string `xml:",omitempty"`
				Contents              []entry
			}{}
			if len(keys) > limit {
				response.IsTruncated = true
				keys = keys[:limit]
				response.NextContinuationToken = keys[len(keys)-1]
			}
			for _, k := range keys {
				response.Contents = append(response.Contents, entry{k, len(objects[k]), modified.Format(time.RFC3339), `"etag"`})
			}
			_ = xml.NewEncoder(w).Encode(response)
			return
		}
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			objects[key] = data
			w.Header().Set("ETag", `"etag"`)
		case http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(204)
		case http.MethodGet, http.MethodHead:
			if r.URL.Path == "/artwork" || r.URL.Path == "/artwork/" {
				return
			}
			data, ok := objects[key]
			if !ok {
				w.WriteHeader(404)
				_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
			w.Header().Set("ETag", `"etag"`)
			if r.Method == http.MethodGet {
				_, _ = w.Write(data)
			}
		default:
			t.Errorf("unexpected S3 request %s %s", r.Method, r.URL)
			w.WriteHeader(405)
		}
	}))
	t.Cleanup(server.Close)
	return NewS3(s3client.NewClient(s3client.BucketConfig{Endpoint: server.URL, Bucket: "artwork", PathStyle: true, AccessKey: "test", SecretKey: "test"}))
}

func TestS3IdentityCoversStorageLocationOnly(t *testing.T) {
	build := func(endpoint, bucket, prefix, readEndpoint string) string {
		return NewS3(s3client.NewClient(s3client.BucketConfig{
			Endpoint: endpoint, Bucket: bucket, KeyPrefix: prefix, PublicEndpoint: readEndpoint,
			PathStyle: true, AccessKey: "test", SecretKey: "test",
		})).Identity()
	}
	base := build("https://s3.example", "artwork", "silo/prod", "")
	if base != build(" https://S3.Example ", "Artwork", " /silo/prod/ ", "https://images.example") {
		t.Fatal("case, whitespace, slashes, and the read endpoint must not change the identity")
	}
	for name, other := range map[string]string{
		"endpoint": build("https://other.example", "artwork", "silo/prod", ""),
		"bucket":   build("https://s3.example", "other", "silo/prod", ""),
		"prefix":   build("https://s3.example", "artwork", "silo/Prod", ""),
	} {
		if other == base {
			t.Fatalf("%s change did not change the identity", name)
		}
	}
	if !strings.HasPrefix(base, BackendS3+"|") {
		t.Fatalf("identity = %q", base)
	}
	// The prefix is the client's stored form, normalized once, as earlier
	// releases recorded it; a second pass would trim " cache" to "cache".
	if got, want := build("https://s3.example", "artwork", "/ cache/", ""), BackendS3+"|https://s3.example|artwork| cache"; got != want {
		t.Fatalf("identity = %q, want %q", got, want)
	}
	// Only the scheme and host of an endpoint are case-insensitive; a path
	// names case-sensitive upstream storage on gateways.
	if build("https://gateway.example/TenantA", "artwork", "", "") == build("https://gateway.example/tenanta", "artwork", "", "") {
		t.Fatal("endpoint path case must change the identity")
	}
	if build("HTTPS://Gateway.Example/TenantA", "artwork", "", "") != build("https://gateway.example/TenantA", "artwork", "", "") {
		t.Fatal("scheme and host case must not change the identity")
	}
}

// recordedWrite is one request that creates an object: a PutObject, or the
// CreateMultipartUpload that starts a multipart upload (the only request of a
// multipart upload that can carry the object's Cache-Control).
type recordedWrite struct {
	operation    string
	key          string
	cacheControl string
}

// recordingArtworkS3 is an S3 endpoint that stores nothing and records each
// object-creating request's Cache-Control header.
func recordingArtworkS3(t *testing.T) (*S3, func() []recordedWrite) {
	t.Helper()
	var mu sync.Mutex
	var writes []recordedWrite
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		query := r.URL.Query()
		key := strings.TrimPrefix(r.URL.Path, "/artwork/")
		record := func(operation string) {
			mu.Lock()
			defer mu.Unlock()
			writes = append(writes, recordedWrite{operation: operation, key: key, cacheControl: r.Header.Get("Cache-Control")})
		}
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case r.Method == http.MethodPost && query.Has("uploads"):
			record("CreateMultipartUpload")
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>artwork</Bucket><Key>`+key+`</Key><UploadId>upload-1</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut && query.Has("partNumber"):
			w.Header().Set("ETag", `"part"`)
		case r.Method == http.MethodPost && query.Has("uploadId"):
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult><Location>x</Location><Bucket>artwork</Bucket><Key>`+key+`</Key><ETag>"etag"</ETag></CompleteMultipartUploadResult>`)
		case r.Method == http.MethodPut:
			record("PutObject")
			w.Header().Set("ETag", `"etag"`)
		default:
			t.Errorf("unexpected S3 request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	store := NewS3(s3client.NewClient(s3client.BucketConfig{Endpoint: server.URL, Bucket: "artwork", PathStyle: true, AccessKey: "test", SecretKey: "test"}))
	return store, func() []recordedWrite {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedWrite(nil), writes...)
	}
}

// Every write path sends the key's Cache-Control, and none sends one for a key
// without a class or one the artwork route never serves.
func TestS3WritesCacheControlByKey(t *testing.T) {
	const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const (
		month = "public, max-age=2592000, immutable"
		week  = "private, max-age=604800, immutable"
	)
	keys := []struct {
		name string
		key  string
		want string
	}{
		{"Month key", "tmdb/movies/550/poster/w500." + hex64 + ".webp", month},
		{"chapter thumbnail key", "chapter-images/7/3-" + hex64 + "/w320.webp", month},
		{"Week key", "user-collection-images/c1/poster/original." + hex64 + ".webp", week},
		{"collage key", "collection-images/c1/collage/original.0123456789abcdef.webp", ""},
		// Month-shaped, but under a namespace the artwork route never serves.
		{"unserved key", "backups/x/movies/1/poster/original." + hex64 + ".webp", ""},
		{"malformed private key", "user-collection-images/c1/movies/1/poster/original." + hex64 + ".webp", ""},
	}
	// More than two default 8 MiB parts, so the SDK uploader goes multipart.
	large := make([]byte, 2*8<<20+1)
	writers := []struct {
		name      string
		operation string
		write     func(s *S3, key string) error
	}{
		{"Put", "PutObject", func(s *S3, key string) error { return s.Put(t.Context(), key, []byte("image")) }},
		{"PutStream single part", "PutObject", func(s *S3, key string) error {
			return s.PutStream(t.Context(), key, strings.NewReader("image"), "")
		}},
		{"PutStream multipart", "CreateMultipartUpload", func(s *S3, key string) error {
			return s.PutStream(t.Context(), key, bytes.NewReader(large), "")
		}},
		{"PutStreamParts multipart", "CreateMultipartUpload", func(s *S3, key string) error {
			return s.PutStreamParts(t.Context(), key, bytes.NewReader(large), "", 0, 1)
		}},
		{"CreateExclusive", "PutObject", func(s *S3, key string) error {
			return s.CreateExclusive(t.Context(), key, strings.NewReader("image"), "")
		}},
	}
	for _, writer := range writers {
		for _, tc := range keys {
			t.Run(writer.name+"/"+tc.name, func(t *testing.T) {
				store, recorded := recordingArtworkS3(t)
				if err := writer.write(store, tc.key); err != nil {
					t.Fatal(err)
				}
				writes := recorded()
				if len(writes) != 1 {
					t.Fatalf("recorded writes = %+v, want one %s", writes, writer.operation)
				}
				if got := writes[0]; got.operation != writer.operation || got.key != tc.key || got.cacheControl != tc.want {
					t.Fatalf("write = %+v, want %s of %s with Cache-Control %q", got, writer.operation, tc.key, tc.want)
				}
			})
		}
	}
}
