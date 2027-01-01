package tv

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func TestEpisodeChoiceDB(t *testing.T) {
	f := newContentFixture(t)
	drama := f.prefix + "show-drama"
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, unlisted) VALUES
		($1 || '-s', $1, 0, 1, 'Behind the scenes', '', false), ($1 || '-x', $1, 2, 1, 'Snow', 'A quiet Christmas at home.', false)`, drama)
	special := f.addFile(t, fileSeed{Item: drama, Episode: drama + "-s", Folder: f.folderID, Minutes: 10})
	christmas := f.addFile(t, fileSeed{Item: drama, Episode: drama + "-x", Folder: f.folderID, Minutes: 30})
	first, comedy := f.shows["show-drama"], f.shows["show-comedy"]
	series := []string{drama, f.prefix + "show-comedy"}

	for name, test := range map[string]struct {
		choice EpisodeChoice
		want   []int
	}{
		"no specials":           {EpisodeChoice{SkipSpecials: true}, []int{first[0], first[1], christmas, comedy[0], comedy[1]}},
		"one season of a show":  {EpisodeChoice{Seasons: []SeasonChoice{{drama, []int{2}}}}, []int{christmas, comedy[0], comedy[1]}},
		"specials named anyway": {EpisodeChoice{SkipSpecials: true, Seasons: []SeasonChoice{{drama, []int{0}}}}, []int{special, comedy[0], comedy[1]}},
		"mentions, any case":    {EpisodeChoice{Mentions: []string{"christmas", "(none)"}}, []int{christmas}},
		"whole words alone":     {EpisodeChoice{Mentions: []string{"christ", "now"}}, nil},
	} {
		content, err := NormalizeContent(Content{Sources: ContentSources{SeriesIDs: series}, Episodes: &test.choice})
		if err != nil {
			t.Fatal(err)
		}
		read, err := ParseRuleContent(MarshalContent(content)) // as a rule stores it
		if err != nil {
			t.Fatal(err)
		}
		candidates, _, err := f.source.Candidates(context.Background(), f.pool, CandidateQuery{Rule: read})
		if err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, c := range candidates {
			got = append(got, c.FileID)
		}
		slices.Sort(got)
		slices.Sort(test.want)
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: files %v, want %v", name, got, test.want)
		}
	}
}

// A show's place outlives its slots: it is stored with the rule, and a rule
// edit keeps it.
func TestRotationProgressOutlivesItsSlotsDB(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	drama := f.prefix + "show-drama"
	for i := 3; i <= 60; i++ {
		f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted) VALUES ($1 || '-e' || $2::int, $1, 1, $2, '', false)`, drama, i)
		f.addFile(t, fileSeed{Item: drama, Episode: drama + "-e" + strconv.Itoa(i), Folder: f.folderID, Minutes: 30})
	}
	content, err := NormalizeContent(Content{Sources: ContentSources{SeriesIDs: []string{drama}}, Rotation: &Rotation{}})
	if err != nil {
		t.Fatal(err)
	}
	channelID := f.addChannel(t, "Rotation", true, string(MarshalContent(content)))
	f.exec(t, `UPDATE tv_virtual_rules SET ordering = 'shuffle_shows', anchor_at = $2 WHERE channel_id = $1`, channelID, time.Now())
	if _, err := f.materializer.Materialize(ctx, channelID, time.Now()); err != nil {
		t.Fatal(err)
	}
	// What the preview shows of the channel is what a build then stores.
	rule, err := f.repo.GetRule(ctx, channelID)
	if err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(100 * time.Minute)
	preview, err := f.materializer.Preview(ctx, rule, soon, PreviewOptions{ChannelID: channelID})
	if err != nil {
		t.Fatal(err)
	}
	if first := preview.Entries[0]; first.EpisodeNumber == nil || *first.EpisodeNumber != 4 || first.StartAt.After(soon) {
		t.Fatalf("the preview starts at %+v, want episode 4, on air", first)
	}
	if fresh, err := f.materializer.Preview(ctx, rule, soon, PreviewOptions{}); err != nil || *fresh.Entries[0].EpisodeNumber != 1 {
		t.Fatalf("without a channel the preview starts at %+v (%v), want episode 1", fresh.Entries[0], err)
	}
	// Five hours on, ten episodes have started; then every slot is lost.
	later := time.Now().Add(5*time.Hour - time.Minute)
	if _, err := f.materializer.Materialize(ctx, channelID, later); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `DELETE FROM tv_epg_programs WHERE channel_id = $1`, channelID)
	f.exec(t, `UPDATE tv_virtual_rules SET seed = seed + 1 WHERE channel_id = $1`, channelID)
	if _, err := f.materializer.Materialize(ctx, channelID, later); err != nil {
		t.Fatal(err)
	}
	if first := f.channelSlots(t, channelID)[0]; first.EpisodeNumber == nil || *first.EpisodeNumber != 11 {
		t.Fatalf("the show goes on at %v, want episode 11", first.EpisodeNumber)
	}
}

// A channel's versions choice is judged for each movie and each episode, over
// the versions in the libraries it keeps, and stored with the rule.
func TestVersionChoiceDB(t *testing.T) {
	f := newContentFixture(t)
	elsewhere := f.addLibrary(t, "elsewhere")
	version := func(item, episode string, folder, minutes int, resolution string, width int) int {
		id := f.addFile(t, fileSeed{Item: item, Episode: episode, Folder: folder, Minutes: minutes})
		f.exec(t, `UPDATE media_files SET resolution = $2, video_tracks = jsonb_build_array(jsonb_build_object('width', $3::int)) WHERE id = $1`, id, resolution, width)
		return id
	}
	movie := func(name string, folders ...int) string {
		return f.addItem(t, name, "movie", name, "Versions-"+f.prefix, append(folders, f.folderID)...)
	}
	both, only, cut, wide, split, edition := movie("both"), movie("only"), movie("cut"), movie("wide"), movie("split", elsewhere), movie("edition")
	both4K, bothHD := version(both, "", f.folderID, 90, "2160p", 3840), version(both, "", f.folderID, 90, "1080p", 1920)
	only4K := version(only, "", f.folderID, 90, "4K", 3840)
	// A 4K cut of another length does not play whole in the shorter one's slot.
	cutHD, cut4K := version(cut, "", f.folderID, 90, "1080p", 1920), version(cut, "", f.folderID, 120, "2160p", 3840)
	// Its tracks say 4K, as playback reads them, though its label does not.
	wide4K := version(wide, "", f.folderID, 90, "", 3840)
	splitHD, split4K := version(split, "", f.folderID, 90, "1080p", 1920), version(split, "", elsewhere, 90, "2160p", 3840)
	// Playback never swaps one edition for another, however long they are.
	editionHD, edition4K := version(edition, "", f.folderID, 90, "1080p", 1920), version(edition, "", f.folderID, 90, "2160p", 3840)
	f.exec(t, `UPDATE media_files SET edition_key = 'remastered' WHERE id = $1`, edition4K)
	show := f.addItem(t, "versions-show", "series", "Versions", "Versions-"+f.prefix, f.folderID)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted) VALUES
		($1 || '-e1', $1, 1, 1, 'One', false), ($1 || '-e2', $1, 1, 2, 'Two', false)`, show)
	episode4K, episodeHD := version(show, show+"-e1", f.folderID, 30, "2160p", 3840), version(show, show+"-e2", f.folderID, 30, "1080p", 1920)

	for _, test := range []struct {
		name      string
		choice    VersionChoice
		libraries []int
		want      []int
	}{
		{"any plays the oldest", VersionsAny, nil, []int{both4K, only4K, cutHD, wide4K, splitHD, editionHD, episode4K, episodeHD}},
		{"skip 4K-only", VersionsSkip4KOnly, nil, []int{bothHD, cutHD, splitHD, editionHD, episodeHD}},
		{"has 4K", VersionsHas4K, nil, []int{bothHD, only4K, cut4K, wide4K, splitHD, edition4K, episode4K}},
		{"has 4K in one library", VersionsHas4K, []int{f.folderID}, []int{bothHD, only4K, cut4K, wide4K, edition4K, episode4K}},
		{"skip 4K-only in the other", VersionsSkip4KOnly, []int{elsewhere}, nil},
		{"any in the other", VersionsAny, []int{elsewhere}, []int{split4K}},
	} {
		t.Run(test.name, func(t *testing.T) {
			filter := filterOf(ScopeBoth, catalog.QueryRule{Field: "genre", Op: "is", Value: "Versions-" + f.prefix})
			filter.LibraryIDs = test.libraries
			content, err := NormalizeContent(Content{Filter: filter, Versions: test.choice})
			if err != nil {
				t.Fatal(err)
			}
			read, err := ParseRuleContent(MarshalContent(content)) // as a rule stores it
			if err != nil {
				t.Fatal(err)
			}
			got := f.files(t, read.Content)
			slices.Sort(test.want)
			if !slices.Equal(got, test.want) {
				t.Errorf("files %v, want %v", got, test.want)
			}
		})
	}
}

// A channel that starts to play other versions of its episodes goes on with
// the episode after the one on air, though every file of it is another.
func TestVersionChoiceKeepsThePlaceDB(t *testing.T) {
	for name, rule := range map[string]struct {
		ordering string
		rotation *Rotation
	}{
		"in order":            {"oldest_first", nil},
		"a rotation of shows": {"shuffle_shows", &Rotation{}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newContentFixture(t)
			ctx := context.Background()
			show := f.addItem(t, "place-show", "series", "Place", "Place-"+f.prefix, f.folderID)
			for i := 1; i <= 6; i++ {
				episode := show + "-e" + strconv.Itoa(i)
				f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted) VALUES ($1, $2, 1, $3, '', false)`, episode, show, i)
				for _, resolution := range []string{"2160p", "1080p"} {
					id := f.addFile(t, fileSeed{Item: show, Episode: episode, Folder: f.folderID, Minutes: 30})
					f.exec(t, `UPDATE media_files SET resolution = $2 WHERE id = $1`, id, resolution)
				}
			}
			selector := func(versions VersionChoice) string {
				content, err := NormalizeContent(Content{Sources: ContentSources{SeriesIDs: []string{show}}, Versions: versions, Rotation: rule.rotation})
				if err != nil {
					t.Fatal(err)
				}
				return string(MarshalContent(content))
			}
			start := time.Now().Truncate(time.Second)
			channelID := f.addChannel(t, "Place", true, selector(VersionsAny))
			f.exec(t, `UPDATE tv_virtual_rules SET ordering = $2, anchor_at = $3 WHERE channel_id = $1`, channelID, rule.ordering, start)
			if _, err := f.materializer.Materialize(ctx, channelID, start); err != nil {
				t.Fatal(err)
			}

			f.exec(t, `UPDATE tv_virtual_rules SET selector = $2 WHERE channel_id = $1`, channelID, selector(VersionsSkip4KOnly))
			thirdOnAir := start.Add(70 * time.Minute)
			stored, err := f.repo.GetRule(ctx, channelID)
			if err != nil {
				t.Fatal(err)
			}
			preview, err := f.materializer.Preview(ctx, stored, thirdOnAir, PreviewOptions{ChannelID: channelID})
			if err != nil {
				t.Fatal(err)
			}
			if len(preview.Entries) < 2 || *preview.Entries[0].EpisodeNumber != 3 || *preview.Entries[1].EpisodeNumber != 4 {
				t.Errorf("the preview goes on with %+v, want episode 4 after episode 3", preview.Entries[:min(2, len(preview.Entries))])
			}
			if _, err := f.materializer.Materialize(ctx, channelID, thirdOnAir); err != nil {
				t.Fatal(err)
			}
			slots := f.channelSlots(t, channelID)
			for i, want := range []int{1, 2, 3, 4, 5, 6, 1} {
				if got := *slots[i].EpisodeNumber; got != want {
					t.Errorf("slot %d plays episode %d, want %d", i, got, want)
				}
			}

			// One server counts episode 5. By another's slower clock episode 4 is
			// still on air, and its file is gone when the versions change back.
			fifth := slots[4].StartAt
			if _, err := f.materializer.Materialize(ctx, channelID, fifth); err != nil {
				t.Fatal(err)
			}
			gone := *slots[3].FileID
			f.exec(t, `UPDATE media_files SET missing_since = now() WHERE id = $1`, gone)
			f.exec(t, `UPDATE tv_virtual_rules SET selector = $2 WHERE channel_id = $1`, channelID, selector(VersionsAny))
			if _, err := f.materializer.materialize(ctx, channelID, OnAirReplacement{}, func() time.Time { return fifth.Add(-time.Second) }); err != nil {
				t.Fatal(err)
			}
			for _, slot := range f.channelSlots(t, channelID) {
				if *slot.FileID == gone {
					t.Errorf("the slot at %v plays the file that is gone", slot.StartAt)
				}
			}
		})
	}
}

// The guide laid out when the versions change stands: later builds only add to
// its end. Whether a movie's new place could upset it depends on the draw, so
// several seeds are tried, which takes the test over a second.
func TestVersionChoiceLeavesTheNewGuideAloneDB(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	genre := "Guide-" + f.prefix
	version := func(item, episode string, minutes int) {
		for _, resolution := range []string{"2160p", "1080p"} {
			id := f.addFile(t, fileSeed{Item: item, Episode: episode, Folder: f.folderID, Minutes: minutes})
			f.exec(t, `UPDATE media_files SET resolution = $2 WHERE id = $1`, id, resolution)
		}
	}
	for i := range 8 {
		name := "guide-movie-" + strconv.Itoa(i)
		version(f.addItem(t, name, "movie", name, genre, f.folderID), "", 90)
	}
	for _, name := range []string{"guide-a", "guide-b"} {
		show := f.addItem(t, name, "series", name, genre, f.folderID)
		for i := 1; i <= 12; i++ {
			episode := show + "-e" + strconv.Itoa(i)
			f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted) VALUES ($1, $2, 1, $3, '', false)`, episode, show, i)
			version(show, episode, 30)
		}
	}
	selector := func(versions VersionChoice) string {
		content, err := NormalizeContent(Content{Filter: filterOf(ScopeBoth, catalog.QueryRule{Field: "genre", Op: "is", Value: genre}), Versions: versions, Rotation: &Rotation{}})
		if err != nil {
			t.Fatal(err)
		}
		return string(MarshalContent(content))
	}
	start := time.Now().Truncate(time.Second)
	for seed := range 12 {
		channelID := f.addChannel(t, "Guide "+strconv.Itoa(seed), true, selector(VersionsAny))
		f.exec(t, `UPDATE tv_virtual_rules SET ordering = 'shuffle_shows', anchor_at = $2, seed = $3 WHERE channel_id = $1`, channelID, start, seed)
		build := func(after time.Duration) MaterializeResult {
			result, err := f.materializer.Materialize(ctx, channelID, start.Add(after))
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		build(0)
		build(7 * time.Hour) // counts what has started, before the versions change
		f.exec(t, `UPDATE tv_virtual_rules SET selector = $2 WHERE channel_id = $1`, channelID, selector(VersionsSkip4KOnly))
		build(7 * time.Hour)
		if later := build(12 * time.Hour); later.Deleted > 0 {
			t.Errorf("seed %d: a later build replaced %d slots of the guide", seed, later.Deleted)
		}
	}
}
