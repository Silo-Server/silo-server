package tv

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"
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
