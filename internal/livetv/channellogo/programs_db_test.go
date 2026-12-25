package channellogo

import (
	"context"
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
	}
	if _, err := publisher.Publish(ctx, f.guide.ID, f.guide.ConfigGeneration, func(yield func(livetv.GuideProgram) bool) {
		for _, p := range programs {
			if !yield(p) {
				return
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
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

	other, err := secret.New([]byte(strings.Repeat("o", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := NewProgramStore(f.pool, other).Candidates(ctx, []string{withImage}); err != nil || len(got[withImage]) != 0 {
		t.Errorf("another key opened the address: %+v, %v", got, err)
	}
}
