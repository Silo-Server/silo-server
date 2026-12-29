package s3client

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/s3client/s3test"
)

// TestParallelUploadFallsBackToOnePartWhenThrottled: a bucket that serves one
// part at a time and answers 429 to any other, for longer than the SDK
// retries, still gets the whole object.
func TestParallelUploadFallsBackToOnePartWhenThrottled(t *testing.T) {
	store := s3test.New(t, "b")
	var (
		mu        sync.Mutex
		serving   bool
		held      bool
		refusals  = map[string]int{}
		exhausted = make(chan struct{})
	)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		part := r.URL.Query().Get("partNumber")
		if part == "" {
			store.Config.Handler.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		if serving {
			refusals[part]++
			if refusals[part] == retryMaxAttempts {
				select {
				case <-exhausted:
				default:
					close(exhausted)
				}
			}
			mu.Unlock()
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		serving = true
		first := !held
		held = true
		mu.Unlock()
		if first {
			// Hold the first part until another has used up its retries.
			select {
			case <-exhausted:
			case <-time.After(20 * time.Second):
				t.Error("no part ran out of retries")
			}
		}
		store.Config.Handler.ServeHTTP(w, r)
		mu.Lock()
		serving = false
		mu.Unlock()
	}))
	defer front.Close()

	c := NewClient(BucketConfig{Endpoint: front.URL, Bucket: "b", AccessKey: "a", SecretKey: "s", PathStyle: true})
	var data []byte
	for i := range 6 {
		data = append(data, bytes.Repeat([]byte{byte(i + 1)}, streamUploadPartSize)...)
	}
	err := c.PutObjectStreamPartsWith(t.Context(), "b", "dump", io.MultiReader(bytes.NewReader(data)), "", 0, PutOptions{Concurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := store.Object("b", "dump"); !bytes.Equal(got, data) {
		t.Fatalf("stored object is %d bytes, want the %d written", len(got), len(data))
	}
}
