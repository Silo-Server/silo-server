package handlers

import (
	"context"
	"testing"
)

// A program's own read answers the signed URL of the image its guide
// names, as the guide and On Now do.
func TestAProgramsOwnReadCarriesItsImageDB(t *testing.T) {
	f := newTVSummaryFixture(t, nil)
	ctx := context.Background()
	adult := f.profile(f.account(), "adult", false)
	var programID string
	if err := f.pool.QueryRow(ctx, `SELECT id FROM tv_epg_programs WHERE channel_id = $1 ORDER BY start_at LIMIT 1`, f.channel).Scan(&programID); err != nil {
		t.Fatal(err)
	}
	// What the publisher seals for a guide's image; the service is a fake,
	// so only its presence counts.
	f.exec(`UPDATE tv_epg_programs SET icon_ciphertext = 'sealed', has_poster = true WHERE id = $1`, programID)
	images := &fakeProgramImages{}
	f.viewer.SetProgramImages(func() TVProgramImages { return images })

	got, err := f.viewer.TVProgram(ctx, adult, programID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "/api/v2/tv/program-images/" + programID + "/signed"; got.ImageURL != want {
		t.Errorf("image URL %q; want %q", got.ImageURL, want)
	}
	if want := "/api/v2/tv/program-images/" + programID + ".poster/signed"; got.PosterURL != want {
		t.Errorf("poster URL %q; want %q", got.PosterURL, want)
	}
}
