package bookworks

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/notifications"
)

// Each new audiobook and ebook is announced once, also the second edition of a
// known book. What happens to the book itself is no news.
func TestOnlyNewEditionsAreAnnouncedDB(t *testing.T) {
	s := newShelf(t)
	detector := notifications.NewAvailabilityDetector(notifications.NewReleaseRepository(s.pool))
	scanned := func() {
		kinds := notifications.AvailabilityKinds{Audiobooks: true, Ebooks: true}
		detector.HandleIngestCompleted(t.Context(), s.library, false, []string{"/" + s.tag}, kinds)
		detector.HandleIngestCompleted(t.Context(), s.library, true, nil, kinds)
	}
	t.Cleanup(func() {
		for _, table := range []string{"release_events", "item_availability", "notification_content_seed_state"} {
			_, _ = s.pool.Exec(context.Background(), `DELETE FROM `+table+` WHERE library_id = $1`, s.library)
		}
	})
	wantAnnounced := func(when string, want ...string) {
		t.Helper()
		scanned()
		if got := s.strings(`SELECT kind || ' ' || item_id FROM release_events WHERE library_id = $1 ORDER BY item_id`, s.library); !slices.Equal(got, want) {
			t.Fatalf("announced after %s: %q, want %q", when, got, want)
		}
	}

	audio := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	s.ensure(audio)
	wantAnnounced("the first scan of the library")

	ebook := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	other := s.add(book{title: "Another Name", author: "Someone", openLibrary: 4})
	s.ensure(ebook)
	s.ensure(other)
	s.wantTogether(audio, ebook)
	news := []string{"ebook " + ebook, "audiobook " + other}
	wantAnnounced("two new files", news...)

	s.claim(audio, 1, "7")
	if got := s.ensure(audio); got != s.openLibraryID(1) {
		t.Fatalf("work = %s, want the ID its edition names", got)
	}
	wantAnnounced("the book got its catalog ID", news...)

	s.claim(audio, 4, claimSourceFile)
	s.ensure(audio)
	s.wantTogether(audio, other)
	wantAnnounced("two books became one", news...)

	s.claim(other, 5, claimSourceFile)
	s.ensure(other)
	if s.workOf(other) == s.workOf(audio) {
		t.Fatal("the corrected edition is still in the other book")
	}
	wantAnnounced("an edition got a book of its own", news...)
}
