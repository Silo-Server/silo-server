package ingest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

func TestParserReadsEntries(t *testing.T) {
	doc := strings.Join([]string{
		"\ufeff#EXTM3U x-tvg-url=\"ignored\"",
		`#EXTINF:-1 tvg-id="news.example" tvg-name="News One" tvg-chno="101" tvg-logo="http://img.example/1.png" group-title="News, World",News One HD`,
		"#EXTGRP:ignored",
		"http://media.example/live/acct/secret/1042.ts",
		`#EXTINF:-1 channel-id="c-7" tvg-chno=7,Seven`,
		"https://media.example/7",
		`#EXTINF:-1,Radio`,
		"rtmp://media.example/radio",
		`#EXTINF:-1,Segmented`,
		"http://media.example/live/9/index.m3u8",
		`#EXTINF:-1,Dash`,
		"http://media.example/live/9/manifest.mpd",
		`#EXTINF:-1,Nested list`,
		"http://media.example/more.m3u",
		`#EXTINF:-1,No address`,
		`#EXTINF:-1 tvg-logo="` + strings.Repeat("l", MaxAttributeBytes+1) + `",Long logo`,
		"http://media.example/long-logo.ts",
		"http://media.example/bare.ts",
		"",
	}, "\r\n")
	got, err := ParseDocument(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// An HLS address is a channel, read by what it answers at open; another
	// manifest, or a list of channels, is not.
	if want := map[livetv.RejectReason]int{livetv.RejectScheme: 1, livetv.RejectNotStream: 2}; !maps.Equal(got.Rejected, want) {
		t.Errorf("rejected %v, want %v", got.Rejected, want)
	}
	if len(got.Entries) != 6 {
		t.Fatalf("%d entries, want 6: %+v", len(got.Entries), got.Entries)
	}
	if e := got.Entries[2]; e.Name != "Segmented" || e.Address.Reveal() != "http://media.example/live/9/index.m3u8" {
		t.Errorf("an HLS address is kept: %+v", e)
	}
	got.Entries = append(got.Entries[:2], got.Entries[3:]...)
	first := got.Entries[0]
	if first.GuideID != "news.example" || first.Name != "News One" || first.Number != "101" || first.Group != "News, World" ||
		first.Logo.Reveal() != "http://img.example/1.png" || first.Address.Reveal() != "http://media.example/live/acct/secret/1042.ts" {
		t.Errorf("first entry %+v", first)
	}
	if e := got.Entries[1]; e.ChannelID != "c-7" || e.Name != "Seven" || e.Number != "7" {
		t.Errorf("second entry %+v: the title stands in for a missing name", e)
	}
	if e := got.Entries[2]; e.Name != "No address" || !e.Address.IsZero() {
		t.Errorf("an entry with no address line is kept for the key rule to count: %+v", e)
	}
	if e := got.Entries[3]; e.Name != "Long logo" || !e.Logo.IsZero() {
		t.Errorf("a logo cut short is an address cut short and is dropped: %+v", e)
	}
	if e := got.Entries[4]; e.Name != "" || e.Address.IsZero() {
		t.Errorf("a bare address is an entry with no name: %+v", e)
	}
}

func TestParserRefusesWhatIsNotAPlaylist(t *testing.T) {
	for name, doc := range map[string]string{
		"html":           "<!doctype html><html><body>sign in</body></html>",
		"json":           `{"user_info":{}}`,
		"media playlist": "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg1.ts\n",
		"empty":          "",
	} {
		if _, err := ParseDocument(strings.NewReader(doc)); !errors.Is(err, livetv.ErrUnsupportedSource) {
			t.Errorf("%s: %v, want unsupported", name, err)
		}
	}
}

// A hostile document is bounded by size, by line, and by entry count, and
// nothing it holds makes the parser keep more.
func TestParserBounds(t *testing.T) {
	t.Run("line", func(t *testing.T) {
		const prefix = "#EXTM3U\n#EXTINF:-1,One\nhttps://h.example/1.ts\n"
		line := "#" + strings.Repeat("x", livetv.MaxPlaylistLineBytes-1)
		if _, err := ParseDocument(strings.NewReader(prefix + line + "\r\n")); err != nil {
			t.Fatalf("line at the limit: %v", err)
		}
		for _, doc := range []string{line + "x", prefix + line + "x\n"} {
			if got, err := ParseDocument(strings.NewReader(doc)); !errors.Is(err, ErrTooLarge) || len(got.Entries) != 0 {
				t.Errorf("oversized line admitted %d entries, err %v", len(got.Entries), err)
			}
		}
	})
	t.Run("size", func(t *testing.T) {
		var b bytes.Buffer
		b.WriteString("#EXTM3U\n")
		line := "#EXTINF:-1," + strings.Repeat("n", 1000) + "\n"
		for b.Len() <= livetv.MaxPlaylistBytes/2 {
			b.WriteString(line)
		}
		// A stored file leaves out its own bytes, not those before it.
		file := "#EXTINF:-1,F\nhttp://h.example/movie/u/p/1.mkv\n"
		b.WriteString(file)
		for b.Len()-len(file) <= livetv.MaxPlaylistBytes {
			b.WriteString(line)
		}
		if _, err := ParseDocument(&b); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a document over the size bound: %v, want too large", err)
		}
	})
	t.Run("size with files", func(t *testing.T) {
		// Stored files are bounded too, by the size of the whole document.
		file := "#EXTINF:-1," + strings.Repeat("n", 16_000) + "\nhttp://h.example/movie/u/p/1.mkv\n"
		block := strings.Repeat(file, 64)
		readers := []io.Reader{strings.NewReader("#EXTM3U\n")}
		for n := 0; n <= livetv.MaxPlaylistDocumentBytes; n += len(block) {
			readers = append(readers, strings.NewReader(block))
		}
		if _, err := ParseDocument(io.MultiReader(readers...)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a document of files over its bound: %v, want too large", err)
		}
	})
	t.Run("entries", func(t *testing.T) {
		// A document of exactly the bound is read whole; one more entry
		// refuses it, rather than cutting it.
		var b bytes.Buffer
		b.WriteString("#EXTM3U\n")
		for i := range livetv.MaxPlaylistEntries {
			fmt.Fprintf(&b, "#EXTINF:-1,C%d\nhttp://h.example/%d.ts\n", i, i)
		}
		whole := b.String()
		doc, err := ParseDocument(strings.NewReader(whole))
		if err != nil || len(doc.Entries) != livetv.MaxPlaylistEntries {
			t.Errorf("%d entries, %v: want every entry of a document at the bound", len(doc.Entries), err)
		}
		for name, extra := range map[string]string{"with an address": "#EXTINF:-1,X\nhttp://h.example/x.ts\n", "without one": "#EXTINF:-1,X\n",
			"with an address it refuses": "#EXTINF:-1,X\nrtmp://h.example/x\n"} {
			if _, err := ParseDocument(strings.NewReader(whole + extra)); !errors.Is(err, ErrTooLarge) {
				t.Errorf("one entry %s past the bound: %v, want too large", name, err)
			}
		}
	})
	t.Run("films and episodes", func(t *testing.T) {
		// A provider's one document can list its whole catalog of files after
		// its channels: past both bounds, and none of it a channel.
		const files = livetv.MaxPlaylistEntries + 1
		var b bytes.Buffer
		b.WriteString("#EXTM3U\n#EXTINF:-1,First\nhttp://h.example/1.ts\n")
		name := strings.Repeat("n", 400)
		for i := range files {
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-name=\"%s\",F%d\nhttp://h.example/movie/u/p/%d.mkv\n", name, i, i)
		}
		b.WriteString("#EXTINF:-1,Last\nhttp://h.example/2.ts\n")
		if b.Len() <= livetv.MaxPlaylistBytes {
			t.Fatalf("the document is %d bytes: it must pass the bound", b.Len())
		}
		doc, err := ParseDocument(&b)
		if err != nil || len(doc.Entries) != 2 || doc.Entries[1].Name != "Last" {
			t.Fatalf("%d entries, %v: want the two channels", len(doc.Entries), err)
		}
		if got := doc.Rejected[livetv.RejectStoredFile]; got != files {
			t.Errorf("%d files counted as left out, want %d", got, files)
		}
	})
	t.Run("attributes", func(t *testing.T) {
		var b strings.Builder
		for i := range MaxAttributes + 5 {
			fmt.Fprintf(&b, ` a%d="b"`, i)
		}
		attrs := b.String()
		name := strings.Repeat("é", MaxAttributeBytes)
		doc := "#EXTM3U\n#EXTINF:-1" + attrs + ` tvg-name="` + name + `",T` + "\nhttp://h.example/1.ts\n"
		got, err := ParseDocument(strings.NewReader(doc))
		if err != nil || len(got.Entries) != 1 {
			t.Fatalf("%v %+v", err, got)
		}
		// The name attribute is past the attribute bound, so the title
		// stands in.
		if got.Entries[0].Name != "T" {
			t.Errorf("name %q: attributes past the bound are not read", got.Entries[0].Name)
		}
		got, _ = ParseDocument(strings.NewReader("#EXTM3U\n#EXTINF:-1 tvg-name=\"" + name + "\",T\nhttp://h.example/1.ts\n"))
		if n := len(got.Entries[0].Name); n > MaxAttributeBytes || !strings.HasPrefix(name, got.Entries[0].Name) {
			t.Errorf("a long value is cut on a rune boundary to the bound: %d bytes", n)
		}
	})
}

// The adapter keeps every channel of a document, however many, each keyed
// as it is keyed alone; a stream listed twice is kept once.
func TestPlaylistLineupKeepsEveryChannel(t *testing.T) {
	const channels = 5000
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	for i := range channels {
		fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"g%d\",Channel %d\nhttp://h.example/u/p/%d.ts\n", i, i, i)
	}
	b.WriteString("#EXTINF:-1,Again\nhttp://h.example/u/p/3.ts\n")
	dir := t.TempDir()
	writeFile(t, dir, "list.txt", b.String())
	a := NewPlaylist(dir)
	lineup, err := a.Lineup(t.Context(), livetv.SourceRef{ID: "s"}, livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "list.txt"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(lineup.Channels) != channels || lineup.Rejected[livetv.RejectDuplicate] != 1 {
		t.Errorf("%d channels, rejected %v", len(lineup.Channels), lineup.Rejected)
	}
	whole, _ := livetv.ChannelKeys(mustEntries(t, b.String()))
	for i, c := range lineup.Channels {
		if c.Key != whole[i].Key {
			t.Fatalf("channel %d keyed %q, %q keyed alone", i, c.Key, whole[i].Key)
		}
	}
}

// A repeated stream selector with conflicting stations has no safe winner.
func TestPlaylistRefusesConflictingStreamIDs(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "conflict.m3u", "#EXTM3U\n"+
		"#EXTINF:-1 tvg-id=one,One\nhttps://h.example/one/play?channel=4\n"+
		"#EXTINF:-1 tvg-id=two,Two\nhttps://h.example/two/play?channel=4\n")
	cfg := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "conflict.m3u"}}}
	if got, err := NewPlaylist(dir).Lineup(t.Context(), livetv.SourceRef{}, cfg); !errors.Is(err, livetv.ErrUnsupportedSource) || len(got.Channels) != 0 {
		t.Fatalf("conflicting stations accepted %d channels, err %v", len(got.Channels), err)
	}
}

func mustEntries(t *testing.T, doc string) []livetv.PlaylistEntry {
	t.Helper()
	parsed, err := ParseDocument(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Entries
}

// An address with a user name and password in its authority can never be
// fetched (the guard refuses it), so it is not imported; a logo that is not
// a web address is dropped; a session tag after the first channel is passed
// over, not a reason to refuse the document.
func TestParserRefusesWhatCanNeverPlay(t *testing.T) {
	doc := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-logo=\"file:///etc/passwd\",Local logo\nhttp://h.example/1.ts\n" +
		"#EXT-X-SESSION-DATA:DATA-ID=\"x\"\n" +
		"#EXTINF:-1,Credentials\nhttp://user:pass@h.example/2.ts\n" +
		"#EXTINF:-1,Fine\nhttp://h.example/3.ts\n"
	got, err := ParseDocument(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("a session tag after the first channel: %v", err)
	}
	if len(got.Entries) != 2 || got.Rejected[livetv.RejectScheme] != 1 {
		t.Errorf("%d entries, rejected %v; want the credentials entry rejected", len(got.Entries), got.Rejected)
	}
	if !got.Entries[0].Logo.IsZero() {
		t.Errorf("a file logo was kept")
	}
	if _, err := ParseDocument(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg.ts\n")); !errors.Is(err, livetv.ErrUnsupportedSource) {
		t.Errorf("a media playlist: %v", err)
	}
}

// A stored video file is told from a channel by its address. An address that
// only looks like one, such as a movie channel's or a device's own .mpg
// stream, stays a channel.
func TestParserLeavesOutStoredFiles(t *testing.T) {
	for address, channel := range map[string]bool{
		"http://h.example/movie/u/p/1.mkv":      false,
		"http://h.example/series/u/p/2.MP4?a=b": false,
		"http://h.example/files/3.avi":          false,
		"http://h.example/series/u/p/4.mpg":     false,
		"http://h.example/device/5.mpg":         true,
		"http://h.example/movie/6.m3u8":         true,
		"http://h.example/movie/u/p/7.ts":       true,
		"http://h.example/u/p/8":                true,
		"http://h.example/live?file=9.mkv":      true,
	} {
		doc, err := ParseDocument(strings.NewReader("#EXTM3U\n#EXTINF:-1,N\n" + address + "\n"))
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		if got := len(doc.Entries) == 1; got != channel || doc.Rejected[livetv.RejectStoredFile] == 1 == channel {
			t.Errorf("%s: channel %v, rejected %v; want channel %v", address, got, doc.Rejected, channel)
		}
	}
}

// A tab ends an unquoted attribute value, and a long channel id is kept
// whole so the key rule tells two apart.
func TestParserAttributeEdges(t *testing.T) {
	got, err := ParseDocument(strings.NewReader("#EXTM3U\n#EXTINF:-1 tvg-chno=7\ttvg-id=guide,Seven\nhttp://h.example/7.ts\n"))
	if err != nil || len(got.Entries) != 1 || got.Entries[0].Number != "7" || got.Entries[0].GuideID != "guide" {
		t.Errorf("a tab between attributes: %+v %v", got.Entries, err)
	}
	long := strings.Repeat("c", MaxAttributeBytes+10)
	doc := "#EXTM3U\n#EXTINF:-1 channel-id=\"" + long + "a\",A\nhttp://h.example/a.ts\n#EXTINF:-1 channel-id=\"" + long + "b\",B\nhttp://h.example/b.ts\n"
	if channels, _ := livetv.ChannelKeys(mustEntries(t, doc)); len(channels) != 2 {
		t.Errorf("two channel ids that differ past %d bytes: %d channels", MaxAttributeBytes, len(channels))
	}
}

// A list of channels may carry tags of its own before its first entry, such
// as session data: it is read. A document whose first tags are a media or a
// master playlist's is a stream's segments, not channels, and is refused.
func TestParserPassesListTagsBeforeTheFirstEntry(t *testing.T) {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-SESSION-DATA:DATA-ID=\"com.example.list\",VALUE=\"x\"\n#EXT-X-VERSION:3\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	for n := range 900 {
		fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"c%d\",Channel %d\nhttp://media.example/live/%d.ts\n", n, n, n)
	}
	doc, err := ParseDocument(strings.NewReader(b.String()))
	if err != nil || len(doc.Entries) != 900 {
		t.Fatalf("%d entries, %v", len(doc.Entries), err)
	}
	// A media playlist whose target duration comes after its first segment
	// is one all the same.
	late := "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:6.0,\nhttps://cdn.example/seg1.ts\n#EXTINF:6.0,\nhttps://cdn.example/seg2.ts\n" +
		"#EXT-X-TARGETDURATION:6\n#EXT-X-ENDLIST\n"
	if doc, err := ParseDocument(strings.NewReader(late)); !errors.Is(err, livetv.ErrUnsupportedSource) {
		t.Errorf("a media playlist with its target duration late: %d entries, %v", len(doc.Entries), err)
	}
	for _, tag := range []string{"#EXT-X-TARGETDURATION:6", "#EXT-X-MEDIA-SEQUENCE:4", "#EXT-X-STREAM-INF:BANDWIDTH=1", "#EXT-X-KEY:METHOD=AES-128",
		"#EXT-X-MAP:URI=\"i.mp4\"", "#EXT-X-PLAYLIST-TYPE:EVENT", "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\""} {
		doc := "#EXTM3U\n#EXT-X-VERSION:3\n" + tag + "\n#EXTINF:6,\nseg1.ts\n"
		if _, err := ParseDocument(strings.NewReader(doc)); !errors.Is(err, livetv.ErrUnsupportedSource) {
			t.Errorf("a document opening with %s: %v", tag, err)
		}
	}
}

// A group line (#EXTGRP:) is an entry's group when its information line
// names none, and a small logo (tvg-logo-small) its logo when it names no
// other: two ways playlists that leave group-title and tvg-logo out still
// say them. Each is bounded and checked as the others are.
func TestParserReadsAGroupLineAndASmallLogo(t *testing.T) {
	doc := strings.Join([]string{
		"#EXTM3U",
		"#EXTGRP:Before any entry",
		`#EXTINF:-1 tvg-logo-small="http://img.example/s1.png",Grouped`,
		"#EXTGRP: Sports ",
		"http://media.example/1.ts",
		`#EXTINF:-1 group-title="News" tvg-logo="http://img.example/2.png" tvg-logo-small="http://img.example/s2.png",Named`,
		"#EXTGRP:Other",
		"http://media.example/2.ts",
		`#EXTINF:-1 tvg-logo-small="file:///logo.png",Local logo`,
		"#EXTGRP:" + strings.Repeat("g", MaxAttributeBytes+10),
		"http://media.example/3.ts",
		`#EXTINF:-1 tvg-logo-small="http://img.example/` + strings.Repeat("l", MaxAttributeBytes) + `",Long small logo`,
		"http://media.example/4.ts",
	}, "\n")
	got, err := ParseDocument(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	type entry struct{ group, logo string }
	var entries []entry
	for _, e := range got.Entries {
		entries = append(entries, entry{e.Group, e.Logo.Reveal()})
	}
	want := []entry{
		{"Sports", "http://img.example/s1.png"},
		{"News", "http://img.example/2.png"},
		{strings.Repeat("g", MaxAttributeBytes), ""},
		{"", ""},
	}
	if fmt.Sprint(entries) != fmt.Sprint(want) {
		t.Errorf("entries %v\nwant %v", entries, want)
	}
}

// Text a list writes in another encoding, or damages, is made text the
// database takes; an address keeps its bytes, which are what its host knows.
func TestParserMakesTextValid(t *testing.T) {
	const logo = "http://img.example/espa\xf1a.png"
	doc := "#EXTM3U\n" +
		"#EXTINF:-1 channel-id=\"c\xf1\" tvg-id=\"es\x00.example\" tvg-chno=\"7\x01\" group-title=\"Espa\xf1a\" tvg-logo=\"" + logo + "\",Canal Espa\xf1a\n" +
		"http://media.example/espa\xf1a.ts\n" +
		"#EXTINF:-1,Caf\u00e9 \x80\x81 uno\x00\n#EXTGRP:\xc9t\xe9\nhttp://media.example/2.ts\n"
	got, err := ParseDocument(strings.NewReader(doc))
	if err != nil || len(got.Entries) != 2 {
		t.Fatalf("%d entries, %v", len(got.Entries), err)
	}
	first, second := got.Entries[0], got.Entries[1]
	if first.ChannelID != "c\u00f1" || first.GuideID != "es.example" || first.Number != "7" || first.Group != "Espa\u00f1a" || first.Name != "Canal Espa\u00f1a" {
		t.Errorf("first entry %+v", first)
	}
	if first.Logo.Reveal() != logo || first.Address.Reveal() != "http://media.example/espa\xf1a.ts" {
		t.Errorf("addresses %q and %q were rewritten", first.Logo.Reveal(), first.Address.Reveal())
	}
	if second.Name != "Caf\u00e9 \u20ac uno" || second.Group != "\u00c9t\u00e9" {
		t.Errorf("second entry %+v", second)
	}
}

// A small logo stands in for a logo that is blank or not a web address.
func TestParserFallsBackToASmallLogo(t *testing.T) {
	doc := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-logo=" " tvg-logo-small="http://img.example/s1.png",Blank logo`,
		"http://media.example/1.ts",
		`#EXTINF:-1 tvg-logo="file:///missing.png" tvg-logo-small="http://img.example/s2.png",Local logo`,
		"http://media.example/2.ts",
	}, "\n")
	got, err := ParseDocument(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range got.Entries {
		if want := fmt.Sprintf("http://img.example/s%d.png", i+1); e.Logo.Reveal() != want {
			t.Errorf("entry %d logo %q; want %q", i, e.Logo.Reveal(), want)
		}
	}
}

// Matching stream paths on different hosts import as separate channels while
// unsupported streams, credentialed addresses, and genuine duplicates stay
// rejected with their existing counts.
func TestPlaylistAcceptsMatchingPathsAcrossHosts(t *testing.T) {
	dir := t.TempDir()
	doc := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="one.example",Station One`,
		"http://one.invalid:8080/hls/livestream/index.m3u8",
		`#EXTINF:-1 tvg-id="two.example",Station Two`,
		"http://two.invalid:8080/hls/livestream/index.m3u8",
		`#EXTINF:-1 tvg-id="one.example",Station One Duplicate`,
		"http://one.invalid:8080/hls/livestream/index.m3u8",
		`#EXTINF:-1 tvg-id="three.example",Station Three`,
		"http://three.invalid/hls/other/index.m3u8",
		`#EXTINF:-1 tvg-id="dash.example",Dash Stream`,
		"http://dash.invalid/hls/livestream/manifest.mpd",
		`#EXTINF:-1 tvg-id="rtmp.example",RTMP Stream`,
		"rtmp://rtmp.invalid/hls/livestream/index.m3u8",
		`#EXTINF:-1 tvg-id="creds.example",Credentialed Stream`,
		"http://user:pass@creds.invalid/hls/livestream/index.m3u8",
	}, "\n") + "\n"
	writeFile(t, dir, "hosts.m3u", doc)
	cfg := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "hosts.m3u"}}}
	adapter := NewPlaylist(dir)

	lineup, err := adapter.Lineup(t.Context(), livetv.SourceRef{}, cfg)
	if err != nil {
		t.Fatalf("lineup failed: %v", err)
	}
	wantRejected := map[livetv.RejectReason]int{
		livetv.RejectDuplicate: 1,
		livetv.RejectNotStream: 1,
		livetv.RejectScheme:    2,
	}
	if len(lineup.Channels) != 3 || !maps.Equal(lineup.Rejected, wantRejected) {
		t.Fatalf("got %d channels, rejected %v; want 3 channels and %v", len(lineup.Channels), lineup.Rejected, wantRejected)
	}
	if lineup.Channels[0].Key == lineup.Channels[1].Key {
		t.Fatalf("different-host channels got identical key %q", lineup.Channels[0].Key)
	}

	result, err := adapter.Test(t.Context(), livetv.SourceRef{}, cfg)
	if err != nil || !result.OK || result.Failure != "" || result.Channels != 3 || !maps.Equal(result.Rejected, wantRejected) {
		t.Fatalf("test result %+v, err %v; want OK with 3 channels and rejected %v", result, err, wantRejected)
	}
}
