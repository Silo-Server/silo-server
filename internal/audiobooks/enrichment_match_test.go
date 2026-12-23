package audiobooks

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

func TestRedactedErrorMasksNestedCredentials(t *testing.T) {
	err := errors.New(`rpc error: code = Unavailable desc = api_key=sk-live-123 request failed: GET https://user:pw@example.test/b?token=abc`)
	got := redactProviderText(err.Error())
	for _, secret := range []string{"sk-live-123", "abc", "user:pw"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redacted error %q still holds %q", got, secret)
		}
	}
}

type stubRecordProvider struct{ ids map[string]string }

func (stubRecordProvider) Slug() string { return "stub" }
func (stubRecordProvider) Name() string { return "Stub" }
func (p stubRecordProvider) GetMetadata(_ context.Context, _ metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	return &metadata.MetadataResult{HasMetadata: true, Title: "Emma", ProviderIDs: maps.Clone(p.ids)}, nil
}

// The ISBN in an audiobook's files is often the print edition's. It must not
// keep the book from the record its ASIN names, whose ISBN is the audio
// edition's, neither at the match nor at a later refresh; without a provider's
// ISBN the files' own stays.
func TestFileISBNDoesNotContradictTaggedASIN(t *testing.T) {
	const print, audio = "9780306406157", "9780141439587"
	item := enrichmentItemRow{ContentID: "a", Title: "Emma", ProviderIDs: map[string]string{"asin": "B0036I54I6", "isbn": print}}
	for _, tc := range []struct {
		name string
		ids  map[string]string
		want string
	}{
		{"provider ISBN", map[string]string{"asin": "B0036I54I6", "isbn": audio}, audio},
		{"no provider ISBN", map[string]string{"asin": "B0036I54I6"}, print},
	} {
		providers := []metadata.Provider{stubRecordProvider{tc.ids}}
		for step, match := range map[string]audiobookMatch{
			"match":   (&Enricher{}).findMatch(t.Context(), item, providers),
			"refresh": (&Enricher{}).refetchMatch(t.Context(), item, providers),
		} {
			if !match.metadata.HasMetadata || match.ids["isbn"] != tc.want {
				t.Errorf("%s, %s: matched %v with ISBN %q, want it matched with %q", tc.name, step, match.metadata.HasMetadata, match.ids["isbn"], tc.want)
			}
		}
	}
	if item.ProviderIDs["isbn"] != print {
		t.Error("the match changed the item's own IDs")
	}
}
