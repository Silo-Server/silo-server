package catalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/collectionutil"
)

type configuredMDBList struct{}

func (configuredMDBList) Configured() bool { return true }
func (configuredMDBList) ListItems(context.Context, collectionutil.MDBListRef, int) ([]collectionutil.MDBListEntry, error) {
	return nil, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func feedAnswering(body string, requests *int) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		*requests++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}
}

// A list syncs only with a server MDBList key when its public feed answers
// empty (a list of episodes or seasons) or refuses it (a private list). With
// a key on the server nothing needs checking, and no key helps an external
// list, which only the public feed reads.
func TestMDBListLinkNeedsKey(t *testing.T) {
	const listLink = "https://mdblist.com/lists/alice/holiday-episodes"
	for _, tc := range []struct {
		name, link, feed string
		key              bool
		want             bool
		requests         int
	}{
		{name: "episode list", feed: `[]`, want: true, requests: 1},
		{name: "external list", link: "https://mdblist.com/lists/alice/external/42", feed: `[]`, want: false, requests: 0},
		{name: "private list", feed: `{"error": "This List is Private"}`, want: true, requests: 1},
		{name: "title list", feed: `[{"id": 603, "imdb_id": "tt0133093", "mediatype": "movie", "rank": 1}]`, want: false, requests: 1},
		{name: "server key", feed: `[]`, key: true, want: false, requests: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests int
			svc := NewLibraryCollectionService(nil, nil, nil, feedAnswering(tc.feed, &requests))
			if tc.key {
				svc.MDBList = configuredMDBList{}
			}
			link := tc.link
			if link == "" {
				link = listLink
			}
			got, err := svc.MDBListLinkNeedsKey(t.Context(), link)
			if err != nil || got != tc.want || requests != tc.requests {
				t.Fatalf("needs key = %v, %v after %d requests; want %v after %d", got, err, requests, tc.want, tc.requests)
			}
		})
	}
	var requests int
	svc := NewLibraryCollectionService(nil, nil, nil, feedAnswering(`[]`, &requests))
	if _, err := svc.MDBListLinkNeedsKey(t.Context(), "https://example.com/lists/x"); !errors.Is(err, ErrMDBListLinkInvalid) || requests != 0 {
		t.Fatalf("other link = %v after %d requests, want ErrMDBListLinkInvalid and none", err, requests)
	}
}

// The messages a keyless sync stores, for an empty feed and for a private
// list, carry the reason clients show in their own words.
func TestKeylessMDBListSyncMessagesNameTheReason(t *testing.T) {
	svc := NewLibraryCollectionService(nil, nil, nil, http.DefaultClient)
	ref := collectionutil.MDBListRef{User: "alice", Slug: "holiday"}
	for name, feedErr := range map[string]*collectionutil.MDBListFeedError{
		"empty feed":   nil,
		"private list": {Message: "This List is Private"},
	} {
		_, err := svc.readMDBListWithServerKey(t.Context(), ref, 10, feedErr)
		if err == nil || SyncMessageReason(err.Error()) != SyncReasonMDBListAPIKeyRequired {
			t.Errorf("%s: message %v has reason %q, want %q", name, err, SyncMessageReason(errString(err)), SyncReasonMDBListAPIKeyRequired)
		}
	}
	if got := SyncMessageReason("Matched 3 of 4 entries"); got != "" {
		t.Errorf("an ordinary message has reason %q, want none", got)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
