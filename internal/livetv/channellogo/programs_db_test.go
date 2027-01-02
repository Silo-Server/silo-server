package channellogo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// The publisher seals a program's image address under the program's row and
// ProgramStore opens it: the two agree, the address is answered only for a
// program a viewer's guide shows, and a program without an image, or a
// store with another key, answers none.
func TestProgramStoreReadsWhatThePublisherSealedDB(t *testing.T) {
	f := newLogoStoreFixture(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Hour)
	publisher := epg.NewPublisher(f.pool)
	publisher.Cipher = f.cipher
	programs := []livetv.GuideProgram{
		{ChannelKey: "g1", StartAt: start, EndAt: start.Add(time.Hour), Title: "With an image", Icon: livetv.NewSecret("http://img.example/still.jpg")},
		{ChannelKey: "g1", StartAt: start.Add(time.Hour), EndAt: start.Add(2 * time.Hour), Title: "Without"},
		{ChannelKey: "g1", StartAt: start.Add(2 * time.Hour), EndAt: start.Add(3 * time.Hour), Title: "With typed images",
			Icon: livetv.NewSecret("http://img.example/icon.jpg"), Images: livetv.GuideImages{Still: livetv.NewSecret("http://img.example/still.jpg"),
				Backdrop: livetv.NewSecret("http://img.example/backdrop.jpg"), Poster: livetv.NewSecret("http://img.example/poster.jpg")}},
	}
	publish := func(generation int64) {
		t.Helper()
		if _, err := publisher.Publish(ctx, f.guide.ID, generation, func(yield func(livetv.GuideProgram) bool) {
			for _, p := range programs {
				if !yield(p) {
					return
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	publish(f.guide.ConfigGeneration)
	ids := map[string]map[string]string{} // channel -> title -> program id
	rows, err := f.pool.Query(ctx, `SELECT channel_id, title, id FROM tv_epg_programs WHERE channel_id = ANY($1)`,
		[]string{f.ids["id:both"], f.ids["id:icon"]})
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var channel, title, id string
		if err := rows.Scan(&channel, &title, &id); err != nil {
			t.Fatal(err)
		}
		if ids[channel] == nil {
			ids[channel] = map[string]string{}
		}
		ids[channel][title] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	withImage, without := ids[f.ids["id:both"]]["With an image"], ids[f.ids["id:both"]]["Without"]
	hidden := ids[f.ids["id:icon"]]["With an image"]
	if withImage == "" || without == "" || hidden == "" {
		t.Fatalf("published rows: %v", ids)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET enabled = false WHERE id = $1`, f.ids["id:icon"]); err != nil {
		t.Fatal(err)
	}

	got, err := NewProgramStore(f.pool, f.cipher).Candidates(ctx, []string{withImage, without, hidden})
	if err != nil {
		t.Fatal(err)
	}
	if c := got[withImage]; len(c) != 1 || c[0].Address.Reveal() != "http://img.example/still.jpg" || c[0].SourceID != f.guide.ID {
		t.Errorf("the program with an image: %+v", c)
	}
	if len(got[without]) != 0 || len(got[hidden]) != 0 {
		t.Errorf("a program without an image, or on a channel turned off, answered %+v and %+v", got[without], got[hidden])
	}

	// A program's own id names its wide images, best first, and its poster
	// has an id of its own, so neither stands in for the other.
	typed := ids[f.ids["id:both"]]["With typed images"]
	got, err = NewProgramStore(f.pool, f.cipher).Candidates(ctx, []string{typed, PosterID(typed), PosterID(withImage)})
	if err != nil {
		t.Fatal(err)
	}
	named := func(id string) (out []string) {
		for _, c := range got[id] {
			out = append(out, strings.TrimPrefix(c.Address.Reveal(), "http://img.example/"))
		}
		return out
	}
	if wide, poster := named(typed), named(PosterID(typed)); !slices.Equal(wide, []string{"still.jpg", "backdrop.jpg", "icon.jpg"}) ||
		!slices.Equal(poster, []string{"poster.jpg"}) || len(got[PosterID(withImage)]) != 0 {
		t.Errorf("wide %v, poster %v, a poster no guide named %v", wide, poster, got[PosterID(withImage)])
	}

	// An image the guide moved is named twice: as it was had before, and as it
	// is fetched now, under a name two programs never share.
	programs[0].Icon, programs[2].Images.Poster = livetv.NewSecret("http://img.example/moved.jpg"), livetv.NewSecret("http://img.example/moved.jpg")
	publish(f.guide.ConfigGeneration)
	got, err = NewProgramStore(f.pool, f.cipher).Candidates(ctx, []string{withImage, PosterID(typed)})
	if err != nil {
		t.Fatal(err)
	}
	if wide, poster := named(withImage), named(PosterID(typed)); !slices.Equal(wide, []string{"still.jpg", "moved.jpg"}) ||
		!slices.Equal(poster, []string{"poster.jpg", "moved.jpg"}) {
		t.Fatalf("moved images: wide %v, poster %v", wide, poster)
	}
	a, b := got[withImage], got[PosterID(typed)]
	if time.Since(a[0].MovedAt) > time.Hour || !a[1].MovedAt.IsZero() || a[1].identity() == a[1].Address.Reveal() || a[1].identity() == b[1].identity() {
		t.Errorf("moved images are named %+v and %+v", a, b)
	}
	programs[0].Icon, programs[2].Images.Poster = livetv.NewSecret("http://img.example/still.jpg"), livetv.NewSecret("http://img.example/poster.jpg")
	publish(f.guide.ConfigGeneration)
	if got, err = NewProgramStore(f.pool, f.cipher).Candidates(ctx, []string{withImage}); err != nil || len(got[withImage]) != 1 {
		t.Errorf("an image back at its first address: %+v, %v", got[withImage], err)
	}

	// Saving ahead warms the programs of the next day on a channel a viewer
	// can see that have a wide image, soonest first, and nothing while it is
	// off.
	ahead := false
	warmer := ProgramWarmer{ProgramStore: NewProgramStore(f.pool, f.cipher), Ahead: func(context.Context) (bool, error) { return ahead, nil }}
	if stamps, err := warmer.WarmStamps(ctx); err != nil || len(stamps) != 0 {
		t.Errorf("not saving ahead: stamps %v, %v", stamps, err)
	}
	ahead = true
	guide := warmGuidePrefix + f.guide.ID
	if stamps, err := warmer.WarmStamps(ctx); err != nil || stamps[guide] == "" {
		t.Errorf("saving ahead: stamps %v, %v; want the guide's", stamps, err)
	}
	if soon, err := warmer.WarmChannels(ctx, guide); err != nil || !slices.Equal(soon, []string{withImage, typed}) {
		t.Errorf("saving ahead: %v, %v; want %v", soon, err, []string{withImage, typed})
	}

	other, err := secret.New([]byte(strings.Repeat("o", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := NewProgramStore(f.pool, other).Candidates(ctx, []string{withImage}); err != nil || len(got[withImage]) != 0 {
		t.Errorf("another key opened the address: %+v, %v", got, err)
	}

	// A new guide can keep an old program until it has a replacement.
	// Its permissions apply only once it actually supplies the artwork.
	guides := epg.NewStore(f.pool, f.cipher)
	requests := SourceRequests{Guides: func() livetv.GuideStore { return guides }}
	checkImage := func(want error) {
		t.Helper()
		images, err := NewProgramStore(f.pool, f.cipher).Candidates(ctx, []string{withImage})
		if err != nil || len(images[withImage]) != 1 {
			t.Fatalf("program artwork: %v, %v", images, err)
		}
		if _, err = requests.Request(ctx, images[withImage][0]); !errors.Is(err, want) {
			t.Errorf("artwork permission: %v, want %v", err, want)
		}
	}
	checkImage(nil)
	if _, err := f.pool.Exec(ctx, `UPDATE tv_epg_sources SET config_generation=config_generation+1, published_generation=config_generation+1 WHERE id=$1`, f.guide.ID); err != nil {
		t.Fatal(err)
	}
	checkImage(errSourceOff)
	publish(f.guide.ConfigGeneration + 1)
	checkImage(nil)
}
