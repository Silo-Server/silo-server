package literaryworks

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type editionLinkFixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	repo    *Repository
	service *Service
	prefix  string
	title   string
	person  int64
	library int
	ids     []string
}

func newEditionLinkFixture(t *testing.T) *editionLinkFixture {
	t.Helper()
	pool := newLiteraryWorksTestPool(t)
	suffix := time.Now().UnixNano()
	f := &editionLinkFixture{t: t, pool: pool, repo: NewRepository(pool), prefix: fmt.Sprintf("edition-%d-", suffix), person: suffix}
	f.service = NewService(f.repo)
	f.title = f.prefix + "title"
	if _, err := pool.Exec(t.Context(), `INSERT INTO people (id, name) VALUES ($1, $2)`, f.person, f.prefix+"author"); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('ebooks', $1, true) RETURNING id`, f.prefix+"library").Scan(&f.library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM literary_works WHERE work_id IN (SELECT work_id FROM literary_work_items WHERE content_id=ANY($1))`, f.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id=ANY($1)`, f.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE id=$1`, f.person)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id=$1`, f.library)
	})
	return f
}

func (f *editionLinkFixture) add(name, format, title string) string {
	f.t.Helper()
	id := f.prefix + name
	if title == "" {
		title = f.title
	}
	if _, err := f.pool.Exec(f.t.Context(), `INSERT INTO media_items (content_id, type, title) VALUES ($1,$2,$3)`, id, format, title); err != nil {
		f.t.Fatal(err)
	}
	f.ids = append(f.ids, id)
	if _, err := f.pool.Exec(f.t.Context(), `INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1,$2,$3,7)`, time.Now().UnixNano(), id, f.person); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1,$2)`, id, f.library); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// hold removes the edition from its library, as the file removal grace does
// while the edition's file is missing.
func (f *editionLinkFixture) hold(id string) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `DELETE FROM media_item_libraries WHERE content_id=$1`, id); err != nil {
		f.t.Fatal(err)
	}
}

func (f *editionLinkFixture) link(ids ...string) string {
	f.t.Helper()
	// Explicit work IDs let the fixture create separate manually curated works
	// even when their titles and authors match.
	workID := f.prefix + "work-" + ids[0]
	if _, err := f.repo.CreateWork(f.t.Context(), CreateWorkParams{WorkID: workID, CanonicalTitle: f.title}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.service.LinkItems(f.t.Context(), workID, ids); err != nil {
		f.t.Fatal(err)
	}
	return workID
}

func (f *editionLinkFixture) assertWork(id, want string) {
	f.t.Helper()
	got, err := f.repo.GetFirstWorkIDForContentIDs(f.t.Context(), []string{id})
	if err != nil || got != want {
		f.t.Fatalf("item %s work=%q err=%v, want %q", id, got, err, want)
	}
}

func TestAutoLinkEditionsPreservesIgnoresAndExistingWorks(t *testing.T) {
	for _, scenario := range []string{"all editions", "ignored source", "ignored best", "ignored earlier candidate", "ignored work member", "source ignored work member", "other work"} {
		t.Run(scenario, func(t *testing.T) {
			f := newEditionLinkFixture(t)
			source := f.add("source", FormatEbook, "")
			best := f.add("a-best", FormatAudiobook, "")
			second := f.add("b-second", FormatAudiobook, "")
			third := f.add("c-third", FormatAudiobook, "")
			// Same-format work members are not part of the opposite-format
			// candidate query; ignores against them must still be respected.
			member := f.add("member", FormatEbook, f.prefix+"old title")
			work := f.link(best, member)
			wantSource, wantSecond, wantThird := work, work, work
			var from, to string
			switch scenario {
			case "ignored source":
				from, to, wantSecond = source, second, ""
			case "ignored best":
				from, to, wantSecond = second, best, ""
			case "ignored earlier candidate":
				from, to, wantThird = second, third, ""
			case "ignored work member":
				from, to, wantSecond = second, member, ""
			case "source ignored work member":
				from, to = member, source
				wantSource, wantSecond, wantThird = "", "", ""
			case "other work":
				wantThird = f.link(third)
			}
			if from != "" {
				if err := f.service.IgnoreMatch(t.Context(), from, to, 0); err != nil {
					t.Fatal(err)
				}
			}
			linkedWork, linked, err := f.service.AutoLinkContent(t.Context(), source)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "source ignored work member" {
				if !linked || linkedWork == "" || linkedWork == work {
					t.Fatalf("eligible editions did not form a separate work: work=%q linked=%t", linkedWork, linked)
				}
				wantSource, wantSecond, wantThird = linkedWork, linkedWork, linkedWork
			}
			f.assertWork(source, wantSource)
			f.assertWork(best, work)
			f.assertWork(second, wantSecond)
			f.assertWork(third, wantThird)
		})
	}
}

// An opposite-format edition sharing only a work id claim, under another
// title, is a candidate and carries its claim; one claiming another work is
// not. AutoLinkContent then links the two.
func TestCandidatesIncludeEditionsSharingOnlyAWorkIDDB(t *testing.T) {
	f := newEditionLinkFixture(t)
	source := f.add("source", FormatEbook, "")
	sharing := f.add("sharing", FormatAudiobook, f.prefix+"subtitled title")
	other := f.add("other", FormatAudiobook, f.prefix+"another title")
	work := f.prefix + "W"
	for id, value := range map[string]string{source: work, sharing: work, other: work + "X"} {
		if _, err := f.pool.Exec(t.Context(), `
			INSERT INTO media_item_work_ids (content_id, provider, provider_id, evidence, source) VALUES ($1, 'openlibrary_work', $2, 'isbn', 'books-metadata')`,
			id, value); err != nil {
			t.Fatal(err)
		}
	}
	item, err := f.repo.GetMatchItem(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	candidates, _, err := f.repo.listMatchCandidatesPage(t.Context(), item.MatchItem, 20, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].ContentID != sharing ||
		candidates[0].WorkIDs["openlibrary_work"] != (WorkID{ID: work, Evidence: "isbn"}) {
		t.Fatalf("candidates = %+v, want only %s with its work id", candidates, sharing)
	}
	if _, linked, err := f.service.AutoLinkContent(t.Context(), source); err != nil || !linked {
		t.Fatalf("AutoLinkContent = %v, %v; want linked", linked, err)
	}
	linked, err := f.repo.GetFirstWorkIDForContentIDs(t.Context(), []string{source})
	if err != nil {
		t.Fatal(err)
	}
	f.assertWork(sharing, linked)
	f.assertWork(other, "")
}

// An edition in no library, as one the file removal grace holds, is neither
// offered as a candidate nor used to start or join a work, whether it is the
// ebook or the audiobook. A held edition keeps the work link it had.
func TestMatchingLeavesOutHeldEditionsDB(t *testing.T) {
	for _, format := range []string{FormatEbook, FormatAudiobook} {
		t.Run(format, func(t *testing.T) {
			f := newEditionLinkFixture(t)
			other := FormatAudiobook
			if format == FormatAudiobook {
				other = FormatEbook
			}
			held := f.add("held", format, "")
			source := f.add("source", other, "")
			f.hold(held)

			candidates, err := f.service.ListCandidates(t.Context(), source, 20)
			if err != nil {
				t.Fatal(err)
			}
			if len(candidates) != 0 {
				t.Fatalf("candidates for %s = %+v, want none: the match is held", source, candidates)
			}
			if candidates, err := f.service.ListCandidates(t.Context(), held, 20); err != nil || len(candidates) != 0 {
				t.Fatalf("candidates for the held edition = %+v, %v; want none", candidates, err)
			}
			for _, id := range []string{source, held} {
				if _, linked, err := f.service.AutoLinkContent(t.Context(), id); err != nil || linked {
					t.Fatalf("AutoLinkContent(%s) = %v, %v; want not linked", id, linked, err)
				}
			}
			f.assertWork(source, "")
			f.assertWork(held, "")

			// A held edition already in a work keeps its link and is not used
			// to bring another edition into that work.
			linkedHeld := f.add("linked-held", format, "")
			work := f.link(linkedHeld)
			f.hold(linkedHeld)
			if _, linked, err := f.service.AutoLinkContent(t.Context(), source); err != nil || linked {
				t.Fatalf("AutoLinkContent(%s) with a held work member = %v, %v; want not linked", source, linked, err)
			}
			f.assertWork(source, "")
			f.assertWork(linkedHeld, work)
		})
	}
}

// autoLinkItems rechecks membership when it persists: an anchor that left
// every library after it was selected is not linked, and nothing joins its
// work through it.
func TestAutoLinkItemsSkipsAnchorHeldSinceSelectionDB(t *testing.T) {
	f := newEditionLinkFixture(t)
	source := f.add("source", FormatEbook, "")
	best := f.add("best", FormatAudiobook, "")
	work := f.prefix + "auto"
	if _, err := f.repo.CreateWork(t.Context(), CreateWorkParams{WorkID: work, CanonicalTitle: f.title}); err != nil {
		t.Fatal(err)
	}
	f.hold(best)
	linked, err := f.repo.autoLinkItems(t.Context(), work, []LinkItemParams{
		{ContentID: source, FormatType: FormatEbook, LinkSource: LinkMetadataMatch, Confidence: 1},
		{ContentID: best, FormatType: FormatAudiobook, LinkSource: LinkMetadataMatch, Confidence: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if linked {
		t.Fatal("autoLinkItems linked a work whose chosen match is held")
	}
	f.assertWork(source, "")
	f.assertWork(best, "")
}
