package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSidecarBelongsToMostSpecificVideo(t *testing.T) {
	videos := []string{"Film.2010", "Film.2010.CD1", "Film.2010.cd1", "Film.2010.CD2", "Straßen"}
	for base, owner := range map[string]string{
		"Film.2010.CD2.en": "Film.2010.CD2",
		"Film.2010.cd2.en": "Film.2010.CD2",
		"Film.2010.cd1.en": "Film.2010.cd1", // only an exact match breaks a tie
		"STRAẞEN.en":       "Straßen",       // ß and ẞ differ in length
	} {
		for _, video := range videos {
			suffix, ok := sidecarSuffix(video, base, videos)
			if ok != (video == owner) || ok && suffix != ".en" {
				t.Errorf("sidecarSuffix(%q, %q) = %q, %t", video, base, suffix, ok)
			}
		}
	}
}

func TestVideoSubtitleFolderKeepsTagsOfAMoreSpecificName(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Film.mkv", "Film.CD2.mkv", "Subs/Film/Film.CD2.de.forced.srt"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := newExternalSubtitleDirCache("movies").Detect(filepath.Join(dir, "Film.mkv"))
	if err != nil || len(got) != 1 || got[0].Language != "de" || !got[0].Forced {
		t.Fatalf("Detect = %+v, %v; want one forced German sidecar", got, err)
	}
}

// The walk notes which folders hold no subtitles, so an unchanged video there is
// not looked up again. A folder whose only subtitles are in a Subs/ folder is not
// one of them, and any other video gets another look: the walk may have listed
// its folder while a download replaced the file.
func TestDetectAfterAWalkThatEvictedTheListing(t *testing.T) {
	root := t.TempDir()
	plain, inFolder := filepath.Join(root, "Plain", "Plain.mkv"), filepath.Join(root, "Film", "Film.mkv")
	writeTestFile(t, plain, "")
	writeTestFile(t, filepath.Join(root, "Plain", "poster.jpg"), "") // two entries don't fit the cache
	writeTestFile(t, inFolder, "")
	writeTestFile(t, filepath.Join(root, "Film", "Subs", "English.srt"), "")
	listings := newBoundedWalkListings(1, walkListingsMaxBytes)
	ctx := context.WithValue(t.Context(), walkListingsKey{}, listings)
	if _, failures, err := collectLogicalFilePaths(ctx, []string{root}, "movies", []string{root}); err != nil || len(failures) != 0 {
		t.Fatalf("walk: %v, failures: %v", err, failures)
	}
	writeTestFile(t, filepath.Join(root, "Plain", "Plain.en.srt"), "")
	cache := newExternalSubtitleDirCache("movies")
	cache.walk = listings
	for _, tc := range []struct {
		name   string
		detect func(string) ([]ExternalSubtitleInfo, error)
		video  string
		want   int
	}{
		{"unchanged video in a folder without subtitles", cache.DetectUnchanged, plain, 0},
		{"unchanged video with a subtitle folder", cache.DetectUnchanged, inFolder, 1},
		{"any other video", cache.Detect, plain, 1},
	} {
		if got, err := tc.detect(tc.video); err != nil || len(got) != tc.want {
			t.Errorf("%s: %v, %v; want %d", tc.name, got, err, tc.want)
		}
	}
}

func TestExternalSubtitleDirCacheKeepsSidecarsWhenASubtitleFolderFails(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Movie.mkv", "Movie.en.srt", "Subs/English.srt"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(dir, "Subs"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "Subs"), 0700) })
	if _, err := os.ReadDir(filepath.Join(dir, "Subs")); err == nil {
		t.Skip("an unreadable directory is still readable here (running as root)")
	}
	got, err := newExternalSubtitleDirCache("movies").Detect(filepath.Join(dir, "Movie.mkv"))
	if err == nil || len(got) != 1 || got[0].Title != "Movie.en.srt" {
		t.Fatalf("Detect = %#v, %v; want the sidecar beside the video and an error", got, err)
	}
}
