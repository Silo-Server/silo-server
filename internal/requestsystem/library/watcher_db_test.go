package library

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

const soon = Grace / 2

// lossCases start with a delivered movie that has one 1080p file, long known
// to the plugin.
var lossCases = map[string]func(w *world, title *pluginv1.RequestTitle, library int, item string, hd int){
	"the last file": func(w *world, title *pluginv1.RequestTitle, _ int, _ string, hd int) {
		w.gone(hd)
		w.quiet("just deleted")
		w.pass(soon)
		w.quiet("within the grace")
		w.pass(soon)
		w.news("after the grace", title)
		w.quiet("told once")
		w.back(hd)
		w.news("back again", title)
	},
	"replaced by a better one": func(w *world, title *pluginv1.RequestTitle, library int, item string, hd int) {
		w.gone(hd)
		w.quiet("just deleted")
		w.pass(soon)
		w.file(library, item, "2160p", "en")
		w.news("the replacement", title)
		w.pass(2 * Grace)
		w.quiet("the replaced file")
	},
	"replaced by one that came first": func(w *world, title *pluginv1.RequestTitle, library int, item string, hd int) {
		w.file(library, item, "2160p", "en")
		w.news("the replacement", title)
		w.gone(hd)
		w.quiet("just deleted")
		w.pass(2 * Grace)
		w.quiet("the replaced file")
	},
	"replaced by its like": func(w *world, title *pluginv1.RequestTitle, library int, item string, hd int) {
		w.gone(hd)
		w.quiet("just deleted")
		w.file(library, item, "1080p", "en")
		w.news("it settled", title)
		w.pass(2 * Grace)
		w.quiet("the replaced file")
	},
	"while another library is disabled": func(w *world, title *pluginv1.RequestTitle, _ int, item string, hd int) {
		other := w.library("movies")
		w.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, item, other)
		w.file(other, item, "2160p", "en")
		w.news("the 4K copy", title)
		w.enable(other, false)
		w.gone(hd)
		w.quiet("just deleted")
		w.pass(2 * Grace)
		w.quiet("the 4K copy is still on record")
		w.enable(other, true)
		w.news("after the grace", title)
		w.quiet("told once")
	},
	"only the 4K copy": func(w *world, title *pluginv1.RequestTitle, library int, item string, _ int) {
		uhd := w.file(library, item, "2160p", "en")
		w.news("the 4K copy", title)
		w.gone(uhd)
		w.quiet("just deleted")
		w.file(library, item, "720p", "en")
		w.news("a lesser copy", title)
		w.pass(Grace)
		w.news("after the grace", title)
	},
	"matched to another title": func(w *world, title *pluginv1.RequestTitle, _ int, item string, _ int) {
		other := newTitle(mediaMovie)
		w.request(other, "waiting")
		w.quiet("before the match")
		w.exec(`UPDATE media_items SET tmdb_id = $2 WHERE content_id = $1`, item, other.GetExternalIds()["tmdb"])
		w.news("the new title", other)
		w.pass(Grace)
		w.news("the old title", title)
	},
	"a disabled library": func(w *world, title *pluginv1.RequestTitle, library int, _ string, _ int) {
		w.enable(library, false)
		w.quiet("just disabled")
		w.pass(2 * Grace)
		w.quiet("still disabled")
		w.quiet("still disabled")
		w.enable(library, true)
		w.news("enabled again", title)
		w.enable(library, false)
		w.quiet("disabled again")
		w.exec(`DELETE FROM media_folders WHERE id = $1`, library)
		w.quiet("just deleted")
		w.pass(Grace)
		w.news("after the grace", title)
	},
	"while no server looked": func(w *world, title *pluginv1.RequestTitle, _ int, _ string, hd int) {
		w.gone(hd)
		w.quiet("just deleted")
		w.pass(2 * Grace)
		w.exec(`UPDATE request_system_turns SET swept_at = now() - interval '2 hours' WHERE plugin_id = $1`, w.owner.PluginID)
		w.quiet("the first sweep since")
		w.pass(Grace)
		w.news("after the grace", title)
	},
}

// What the plugin hears, and when, for each way a file can leave.
func TestSweepTellsLossesAfterGraceDB(t *testing.T) {
	for name, run := range lossCases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			title := newTitle(mediaMovie)
			library := w.library("movies")
			item := w.item(library, title)
			hd := w.file(library, item, "1080p", "en")
			w.request(title, "done")
			w.news("the first sweep", title)
			w.quiet("nothing happened")
			w.pass(2 * Grace) // nothing here is new any more
			run(w, title, library, item, hd)
		})
	}

	t.Run("one season", func(t *testing.T) {
		w := newWorld(t)
		title := newTitle(mediaSeries)
		library := w.library("series")
		series := w.item(library, title)
		w.episode(library, series, 1, 1, -30, "1080p")
		second := append(w.episode(library, series, 2, 1, -9, "1080p"), w.episode(library, series, 2, 2, -8, "1080p")...)
		w.request(title, "done")
		w.news("the first sweep", title)
		w.gone(second...)
		w.quiet("just deleted")
		w.pass(Grace)
		w.news("after the grace", title)
	})
}

// A loss is not told while another file of the title is being replaced: the
// plugin would read a title that is settling and wait.
func TestSweepTellsALossOnceTheTitleSettledDB(t *testing.T) {
	w := newWorld(t)
	title := newTitle(mediaSeries)
	library := w.library("series")
	series := w.item(library, title)
	first, fifth := w.episode(library, series, 1, 1, -100, "1080p"), w.episode(library, series, 5, 1, -10, "1080p")
	w.request(title, "done")
	w.news("the first sweep", title)
	w.gone(first...)
	w.quiet("season 1 is gone for good")
	w.pass(soon)
	w.gone(fifth...)
	w.quiet("season 5 is being replaced")
	w.pass(soon)
	w.quiet("season 5 is still being replaced")
	w.back(fifth...)
	w.news("season 5 is back", title)
	facts := w.ask(requestsystem.Person{}, title).GetTitles()[0]
	if facts.GetSettling() || len(facts.GetSeasons()) != 2 || len(facts.GetSeasons()[0].GetEpisodes()[0].GetFiles()) != 0 {
		t.Fatalf("the plugin was told and reads %v", facts)
	}
	w.quiet("told once")
}

// Titles nobody waits for are not followed, and a request that was delivered
// before anyone looked still learns that its title is gone.
func TestSweepFollowsLiveRequestsDB(t *testing.T) {
	w := newWorld(t)
	library := w.library("movies")
	over, gone := newTitle(mediaMovie), newTitle(mediaMovie)
	w.file(library, w.item(library, over), "1080p")
	w.request(over, "ended")
	record := w.request(gone, "done")
	w.quiet("the first sweep")
	w.pass(Grace)
	w.news("delivered and not there", gone)
	w.exec(`UPDATE request_system_records SET phase = 'ended' WHERE id = $1`, record)
	w.quiet("nothing is requested")
	if n := w.id(`SELECT count(*) FROM request_system_library WHERE plugin_id = $1`, w.owner.PluginID); n != 0 {
		t.Fatalf("%d titles nobody requests are still followed", n)
	}

	show, shows := newTitle(mediaSeries), w.library("series")
	series := w.item(shows, show)
	w.episode(shows, series, 1, 1, -1, "1080p")
	w.request(show, "waiting")
	w.news("the first episode", show)
	w.exec(`UPDATE media_items SET episode_metadata_incomplete = true WHERE content_id = $1`, series)
	w.news("a gap in the episode list", show)
	w.quiet("the same gap")
	w.exec(`UPDATE request_system_library SET episode_stamp = NULL WHERE plugin_id = $1`, w.owner.PluginID)
	w.exec(`UPDATE media_items SET episode_metadata_incomplete = false WHERE content_id = $1`, series)
	w.news("a correction before the first sweep after an upgrade", show)
	w.quiet("already corrected")
	w.episode(shows, series, 1, 2, -1)
	w.news("another episode listed", show)
	w.exec("UPDATE episodes SET air_date=current_date+1 WHERE series_id=$1 AND episode_number=2", series)
	w.news("an episode was postponed", show)
	w.exec("UPDATE episodes SET unlisted=true WHERE series_id=$1 AND episode_number=2", series)
	w.news("an episode was unlisted", show)
	w.quiet("unchanged listing")
}

// After a restore or a change of plugin nothing is known of a delivered title.
// One whose library is turned off is still not gone.
func TestForgottenTitleInADisabledLibraryIsNotGoneDB(t *testing.T) {
	for _, mediaType := range []string{mediaMovie, mediaSeries} {
		t.Run(mediaType, func(t *testing.T) {
			w := newWorld(t)
			title := newTitle(mediaType)
			library := w.library(mediaType)
			item := w.item(library, title)
			if mediaType == mediaSeries {
				w.episode(library, item, 1, 1, -30, "1080p")
			} else {
				w.file(library, item, "1080p", "en")
			}
			w.request(title, "done")
			w.enable(library, false)
			w.quiet("the first sweep")
			w.pass(2 * Grace)
			w.quiet("still disabled")
			if facts := w.ask(requestsystem.Person{}, title).GetTitles()[0]; !facts.GetSettling() {
				t.Fatalf("the plugin may take the title for deleted: %v", facts)
			}
			w.enable(library, true)
			w.news("enabled again", title)

			w.exec(`DELETE FROM request_system_library WHERE plugin_id = $1`, w.owner.PluginID)
			w.enable(library, false)
			w.quiet("forgotten again")
			w.exec(`UPDATE media_files SET missing_since = now() WHERE media_folder_id = $1`, library)
			w.quiet("deleted while disabled")
			w.pass(Grace)
			w.news("after the grace", title)
		})
	}
}

// An unreachable root is left alone by the scanner, so nothing is told; the
// same library removed is told.
func TestUnreachableRootIsNotADeletionDB(t *testing.T) {
	w := newWorld(t)
	title := newTitle(mediaMovie)
	library := w.library("movies")
	root := filepath.Join(t.TempDir(), "movies")
	if err := os.MkdirAll(filepath.Join(root, "Film (2026)"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"Film (2026).mkv", "Film (2026) - 2160p.mkv"} {
		content := make([]byte, 200<<10)
		content[0] = byte(i + 1)
		if err := os.WriteFile(filepath.Join(root, "Film (2026)", name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scan := func() {
		t.Helper()
		folder := &models.MediaFolder{ID: library, Type: "movies", Paths: []string{root}, Enabled: true}
		if _, err := scanner.NewScanner(scanner.NewFileRepository(w.pool), "", nil, 1, false, time.Hour).ScanFolder(t.Context(), folder); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	item := w.item(library, title)
	w.exec(`UPDATE media_files SET content_id = $2 WHERE media_folder_id = $1`, library, item)
	w.request(title, "done")
	w.news("the first sweep", title)

	if err := os.Rename(root, root+"-offline"); err != nil {
		t.Fatal(err)
	}
	scan()
	w.quiet("the root is offline")
	w.pass(2 * Grace)
	w.quiet("the root is still offline")

	// The same scan of a root that answers does notice a deletion.
	if err := os.Rename(root+"-offline", root); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "Film (2026)", "Film (2026).mkv")); err != nil {
		t.Fatal(err)
	}
	scan()
	if n := w.id(`SELECT count(*) FROM media_files WHERE media_folder_id = $1 AND missing_since IS NOT NULL`, library); n != 1 {
		t.Fatalf("the scan of the reachable root marked %d files missing, want 1", n)
	}

	w.exec(`DELETE FROM media_folders WHERE id = $1`, library)
	w.quiet("the library was just removed")
	w.pass(Grace)
	w.news("after the grace", title)
}

// Two servers that read the same state cannot both tell the plugin, even when
// one of them has lost its turn.
func TestSweepsTellOnceDB(t *testing.T) {
	w := newWorld(t)
	library := w.library("movies")
	const count = 40
	var items []string
	for range count {
		title := newTitle(mediaMovie)
		items = append(items, w.item(library, title))
		w.request(title, "waiting")
	}
	w.exec(`INSERT INTO request_system_turns (plugin_id, capability_id, sweep_claim, sweep_until, watching_since)
		VALUES ($1, $2, 'ours', now() + interval '1 minute', now())`, w.owner.PluginID, w.owner.CapabilityID)
	for _, resolution := range []string{"1080p", "2160p"} { // the first comparison and a later one
		for _, item := range items {
			w.file(library, item, resolution)
		}
		servers := []*Watcher{w.watcher, NewWatcher(w.pool)}
		var changed, tell [2][]*title
		for i, server := range servers {
			titles, err := server.titles(t.Context(), w.owner)
			if err != nil {
				t.Fatal(err)
			}
			if changed[i], tell[i], err = server.compare(t.Context(), w.owner, titles, time.Now(), time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := w.watcher.save(t.Context(), w.owner, "lost", changed[0], tell[0]); n != 0 || err != nil {
			t.Fatalf("a page of a sweep that lost its turn = %d, %v; want nothing saved", n, err)
		}
		var told [2]int
		var errs [2]error
		var both sync.WaitGroup
		for i, server := range servers {
			both.Go(func() { told[i], errs[i] = server.save(t.Context(), w.owner, "ours", changed[i], tell[i]) })
		}
		both.Wait()
		if errs[0] != nil || errs[1] != nil || told[0]+told[1] != count {
			t.Fatalf("the servers told %v changes, %v; want %d together", told, errs, count)
		}
	}

	w.told()
	w.exec(`DELETE FROM request_system_library WHERE plugin_id = $1`, w.owner.PluginID)
	if n, err := w.watcher.Sweep(t.Context(), w.owner); n != 0 || err != nil {
		t.Fatalf("a sweep beside another = %d, %v; want nothing done", n, err)
	}
	if n, err := w.watcher.sweep(t.Context(), w.owner, "lost", time.Now()); n != 0 || err != nil {
		t.Fatalf("a sweep that lost its turn = %d, %v; want nothing done", n, err)
	}
	w.exec(`UPDATE request_system_turns SET sweep_until = now() WHERE plugin_id = $1`, w.owner.PluginID)
	if n, err := w.watcher.Sweep(t.Context(), w.owner); n != count || err != nil {
		t.Fatalf("a sweep after a dead server's = %d, %v; want %d changes", n, err, count)
	}
}

// A book is found by any ID its catalog item has, and told gone only when it
// was there. Of a type without libraries nothing is ever told.
func TestOtherTypesDB(t *testing.T) {
	w := newWorld(t)
	books := w.library("audiobooks")
	id := newTitle("audiobook").GetExternalIds()["tmdb"]
	book := &pluginv1.RequestTitle{MediaType: "audiobook", ExternalIds: map[string]string{"asin": id, "isbn": "9" + id}, Name: "Book"}
	album := &pluginv1.RequestTitle{MediaType: "music", ExternalIds: map[string]string{"asin": id}, Name: "Album"}
	unknown := &pluginv1.RequestTitle{MediaType: "audiobook", ExternalIds: map[string]string{"asin": "0" + id}, Name: "Unknown"}
	w.request(book, "working")
	w.request(album, "done")
	w.request(unknown, "done")
	facts := func(want ...string) {
		t.Helper()
		for i, one := range w.ask(requestsystem.Person{}, book, album, unknown).GetTitles() {
			got := describe(one)
			if one.GetUntracked() {
				got = "untracked"
			}
			if got != want[i] {
				t.Fatalf("title %d: %s, want %s", i, got, want[i])
			}
		}
	}
	w.quiet("nothing there")
	facts("absent", "untracked", "absent")

	file := w.file(books, w.item(books, &pluginv1.RequestTitle{MediaType: "audiobook", ExternalIds: map[string]string{"isbn": "9" + id, "asin": "another edition " + id}}), "")
	w.news("it arrived", book)
	facts("[0]", "untracked", "absent")
	w.pass(2 * Grace)
	w.quiet("what was never seen is not gone")
	w.gone(file)
	w.quiet("just deleted")
	w.pass(Grace)
	w.news("after the grace", book)
}

// A plugin may write an ISBN with ten digits or hyphens. The catalog keeps
// thirteen digits.
func TestBookIsFoundByAnyFormOfItsISBNDB(t *testing.T) {
	w := newWorld(t)
	books := w.library("ebooks")
	stored := &pluginv1.RequestTitle{MediaType: "ebook", ExternalIds: map[string]string{"isbn": "9780306406157"}}
	w.file(books, w.item(books, stored), "")
	written := []string{"0-306-40615-2", "978-0-306-40615-7", "9780306406157"}
	for i, facts := range w.ask(requestsystem.Person{}, bookWith(written[0]), bookWith(written[1]), bookWith(written[2])).GetTitles() {
		if !facts.GetPresent() {
			t.Errorf("not found by %s", written[i])
		}
		if !requestsystem.SameTitle(bookWith(written[i]), stored) {
			t.Errorf("%s names another title", written[i])
		}
	}
}

func bookWith(isbn string) *pluginv1.RequestTitle {
	return &pluginv1.RequestTitle{MediaType: "ebook", ExternalIds: map[string]string{"isbn": isbn}, Name: "Book"}
}
