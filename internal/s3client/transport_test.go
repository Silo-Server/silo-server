package s3client

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestS3UploadRejectsMethodChangingRedirects(t *testing.T) {
	for _, status := range []int{301, 302, 303} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var redirected atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/landing" {
					redirected.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Location", "/landing")
				w.WriteHeader(status)
			}))
			defer srv.Close()
			c := NewClient(BucketConfig{Endpoint: srv.URL, Bucket: "b", AccessKey: "k", SecretKey: "s", PathStyle: true})
			if err := c.PutObject(t.Context(), "b", "object", []byte("payload")); err == nil {
				t.Error("upload reported success after redirect discarded its method and body")
			}
			if got := redirected.Load(); got != 0 {
				t.Errorf("followed %d redirects, want zero", got)
			}
		})
	}
}

func TestSharedClientsRefuseHTTPSToHTTPRedirects(t *testing.T) {
	var leaked atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()
	for _, tc := range []struct {
		name   string
		client *http.Client
		status int
	}{
		{"storage 307", sharedHTTPClient(), http.StatusTemporaryRedirect},
		{"storage 308", sharedHTTPClient(), http.StatusPermanentRedirect},
		{"delivery 302", sharedDeliveryHTTPClient, http.StatusFound},
		{"delivery 307", sharedDeliveryHTTPClient, http.StatusTemporaryRedirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The redirect keeps the query, as a token-authenticated delivery
			// endpoint or a misbehaving S3 provider might.
			secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", plain.URL+r.URL.RequestURI())
				w.WriteHeader(tc.status)
			}))
			defer secure.Close()
			// The test server's certificate needs its own transport; the redirect
			// policy under test is the shared client's.
			client := &http.Client{Transport: secure.Client().Transport, CheckRedirect: tc.client.CheckRedirect}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, secure.URL+"/object?token=secret", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "AWS4-HMAC-SHA256 signed")
			resp, err := client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Error("followed a redirect from https to plain http")
			}
		})
	}
	if got := leaked.Load(); got != 0 {
		t.Fatalf("plain HTTP server received %d requests", got)
	}
}
