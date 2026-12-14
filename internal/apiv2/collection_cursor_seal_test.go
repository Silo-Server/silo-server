package apiv2

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A collection page's cursor can end on a member the viewer can't open, so
// it must carry that member's id sealed, not readable, and still resume
// after it. A cursor ending on a title the page showed keeps the readable
// form every server version accepts.
func TestCollectionCursorSealsTheMemberID(t *testing.T) {
	c := NewCursors([]byte("collection-cursor-seal-test-secret"))
	scope := CursorScope{OperationID: "getCollectionItems", Security: "7:p-kid", Filter: "c1", Sort: "position", Tiebreaker: collectionItemTiebreaker}
	hidden := userstore.CollectionItemPosition{Position: 4, MediaItemID: "title-the-viewer-cannot-open"}

	cursor, err := collectionPageNext(c, scope, true, 3, &hidden, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	body64, _, _ := strings.Cut(cursor, ".")
	body, err := base64.RawURLEncoding.DecodeString(body64)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), hidden.MediaItemID) {
		t.Fatalf("cursor body %s names the member", body)
	}

	shown, err := collectionPageNext(c, scope, true, 3, &hidden, nil, hidden.MediaItemID)
	if err != nil {
		t.Fatal(err)
	}
	readable, err := c.Encode(scope, collectionContinuation{Revision: 3, Position: hidden})
	if err != nil {
		t.Fatal(err)
	}
	if shown != readable {
		t.Errorf("a cursor ending on a shown title is %q, want the readable form %q", shown, readable)
	}
	for name, cur := range map[string]string{"sealed": cursor, "readable": readable} {
		opts, p := collectionPageOptions(c, scope, cur, 10)
		if p != nil {
			t.Fatalf("%s cursor: %v", name, p)
		}
		if opts.Revision != 3 || opts.After == nil || *opts.After != hidden {
			t.Errorf("%s cursor resumes after %+v at revision %d, want %+v at 3", name, opts.After, opts.Revision, hidden)
		}
	}

	other := NewCursors([]byte("another-server-secret-for-this-test"))
	if _, p := collectionPageOptions(other, scope, cursor, 10); p == nil {
		t.Error("another server accepted the cursor")
	}
}
