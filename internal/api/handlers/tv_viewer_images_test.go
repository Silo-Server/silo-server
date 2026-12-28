package handlers

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

type fakeProgramImages struct{ asked []string }

func (f *fakeProgramImages) URLs(_ context.Context, ids []string) map[string]string {
	f.asked = append(f.asked, ids...)
	out := map[string]string{}
	for _, id := range ids {
		out[id] = "/api/v2/tv/program-images/" + id + "/signed"
	}
	return out
}

// A viewer read signs the image of each program that names one, on a copy:
// the program the projection caches for every profile keeps no URL. One
// without an image, and every program while the build has no image
// service, is answered without one.
func TestViewerReadsSignProgramImagesOnACopy(t *testing.T) {
	cached := &tv.Program{ID: "p1", HasImage: true}
	plain := &tv.Program{ID: "p2"}
	images := &fakeProgramImages{}
	h := &TVViewerHandler{}
	h.SetProgramImages(func() TVProgramImages { return images })

	first, second := cached, plain
	h.signProgramImages(context.Background(), &first, &second)
	if first.ImageURL != "/api/v2/tv/program-images/p1/signed" || second.ImageURL != "" || !slices.Equal(images.asked, []string{"p1"}) {
		t.Errorf("signed %q and %q, asked %v; want only p1's image", first.ImageURL, second.ImageURL, images.asked)
	}
	if cached.ImageURL != "" || first == cached {
		t.Error("the cached program was signed in place")
	}

	off := &TVViewerHandler{}
	off.SetProgramImages(func() TVProgramImages { return nil })
	third := cached
	off.signProgramImages(context.Background(), &third)
	if third.ImageURL != "" {
		t.Errorf("without an image service the program got %q", third.ImageURL)
	}
}
