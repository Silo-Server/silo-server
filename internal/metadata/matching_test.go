package metadata

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

type hangingSearchProvider struct{ release chan struct{} }

func (hangingSearchProvider) Slug() string { return "hanging" }
func (hangingSearchProvider) Name() string { return "hanging" }
func (p hangingSearchProvider) Search(context.Context, SearchQuery) ([]SearchResult, error) {
	<-p.release
	return nil, nil
}

// Background person lookups wait while Matching is true, so a match that hangs
// must not keep it true.
func TestMatchingEndsWhileAMatchHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		s := &MetadataService{staticProviders: []Provider{hangingSearchProvider{release}}}
		if s.Matching() {
			t.Fatal("matching before the first match")
		}

		returned := make(chan struct{})
		defer func() {
			close(release)
			<-returned
		}()
		go func() {
			defer close(returned)
			_, _ = s.Process(context.Background(), ProcessRequest{
				Mode: ModeInitialMatch, Hints: &MatchHints{Title: "Example", Year: 2020, Type: "movie"},
			})
		}()
		synctest.Wait()
		if !s.Matching() {
			t.Fatal("not matching while a match waits for its provider")
		}

		time.Sleep(2 * matchingWindow) //nolint:forbidigo // fake time in a synctest bubble
		select {
		case <-returned:
			t.Fatal("the match returned, so this proves nothing about one that hangs")
		default:
		}
		if s.Matching() {
			t.Fatal("still matching two windows after the hung match started")
		}
	})
}
