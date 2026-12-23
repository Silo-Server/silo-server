package opslog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// TestHandlerSnapshotsValuesTheCallerOwns logs a map and a slice, then changes
// both the way a caller may once the log call returns. The consumer encodes
// the entry later on its own goroutine, so the entry must not share them.
func TestHandlerSnapshotsValuesTheCallerOwns(t *testing.T) {
	t.Parallel()
	entry := logEntry(t, func(logger *slog.Logger) {
		counts := map[string]int{"movies": 1}
		ids := []int{1, 2}
		logger.With("static", counts).InfoContext(context.Background(), "probe: snapshot",
			"counts", counts, "ids", ids, "error", errors.New("boom"), "status", 200)
		counts["movies"] = 2
		counts["shows"] = 3
		ids[0] = 9
	})
	got, err := json.Marshal(entry.Attrs)
	if err != nil {
		t.Fatal(err)
	}
	// encoding/json sorts map keys, so the encoding is stable.
	want := `{"counts":{"movies":1},"error":"boom","ids":[1,2],"static":{"movies":1},"status":200}`
	if string(got) != want {
		t.Fatalf("attrs = %s, want %s", got, want)
	}
}

func TestAttrValueErrorMasksURLCredentials(t *testing.T) {
	for _, scheme := range []string{"http", "https", "HTTP", "HTTPS", "hTtP", "hTtPs"} {
		t.Run(scheme, func(t *testing.T) {
			presigned := scheme + "://synthetic-user:synthetic-password@bucket.s3.example.test/chapter-images/1/0/original.webp?X-Amz-Credential=AKIDEXAMPLE&X-Amz-Signature=deadbeef#private-fragment"
			err := fmt.Errorf("upload chapter image: PUT %s: AccessDenied", presigned)
			got, ok := attrValue(slog.AnyValue(err)).(string)
			if !ok {
				t.Fatalf("attrValue(error) = %#v, want a string", got)
			}
			for _, secret := range []string{"synthetic-user", "synthetic-password", "X-Amz-Credential", "AKIDEXAMPLE", "X-Amz-Signature", "deadbeef", "private-fragment"} {
				if strings.Contains(got, secret) {
					t.Fatalf("attrValue kept %q: %s", secret, got)
				}
			}
			if !strings.Contains(got, strings.ToLower(scheme)+"://bucket.s3.example.test/chapter-images/1/0/original.webp") || !strings.Contains(got, "AccessDenied") {
				t.Fatalf("attrValue dropped the useful part of the error: %s", got)
			}
		})
	}
}

// TestAttrValueErrorMasksSignedTokenBeforePunctuation checks that punctuation
// ending a sentence does not hide a signed-token path segment it touches.
func TestAttrValueErrorMasksSignedTokenBeforePunctuation(t *testing.T) {
	const token = "eyJhbGciOiJIUzI1NiJ9.eyJzZXNzaW9uX2lkIjoic2VjcmV0In0.c2lnbmF0dXJl"
	for _, end := range []string{"!", ".", ")"} {
		err := errors.New("fetch https://node.example/stream/direct/" + token + end)
		got, _ := attrValue(slog.AnyValue(err)).(string)
		if want := "fetch https://node.example/stream/direct/[REDACTED]" + end; got != want {
			t.Errorf("attrValue(%q ending) = %q, want %q", end, got, want)
		}
	}
}

func TestAttrValueErrorMasksQueryAfterQuoteInURL(t *testing.T) {
	err := errors.New(`upload: PUT "https://bucket.s3.example.test/it's<1>.webp?X-Amz-Signature=deadbeef": AccessDenied`)
	got, _ := attrValue(slog.AnyValue(err)).(string)
	if strings.Contains(got, "X-Amz-Signature") || strings.Contains(got, "deadbeef") {
		t.Fatalf("attrValue kept the signature: %s", got)
	}
}

// TestHandlerRedactsSecretAssignmentsInErrorText checks that a secret
// key=value pair in plain error text, as a plugin's gRPC status description
// carries it, is masked before the entry is stored.
func TestHandlerRedactsSecretAssignmentsInErrorText(t *testing.T) {
	t.Parallel()
	entry := logEntry(t, func(logger *slog.Logger) {
		err := errors.New("rpc error: code = Unauthenticated desc = api_key=FAKE_FIXTURE_SECRET rejected")
		logger.ErrorContext(context.Background(), "probe: error", "error", fmt.Errorf("metadata lookup: %w", err))
	})
	got, _ := entry.Attrs["error"].(string)
	if want := "metadata lookup: rpc error: code = Unauthenticated desc = api_key=[REDACTED] rejected"; got != want {
		t.Fatalf("attrs[error] = %q, want %q", got, want)
	}
}

// logEntry logs through a fresh handler and returns the entry it recorded.
func logEntry(t *testing.T, log func(*slog.Logger)) Entry {
	t.Helper()
	writer := &recordingWriter{}
	log(slog.New(NewHandler(slog.DiscardHandler, writer, slog.LevelInfo, "node-a")))
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.entries[0]
}
