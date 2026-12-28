package catalog

import (
	"context"
	"io"
	"net"
	"net/url"
	"syscall"
	"testing"
)

func digestedDocument(id, title string, vectors map[string][]float32) catalogSearchDocument {
	docs := []catalogSearchDocument{{ContentID: id, Type: "movie", Title: title, Vectors: vectors}}
	if err := setCatalogSearchDocumentDigests(docs); err != nil {
		panic(err)
	}
	return docs[0]
}

// The plan is the table in planCatalogSearchWrites, one row per case: a title
// is written whole unless the index already holds it, and a vector is left out
// only when the index holds that exact vector.
func TestPlanCatalogSearchWrites(t *testing.T) {
	embedder := DefaultMeilisearchEmbedder
	vector := map[string][]float32{embedder: {0.5, 0.25}}
	otherVector := map[string][]float32{embedder: {0.5, 0.75}}
	null := map[string][]float32{embedder: nil}
	stored := func(doc catalogSearchDocument) meilisearchDocumentDigests {
		return meilisearchDocumentDigests{DocDigest: doc.DocDigest, VectorDigest: doc.VectorDigest}
	}
	current := digestedDocument("T", "Title", vector)
	renamed := digestedDocument("T", "New title", vector)
	moved := digestedDocument("T", "New title", otherVector)
	currentNull := digestedDocument("T", "Title", null)
	renamedNull := digestedDocument("T", "New title", null)
	currentOff := digestedDocument("T", "Title", nil)
	renamedOff := digestedDocument("T", "New title", nil)

	type result struct {
		upserts        int
		sendsVector    bool
		deletes        int
		unchanged      int
		vectorsOmitted int
	}
	tests := []struct {
		name    string
		doc     *catalogSearchDocument
		pinned  bool
		stored  *meilisearchDocumentDigests // nil: absent from the index
		unknown bool                        // the fetch was unavailable
		want    result
	}{
		{name: "pinned", doc: &current, pinned: true, stored: new(stored(current)), want: result{upserts: 1, sendsVector: true}},
		{name: "fetch unavailable", doc: &current, unknown: true, want: result{upserts: 1, sendsVector: true}},
		{name: "absent from the index", doc: &current, want: result{upserts: 1, sendsVector: true}},
		{name: "a digest missing", doc: &current, stored: &meilisearchDocumentDigests{VectorDigest: current.VectorDigest}, want: result{upserts: 1, sendsVector: true}},
		{name: "both digests equal", doc: &current, stored: new(stored(current)), want: result{unchanged: 1}},
		{name: "document changed, vector held", doc: &renamed, stored: new(stored(current)), want: result{upserts: 1, vectorsOmitted: 1}},
		{name: "document changed, null vector held", doc: &renamedNull, stored: new(stored(currentNull)), want: result{upserts: 1, sendsVector: true}},
		{name: "document changed, semantic search off", doc: &renamedOff, stored: new(stored(currentOff)), want: result{upserts: 1}},
		{name: "vector changed", doc: &moved, stored: new(stored(current)), want: result{upserts: 1, sendsVector: true}},
		{name: "no document, pinned", pinned: true, want: result{deletes: 1}},
		{name: "no document, fetch unavailable", unknown: true, want: result{deletes: 1}},
		{name: "no document, absent", want: result{unchanged: 1}},
		{name: "no document, present", stored: &meilisearchDocumentDigests{DocDigest: "x", VectorDigest: "y"}, want: result{deletes: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var docs []catalogSearchDocument
			if tt.doc != nil {
				docs = append(docs, *tt.doc)
			}
			pinned := map[string]struct{}{}
			if tt.pinned {
				pinned["T"] = struct{}{}
			}
			indexed := map[string]meilisearchDocumentDigests{}
			if tt.stored != nil {
				indexed["T"] = *tt.stored
			}
			plan := planCatalogSearchWrites([]string{"T"}, docs, pinned, indexed, !tt.unknown)
			got := result{upserts: len(plan.upserts), deletes: len(plan.deletes), unchanged: plan.unchanged, vectorsOmitted: plan.vectorsOmitted}
			if len(plan.upserts) == 1 {
				// An explicit null counts: the member is present in what is sent.
				got.sendsVector = len(plan.upserts[0].Vectors) > 0
				if plan.upserts[0].DocDigest != tt.doc.DocDigest || plan.upserts[0].VectorDigest != tt.doc.VectorDigest {
					t.Error("the upsert's digests differ from the document's")
				}
			}
			if got != tt.want {
				t.Errorf("plan = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestClassifySearchSendError(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	dial := &url.Error{Op: "Post", URL: "http://meili", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	reset := &url.Error{Op: "Post", URL: "http://meili", Err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}
	tests := []struct {
		name        string
		ctxCanceled bool
		err         error
		want        searchWriteOutcome
	}{
		{"an error with a Meilisearch code", false, &meilisearchHTTPError{StatusCode: 400, Code: "invalid_document"}, searchWriteFinished},
		{"a proxy's 504", false, &meilisearchHTTPError{StatusCode: 504}, searchWriteUnknown},
		{"a task UID that does not decode", false, &meilisearchDecodeError{Err: io.EOF}, searchWriteUnknown},
		{"a refused dial", false, dial, searchWriteFinished},
		{"a reset after connecting", false, reset, searchWriteUnknown},
		{"a closed connection", false, &url.Error{Op: "Post", URL: "http://meili", Err: io.EOF}, searchWriteUnknown},
		{"a canceled context", true, &meilisearchHTTPError{StatusCode: 400, Code: "invalid_document"}, searchWriteUnknown},
	}
	for _, tt := range tests {
		ctx := t.Context()
		if tt.ctxCanceled {
			ctx = canceled
		}
		if got := classifySearchSendError(ctx, tt.err); got != tt.want {
			t.Errorf("%s: outcome = %v, want %v", tt.name, got, tt.want)
		}
	}
}
