package livetv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSecretIsNeverPrinted pins that no way of printing a Secret gives its
// text: every fmt verb, slog in both handlers, JSON and text encoding, alone
// and inside a struct, a map and an error.
func TestSecretIsNeverPrinted(t *testing.T) {
	const text = "http://stream.example.test/user-1/pass-2/41.ts"
	secret := NewSecret(text)
	config := SourceConfig{Playlist: &PlaylistConfig{Location: Location{URL: secret}, Headers: map[string]Secret{"Authorization": NewSecret("Bearer abc123")}}}
	edit := SourceEdit{Config: &config}
	var printed []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T-%v"} {
		printed = append(printed, fmt.Sprintf(verb, secret), fmt.Sprintf(strings.TrimPrefix(verb, "%T-"), config),
			fmt.Sprintf(strings.TrimPrefix(verb, "%T-"), LineupChannel{Locator: secret, Logo: secret}),
			fmt.Sprintf(strings.TrimPrefix(verb, "%T-"), edit), fmt.Sprintf(strings.TrimPrefix(verb, "%T-"), &edit))
	}
	printed = append(printed, fmt.Errorf("open %s: %w", secret, ErrUpstreamDenied).Error(), fmt.Sprint("at ", secret), fmt.Sprintln(&secret))
	for _, handler := range []func(*bytes.Buffer) slog.Handler{
		func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
		func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
	} {
		var out bytes.Buffer
		slog.New(handler(&out)).Info("refresh", "address", secret, "config", config, "session", Session{MasterPath: MasterPath("grant-abc123")})
		printed = append(printed, out.String())
	}
	for _, value := range []any{secret, config, map[string]Secret{"a": secret}, Session{MasterPath: secret}, DiscoveredTuner{BaseURL: secret}} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("encode %T: %v", value, err)
		}
		printed = append(printed, string(encoded))
	}
	for _, out := range printed {
		for _, leak := range []string{"stream.example", "user-1", "pass-2", "abc123", "687474703a2f2f"} {
			if strings.Contains(out, leak) {
				t.Errorf("printed %q, which holds %q", out, leak)
			}
		}
	}
	if !strings.Contains(printed[0], Redacted) || secret.Reveal() != text || NewSecret("").String() != "" || !NewSecret("").IsZero() || !secret.Equal(NewSecret(text)) {
		t.Errorf("a secret prints %q and reveals %q; an empty one prints %q", printed[0], secret.Reveal(), NewSecret("").String())
	}
}

func TestScrubDeliveryPath(t *testing.T) {
	for path, want := range map[string]string{
		"/api/v2/tv/live/s/grant-abc/master.m3u8":       "/api/v2/tv/live/s/[redacted]/master.m3u8",
		"/api/v2/tv/live/s/grant-abc/e/3/seg_000001.ts": "/api/v2/tv/live/s/[redacted]/e/3/seg_000001.ts",
		"/api/v2/tv/live/s/grant-abc":                   "/api/v2/tv/live/s/[redacted]",
		"/api/v2/tv/live/s/":                            "/api/v2/tv/live/s/",
		"/api/v2/tv/channels":                           "/api/v2/tv/channels",
		"/api/v2//tv/channels":                          "/api/v2//tv/channels",
		"/api/v2/tv/live/status":                        "/api/v2/tv/live/status",
		"/api/v2/tv/live/s":                             "/api/v2/tv/live/s",
	} {
		if got := ScrubDeliveryPath(path); got != want {
			t.Errorf("ScrubDeliveryPath(%q) = %q, want %q", path, got, want)
		}
	}
	// Any other spelling that reaches the prefix by some reading is cut after
	// the prefix whole: with dot segments about, no reading says for certain
	// which segment is the grant.
	const grant = "gr4nt-abc"
	for _, path := range []string{
		"//api/v2/tv/live/s/" + grant + "/master.m3u8",
		"/api/v2/tv/./live/x/../s/" + grant + "/e/1/a.ts",
		"/api/v2/tv/live/s/x/" + grant + "/master.m3u8", // shifted along by a segment in front
		"/api/v2/tv/live/s/x/y/" + grant + "/e/1/index.m3u8",
		"/api/v2/tv/live/s/x/e/1/" + grant, // sent where a segment's name goes
		"/api/v2/tv/live/s/x/e/1/" + grant + ".ts",
		"/api/v2/tv/live/s/x/e/" + grant + "/index.m3u8",
		"/api/v2/tv/live/s/x/" + grant,
		"/api/v2/tv/live/s/" + grant + "/",
		"/api/v2/tv/live/s/../" + grant + "/master.m3u8", // climbs out of the prefix
		"/api/v2/tv/live/s/" + grant + "/../../x",
		"/api/v2/tv/live/s/" + grant + "/..",
		"/api/v2/tv/live/s/" + grant + "/.",
		"/api/v2/tv/live/s//" + grant + "/master.m3u8",
		"/api/v2/tv/live/s/%2e%2e/" + grant + "/master.m3u8",
		"/api/v2/tv/live/s/" + grant + "/%2E%2E/%2e%2e/x",
		"/api/v2/tv/live/s/" + grant + "%2f..%2f..%2fx",
		"/api/v2/tv/live/s/" + grant + "/%252e%252e/x", // encoded twice
		"/api/v2/tv/live%2fs%2f" + grant + "/master.m3u8",
		"/api/v2/tv/live/s\\" + grant + "\\master.m3u8",
		"/api/v2/tv/live/s/" + grant + "/%zz/..", // not valid encoding
		"/API/V2/TV/LIVE/S/" + grant + "/master.m3u8",
		"/proxied/api/v2/tv/live/s/" + grant + "/master.m3u8",
		"/api/v2/x/../tv/live/s/" + grant,
	} {
		if got := ScrubDeliveryPath(path); got != DeliveryPrefix+Redacted || strings.Contains(got, grant) {
			t.Errorf("ScrubDeliveryPath(%q) = %q, want everything after the prefix redacted", strings.ReplaceAll(path, grant, "<grant>"), got)
		}
	}
	if got := ScrubDeliveryPath(MasterPath("g").Reveal()); got != "/api/v2/tv/live/s/[redacted]/master.m3u8" || MediaPath(7) != "e/7/index.m3u8" {
		t.Errorf("a master path scrubs to %q; the media path is %q", got, MediaPath(7))
	}
}

// syntheticPlaylist is a document shaped like real ones: no entry has a
// channel id, every address ends in the provider's stream id after two
// path segments that carry the account, numbers are unique, most entries
// have a guide id of their own, some share one and some have none.
func syntheticPlaylist(n int, account string) []PlaylistEntry {
	entries := make([]PlaylistEntry, n)
	for i := range entries {
		guide := fmt.Sprintf("channel%d.example", i)
		switch {
		case i%40 == 0:
			guide = ""
		case i%25 < 2:
			guide = fmt.Sprintf("shared%d.example", i/25)
		}
		entries[i] = PlaylistEntry{GuideID: guide, Number: strconv.Itoa(100 + i), Name: fmt.Sprintf("Channel %d", i), Group: "Group",
			Address: NewSecret(fmt.Sprintf("http://stream.example.test/%s/%d.ts", account, 5000+i))}
	}
	return entries
}

func keysByName(t *testing.T, entries []PlaylistEntry) map[string]string {
	t.Helper()
	channels, _ := ChannelKeys(entries)
	out := map[string]string{}
	for _, c := range channels {
		if _, twice := out[c.Name]; twice {
			t.Fatalf("%s is listed twice", c.Name)
		}
		out[c.Name] = c.Key
	}
	return out
}

// TestChannelKeysAreStable pins the property the identity rule exists for:
// a channel that stays in the document keeps its key whatever else changes.
// Entries are added (variants that share a guide id and a number included),
// removed, reordered, and every address has the account in its path
// rewritten; no surviving channel's key moves.
func TestChannelKeysAreStable(t *testing.T) {
	base := syntheticPlaylist(600, "user-a/pass-a")
	want := keysByName(t, base)
	if len(want) != 600 {
		t.Fatalf("%d of 600 entries are channels", len(want))
	}
	same := func(name string, entries []PlaylistEntry, removed map[string]bool) {
		t.Helper()
		got := keysByName(t, entries)
		moved := 0
		for channel, key := range want {
			if !removed[channel] && got[channel] != key {
				moved++
			}
		}
		if moved != 0 {
			t.Errorf("%s: %d surviving channels changed key", name, moved)
		}
	}

	added := slices.Clone(base)
	for i := range 40 {
		// A variant of an existing channel: its guide id and its number.
		variant := base[i*7]
		variant.Name += " HD"
		variant.Address = NewSecret(fmt.Sprintf("http://stream.example.test/user-a/pass-a/%d.ts", 9000+i))
		added = append(added[:i*3], append([]PlaylistEntry{variant}, added[i*3:]...)...)
	}
	same("adding variants", added, nil)

	removed := map[string]bool{}
	var fewer []PlaylistEntry
	for i, entry := range base {
		if i%9 == 4 || i%25 == 0 {
			removed[entry.Name] = true
			continue
		}
		fewer = append(fewer, entry)
	}
	same("removing entries", fewer, removed)

	reordered := slices.Clone(base)
	slices.Reverse(reordered)
	same("reordering", reordered, nil)

	same("a new account in every address", syntheticPlaylist(600, "user-b/pass-b"), nil)

	// Junk between the entries changes nothing either.
	junk := slices.Clone(base)
	junk = append(junk[:10], append([]PlaylistEntry{{Name: "No address", GuideID: base[3].GuideID, Number: base[3].Number},
		{Address: base[5].Address, GuideID: base[5].GuideID}}, junk[10:]...)...)
	same("entries that are dropped", junk, nil)
	if _, rejected := ChannelKeys(junk); rejected[RejectNoAddress] != 1 || rejected[RejectNoName] != 1 {
		t.Errorf("rejected %v, want one without an address and one without a name", rejected)
	}
	for _, key := range want {
		if strings.Contains(key, "user-a") || strings.Contains(key, "pass-a") {
			t.Fatalf("a key holds part of the account: %s", key)
		}
	}
}

// TestChannelKeys pins the order a key is made in, what happens to a stream
// listed twice, and the bounds on what is imported.
func TestChannelKeys(t *testing.T) {
	at := func(tail string) Secret { return NewSecret("http://stream.example.test/u/p/" + tail) }
	entries := []PlaylistEntry{
		{ChannelID: "six", GuideID: "one.example", Number: "1", Name: "By channel id", Address: at("16.ts")},
		{GuideID: "one.example", Number: "1", Name: "By stream id", Address: at("11.ts")},
		{GuideID: "two.example", Number: "2", Name: "By number", Address: at("")},
		{GuideID: "three.example", Name: "By guide id", Address: NewSecret("http://stream.example.test")},
		{Name: "Nothing to key by", Address: NewSecret("http://stream.example.test/")},
		{GuideID: "one.example", Number: "9", Name: "Listed again in another group", Address: at("11.ts")},
		{Name: strings.Repeat("n", 300), Number: strings.Repeat("9", 40), Group: strings.Repeat("g", 300), GuideID: strings.Repeat("x", 600), Address: at("77.ts")},
	}
	channels, rejected := ChannelKeys(entries)
	got := map[string]string{}
	for _, c := range channels {
		got[c.Name] = string(c.KeyMethod) + " " + c.Key
	}
	for name, want := range map[string]string{
		"By channel id": "channel_id id:six", "By number": "number num:2", "By guide id": "guide_id guide:three.example",
	} {
		if got[name] != want {
			t.Errorf("%s is keyed %q, want %q", name, got[name], want)
		}
	}
	if !strings.HasPrefix(got["By stream id"], "locator loc:") || len(channels) != 5 || rejected[RejectDuplicate] != 2 {
		t.Fatalf("keys %v, rejected %v; want five channels, the stream listed twice kept once and the keyless entry dropped", got, rejected)
	}
	long := channels[len(channels)-1]
	if len(long.Name) != MaxImportedNameRunes || len(long.Number) != MaxImportedNumberRunes || len(long.Group) != MaxImportedGroupRunes ||
		!strings.HasPrefix(long.GuideID, "sha256:") || len(long.GuideID) > MaxKeyBytes {
		t.Errorf("an entry with oversized fields was imported as name %d, number %d, group %d, guide id %d long",
			len(long.Name), len(long.Number), len(long.Group), len(long.GuideID))
	}
	for _, c := range channels {
		if c.Name == "By stream id" && c.GuideID != "one.example" {
			t.Errorf("a channel keyed by its stream id lost its guide id: %+v", c)
		}
	}
}

// TestMemoryJobs pins the shared job runner: a job is answered at once and
// finishes in the background, a second request for the same target while it
// runs is the same job, a failure keeps its code and no other text, and a
// closed runner starts nothing.
func TestMemoryJobs(t *testing.T) {
	jobs := NewMemoryJobs(t.Context())
	release := make(chan struct{})
	first := jobs.Start(JobGuideRefresh, "guide-1", func(context.Context) (JobOutcome, error) {
		<-release
		return JobOutcome{Publish: &PublishResult{Programs: 12}}, nil
	})
	if again := jobs.Start(JobGuideRefresh, "guide-1", func(context.Context) (JobOutcome, error) { panic("ran twice") }); again.ID != first.ID {
		t.Fatalf("a second refresh of the same target is job %s beside %s", again.ID, first.ID)
	}
	other := jobs.Start(JobSourceRefresh, "guide-1", func(context.Context) (JobOutcome, error) {
		return JobOutcome{}, fmt.Errorf("open http://stream.example.test/user/pass: %w", &RefreshError{Code: FailureDenied})
	})
	plain := jobs.Start(JobSourceRefresh, "source-2", func(context.Context) (JobOutcome, error) { return JobOutcome{}, errors.New("boom") })
	close(release)
	wait := func(id string) Job {
		t.Helper()
		for range 200 {
			if job, err := jobs.Get(id); err != nil {
				t.Fatal(err)
			} else if job.FinishedAt != nil {
				return job
			}
			runtime.Gosched()
			time.Sleep(time.Millisecond) //nolint:forbidigo // a background job has no event to wait on but its own record
		}
		t.Fatalf("job %s did not finish", id)
		return Job{}
	}
	if done := wait(first.ID); done.State != JobSucceeded || done.Publish == nil || done.Publish.Programs != 12 {
		t.Errorf("the job finished as %+v", done)
	}
	if failed := wait(other.ID); failed.State != JobFailed || failed.FailureCode != FailureDenied || other.ID == first.ID {
		t.Errorf("a refused refresh finished as %+v", failed)
	}
	if failed := wait(plain.ID); failed.State != JobFailed || failed.FailureCode != FailureUnreachable {
		t.Errorf("a refresh that failed for another reason finished as %+v", failed)
	}
	if _, err := jobs.Get("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown job: %v", err)
	}
	if err := jobs.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if late := jobs.Start(JobSourceRefresh, "source-3", func(context.Context) (JobOutcome, error) { panic("ran after close") }); late.State != JobFailed {
		t.Errorf("a job started after close: %+v", late)
	}
}

// A forced refresh never joins a refresh running without force, whose read
// may be past the gate already: it is a job of its own. A second forced
// request joins the first, and an unforced one joins whichever runs.
func TestMemoryJobsKeepAForcedRefreshItsOwn(t *testing.T) {
	jobs := NewMemoryJobs(t.Context())
	t.Cleanup(func() { _ = jobs.Close(context.Background()) })
	release := make(chan struct{})
	defer close(release)
	held := func(context.Context) (JobOutcome, error) {
		<-release
		return JobOutcome{}, nil
	}
	plain := jobs.Start(JobSourceRefresh, "source-1", held)
	forced := jobs.StartForced(JobSourceRefresh, "source-1", held)
	if forced.ID == plain.ID || !forced.Forced || plain.Forced {
		t.Fatalf("a forced refresh beside a running one: %+v and %+v; want a forced job of its own", forced, plain)
	}
	if again := jobs.StartForced(JobSourceRefresh, "source-1", func(context.Context) (JobOutcome, error) { panic("ran twice") }); again.ID != forced.ID {
		t.Errorf("a second forced refresh is job %s; want %s", again.ID, forced.ID)
	}
	other := jobs.Start(JobGuideRefresh, "guide-1", held)
	if forcedGuide := jobs.StartForced(JobGuideRefresh, "guide-1", held); forcedGuide.ID == other.ID {
		t.Error("a forced guide refresh joined an unforced one")
	} else if joined := jobs.Start(JobGuideRefresh, "guide-1", func(context.Context) (JobOutcome, error) { panic("ran twice") }); joined.ID != other.ID && joined.ID != forcedGuide.ID {
		t.Errorf("an unforced request started job %s beside the running ones", joined.ID)
	}
}

// TestMatchGuide pins how a lineup channel finds its guide channel when ids
// are there, missing, shared, cased differently or unmatched.
func TestMatchGuide(t *testing.T) {
	guide := []GuideChannel{
		{Key: "one.example", DisplayNames: []string{"One"}},
		{Key: "Two.Example", DisplayNames: []string{"Two", "TWO HD"}},
		{Key: "news-a", DisplayNames: []string{"News"}},
		{Key: "news-b", DisplayNames: []string{"News"}},
		{Key: "three", DisplayNames: []string{"Channel Three!"}},
	}
	override := GuideMapping{GuideSourceID: "g1", ChannelKey: "gone", Match: GuideMatchOverride}
	channels := []MappableChannel{
		{ID: "by-id", GuideID: "one.example", Name: "Whatever"},
		{ID: "by-id-too", SourceID: "s2", GuideID: "one.example", Name: "Shares a guide channel"},
		{ID: "by-case", GuideID: "two.example", Name: "x"},
		{ID: "by-name", Name: "channel  three"},
		{ID: "name-shared", Name: "News"},
		{ID: "id-unknown", GuideID: "nine.example", Name: "Nine"},
		{ID: "id-unknown-name-known", GuideID: "nine.example", Name: "One"},
		{ID: "overridden", GuideID: "one.example", Current: override},
		{ID: "off", GuideID: "one.example", Current: GuideMapping{Match: GuideMatchOff}},
		{ID: "elsewhere", GuideID: "one.example", Current: GuideMapping{GuideSourceID: "g2", ChannelKey: "k", Match: GuideMatchID}},
		{ID: "was-matched", Name: "Nothing", Current: GuideMapping{GuideSourceID: "g1", ChannelKey: "old", Match: GuideMatchID, Placeholder: 1800e9}},
	}
	got := MatchGuide("g1", channels, guide)
	for id, want := range map[string]string{
		"by-id": "guide_id one.example", "by-id-too": "guide_id one.example", "by-case": "guide_id Two.Example",
		"by-name": "name three", "name-shared": "none ", "id-unknown": "none ", "id-unknown-name-known": "name one.example",
		"overridden": "override gone", "off": "off ", "elsewhere": "guide_id k", "was-matched": "none ",
	} {
		if m := got[id]; string(m.Match)+" "+m.ChannelKey != want {
			t.Errorf("%s matched %q %q, want %s", id, m.Match, m.ChannelKey, want)
		}
	}
	if got["elsewhere"].GuideSourceID != "g2" || got["by-id"].GuideSourceID != "g1" || got["name-shared"].GuideSourceID != "" ||
		got["was-matched"].Placeholder != 1800e9 {
		t.Errorf("guide sources and placeholders: %+v", got)
	}
}

// TestStreamIDsTellChannelsApart pins the address shapes a stream id must
// tell apart, fifty channels of each: the stream named in the query string,
// in a host-and-port path segment (a multicast relay), in a numbered
// directory before a fixed file name, in a directory before a fixed word,
// and in the file name. In each, every entry is its own channel, and a new
// account (path, host, port, and the credential parameters) changes no key.
func TestStreamIDsTellChannelsApart(t *testing.T) {
	shapes := map[string]func(account string, n int) string{
		"query": func(a string, n int) string {
			return fmt.Sprintf("http://%s.example.test/stream.ts?id=%d&token=%s", a, n, a)
		},
		"host and port": func(a string, n int) string {
			return fmt.Sprintf("http://%s.example.test:4022/udp/239.1.1.%d:1234", a, n)
		},
		"numbered folder": func(a string, n int) string {
			return fmt.Sprintf("http://stream.example.test/live/%d/index.m3u8?password=%s", n, a)
		},
		"numbered folder with options": func(a string, n int) string {
			return fmt.Sprintf("https://stream.example.test/%s/live/%d/index.m3u8?quality=hd&token=%s", a, n, a)
		},
		"folder and word": func(a string, n int) string {
			return fmt.Sprintf("https://%s:pw@stream.example.test/play/%d/mpegts", a, n)
		},
		"file name": func(a string, n int) string {
			return fmt.Sprintf("http://stream.example.test/live/%s/pw-%s/%d.ts", a, a, n)
		},
		"query, no folder": func(a string, n int) string {
			return fmt.Sprintf("http://stream.example.test/%s/play?channel=%d&sig=%s", a, n, a)
		},
	}
	for name, address := range shapes {
		playlist := func(account string) []PlaylistEntry {
			entries := make([]PlaylistEntry, 50)
			for i := range entries {
				entries[i] = PlaylistEntry{Name: fmt.Sprintf("Channel %d", i+1), Address: NewSecret(address(account, i+1))}
			}
			return entries
		}
		channels, rejected := ChannelKeys(playlist("alpha"))
		if len(channels) != 50 || len(rejected) != 0 {
			t.Errorf("%s: %d of 50 entries are channels, rejected %v", name, len(channels), rejected)
			continue
		}
		before, after := keysByName(t, playlist("alpha")), keysByName(t, playlist("beta"))
		for channel, key := range before {
			if after[channel] != key {
				t.Errorf("%s: %s changed key with the account", name, channel)
				break
			}
			if strings.Contains(key, "alpha") {
				t.Errorf("%s: a key holds part of the account", name)
				break
			}
		}
	}
	for address, want := range map[string]string{
		"http://h.example.test/a/b/7.ts":                    "7",
		"http://h.example.test/udp/239.1.1.7:1234":          "239.1.1.7:1234",
		"http://h.example.test/live/7/index.m3u8":           "7/index",
		"http://h.example.test/stream.ts?id=7&token=secret": "?id=7",
		"http://h.example.test/stream.ts":                   "",
		"http://h.example.test/x/":                          "",
		"http://h.example.test/x/?b=2&a=1&KEY=secret":       "?a=1&b=2",
		"http://h.example.test/v1.2/channel.name.ts":        "channel.name",
	} {
		if got, _ := streamIDs(NewSecret(address)); got != want {
			t.Errorf("streamIDs(%s) = %q, want %q", address, got, want)
		}
	}
}

// TestKeysAreBounded pins that no entry can make a key longer than the
// unique index takes: a long channel id, number or guide id is replaced by
// a digest that keeps its method, differs where the long values differ, and
// is the same on the next refresh.
func TestKeysAreBounded(t *testing.T) {
	long := strings.Repeat("x", 5000)
	entries := []PlaylistEntry{
		{Name: "A", ChannelID: long + "a", Address: NewSecret("http://h.example.test/1.ts")},
		{Name: "B", ChannelID: long + "b", Address: NewSecret("http://h.example.test/2.ts")},
		{Name: "C", Number: long, Address: NewSecret("http://h.example.test/")},
		{Name: "D", GuideID: long, Address: NewSecret("http://h.example.test/x/")},
		{Name: "E", ChannelID: strings.Repeat("y", MaxKeyBytes-len("id:")), Address: NewSecret("http://h.example.test/5.ts")},
	}
	first, rejected := ChannelKeys(entries)
	again, _ := ChannelKeys(entries)
	if len(first) != 5 || len(rejected) != 0 {
		t.Fatalf("%d of 5 entries are channels, rejected %v", len(first), rejected)
	}
	seen := map[string]bool{}
	for i, channel := range first {
		if len(channel.Key) > MaxKeyBytes || seen[channel.Key] || again[i].Key != channel.Key {
			t.Errorf("%s: key of %d bytes, seen before %t, stable %t", channel.Name, len(channel.Key), seen[channel.Key], again[i].Key == channel.Key)
		}
		seen[channel.Key] = true
	}
	for i, prefix := range []string{"id:sha256:", "id:sha256:", "num:sha256:", "guide:sha256:", "id:yyy"} {
		if !strings.HasPrefix(first[i].Key, prefix) {
			t.Errorf("%s: key %.20s…, want it to start %s", first[i].Name, first[i].Key, prefix)
		}
	}
	if len(first[4].Key) != MaxKeyBytes {
		t.Errorf("a key of exactly the bound was changed: %d bytes", len(first[4].Key))
	}
	if short := "tvg.example"; BoundKey(short) != short || len(BoundKey(strings.Repeat("z", 70000))) > MaxKeyBytes {
		t.Error("BoundKey changed a short key or left a long one long")
	}
}

// TestMemoryJobsForgetAfterRetention pins that a finished job is readable
// for JobRetention and then gone, whether or not another job has started
// since.
func TestMemoryJobsForgetAfterRetention(t *testing.T) {
	jobs := NewMemoryJobs(t.Context())
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	jobs.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	job := jobs.Start(JobSourceRefresh, "s1", func(context.Context) (JobOutcome, error) { return JobOutcome{}, nil })
	if err := jobs.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := jobs.Get(job.ID); err != nil || got.State != JobSucceeded {
		t.Fatalf("the finished job reads %+v, %v", got, err)
	}
	mu.Lock()
	now = now.Add(JobRetention + time.Second)
	mu.Unlock()
	if _, err := jobs.Get(job.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a job finished longer ago than the retention: %v, want not found", err)
	}
}

// TestALongGuideIDStillMatches pins that a guide id longer than the key
// bound matches its guide channel: the lineup's id and the guide channel's
// key are bounded the same way, in ChannelKeys, by the guide parser and in
// MatchGuide itself for a lineup that did not come through ChannelKeys.
func TestALongGuideIDStillMatches(t *testing.T) {
	long := strings.Repeat("station.example/", 80)
	guide := []GuideChannel{{Key: BoundKey(long), DisplayNames: []string{"Somewhere else"}}, {Key: "short.example"}}
	channels, _ := ChannelKeys([]PlaylistEntry{{Name: "Long", GuideID: long, Address: NewSecret("http://h.example.test/1.ts")}})
	got := MatchGuide("g1", []MappableChannel{
		{ID: "imported", GuideID: channels[0].GuideID, Name: "Long"},
		// As a tuner adapter might hand it over; of another source, so that
		// the two are no id shared within a source.
		{ID: "raw", SourceID: "tuner", GuideID: long, Name: "Raw"},
		{ID: "other", GuideID: long + "x", Name: "Other"},
	}, guide)
	for _, id := range []string{"imported", "raw"} {
		if m := got[id]; m.Match != GuideMatchID || m.ChannelKey != BoundKey(long) {
			t.Errorf("%s: %+v, want a match by id on the bounded key", id, m)
		}
	}
	if m := got["other"]; m.Match != GuideMatchNone {
		t.Errorf("a different long id matched: %+v", m)
	}
}

// TestABlockedAddressIsItsOwnRefusal pins that a start refused because the
// address rule forbids the channel's address is recorded as that, and not
// as a source that said no: a repeat of the attempt is answered the same
// final refusal, which a client must not retry.
func TestABlockedAddressIsItsOwnRefusal(t *testing.T) {
	refused := fmt.Errorf("open the channel: %w", ErrBlockedAddress)
	if got := RefusalOf(refused); got != RefusedBlocked {
		t.Fatalf("a blocked address is recorded as %q, want %q", got, RefusedBlocked)
	}
	back := RefusedBlocked.Err()
	if !errors.Is(back, ErrBlockedAddress) || RefusalOf(back) != RefusedBlocked {
		t.Fatalf("the recorded refusal comes back as %v", back)
	}
	// A source that refused the request is still its own kind.
	if got := RefusalOf(fmt.Errorf("status 403: %w", ErrUpstreamDenied)); got != RefusedDenied {
		t.Fatalf("a source that said no is recorded as %q", got)
	}
	if errors.Is(RefusedDenied.Err(), ErrBlockedAddress) {
		t.Fatal("a source that said no comes back as a blocked address")
	}
}

// TestChannelKeysDisambiguateMatchingPathsAcrossHosts pins that channels on
// different hosts sharing the same stream path or selector stay distinct
// instead of colliding or dropping, while explicit IDs, non-colliding keys,
// genuine same-host duplicates, same-host conflicts, and credential secrecy
// keep their existing behavior.
func TestChannelKeysDisambiguateMatchingPathsAcrossHosts(t *testing.T) {
	base := []PlaylistEntry{
		{Name: "Station One", GuideID: "one.example", Address: NewSecret("http://one.example:8080/hls/livestream/index.m3u8")},
		{Name: "Station Two", GuideID: "two.example", Address: NewSecret("http://two.example:8080/hls/livestream/index.m3u8")},
		{Name: "Unique", GuideID: "unique.example", Address: NewSecret("https://three.example/hls/other/index.m3u8")},
	}
	channels, rejected := ChannelKeys(base)
	if len(channels) != 3 || len(rejected) != 0 {
		t.Fatalf("different hosts with same path: %d channels, rejected %v; want 3 and empty", len(channels), rejected)
	}
	want := keysByName(t, base)
	if want["Station One"] == want["Station Two"] {
		t.Fatalf("colliding hosts got the same key %q", want["Station One"])
	}
	for name, key := range want {
		if !strings.HasPrefix(key, "loc:") || len(key) > MaxKeyBytes {
			t.Errorf("%s: unexpected key %q", name, key)
		}
		for _, leaked := range []string{"one.example", "two.example", "three.example", "livestream"} {
			if strings.Contains(key, leaked) {
				t.Errorf("%s: key %q leaks %q", name, key, leaked)
			}
		}
	}

	// Non-colliding channels keep the exact key they get alone.
	alone, _ := ChannelKeys([]PlaylistEntry{base[2]})
	if alone[0].Key != want["Unique"] {
		t.Errorf("non-colliding channel changed key from %q to %q", alone[0].Key, want["Unique"])
	}

	// Reordering preserves every key.
	reordered := slices.Clone(base)
	slices.Reverse(reordered)
	if got := keysByName(t, reordered); got["Station One"] != want["Station One"] || got["Station Two"] != want["Station Two"] || got["Unique"] != want["Unique"] {
		t.Errorf("reordering changed keys: got %v, want %v", got, want)
	}

	// Changing scheme, port, host case/trailing dot, credentials, and earlier
	// account path segments on the same host preserves every key and leaks no
	// credentials.
	rewritten := []PlaylistEntry{
		{Name: "Station One", GuideID: "one.example", Address: NewSecret("https://user1:secret1@ONE.EXAMPLE.:8443/acct1/hls/livestream/index.m3u8?token=tok1")},
		{Name: "Station Two", GuideID: "two.example", Address: NewSecret("https://user2:secret2@two.example./acct2/hls/livestream/index.m3u8?sig=sig2")},
		{Name: "Unique", GuideID: "unique.example", Address: NewSecret("https://three.example/acct3/hls/other/index.m3u8?password=pw3")},
	}
	if got := keysByName(t, rewritten); got["Station One"] != want["Station One"] || got["Station Two"] != want["Station Two"] || got["Unique"] != want["Unique"] {
		t.Errorf("rewriting host case/port/credentials changed keys: got %v, want %v", got, want)
	}
	for _, key := range keysByName(t, rewritten) {
		for _, secretPart := range []string{"user1", "secret1", "tok1", "user2", "secret2", "sig2", "pw3"} {
			if strings.Contains(key, secretPart) {
				t.Fatalf("key %q leaks credential %q", key, secretPart)
			}
		}
	}

	// Without guide IDs (or with matching guide IDs), different hosts with the
	// same path are still kept as distinct channels rather than dropped as duplicates.
	noGuide, noGuideRejected := ChannelKeys([]PlaylistEntry{
		{Name: "Station One", Address: NewSecret("https://one.example/hls/livestream/index.m3u8")},
		{Name: "Station Two", Address: NewSecret("https://two.example/hls/livestream/index.m3u8")},
	})
	if len(noGuide) != 2 || len(noGuideRejected) != 0 || noGuide[0].Key != want["Station One"] || noGuide[1].Key != want["Station Two"] {
		t.Errorf("without tvg-id: %d channels (%+v), rejected %v; want both kept with matching keys", len(noGuide), noGuide, noGuideRejected)
	}

	// Adjacent path shapes: non-generic filename, query selector, and IPv6
	// normalization across hosts.
	adjacent, adjRejected := ChannelKeys([]PlaylistEntry{
		{Name: "File A", GuideID: "fa", Address: NewSecret("https://one.example/ch1/main.m3u8")},
		{Name: "File B", GuideID: "fb", Address: NewSecret("https://two.example/ch2/main.m3u8")},
		{Name: "Sel A", GuideID: "sa", Address: NewSecret("https://one.example/play?id=7")},
		{Name: "Sel B", GuideID: "sb", Address: NewSecret("https://two.example/play?id=7")},
		{Name: "IPv6 A", GuideID: "v6a", Address: NewSecret("http://[2001:db8:0:0::1]:8080/hls/livestream/index.m3u8")},
		{Name: "IPv6 A Dup", GuideID: "v6a", Address: NewSecret("http://[2001:db8::1]/hls/livestream/index.m3u8")},
		{Name: "IPv6 B", GuideID: "v6b", Address: NewSecret("http://[2001:db8::2]:8080/hls/livestream/index.m3u8")},
	})
	if len(adjacent) != 6 || adjRejected[RejectDuplicate] != 1 || adjRejected[RejectConflictingID] != 0 {
		t.Errorf("adjacent shapes: %d channels, rejected %v; want 6 channels and 1 duplicate", len(adjacent), adjRejected)
	}

	// Genuine same-host duplicate alongside another host stays duplicate, and
	// same-host conflicting guide IDs alongside another host still conflict.
	dupMixed, dupMixedRej := ChannelKeys([]PlaylistEntry{
		{Name: "One", GuideID: "one.example", Group: "News", Address: NewSecret("http://one.example:8080/hls/livestream/index.m3u8")},
		{Name: "One Again", GuideID: "one.example", Group: "All", Address: NewSecret("https://ONE.EXAMPLE./hls/livestream/index.m3u8?token=abc")},
		{Name: "Two", GuideID: "two.example", Address: NewSecret("http://two.example:8080/hls/livestream/index.m3u8")},
	})
	if len(dupMixed) != 2 || dupMixedRej[RejectDuplicate] != 1 || dupMixedRej[RejectConflictingID] != 0 {
		t.Errorf("same-host duplicate with another host: %d channels, rejected %v; want 2 and 1 duplicate", len(dupMixed), dupMixedRej)
	}

	_, conflictMixedRej := ChannelKeys([]PlaylistEntry{
		{Name: "One A", GuideID: "one-a.example", Address: NewSecret("https://one.example/a/play?channel=4")},
		{Name: "One B", GuideID: "one-b.example", Address: NewSecret("https://one.example/b/play?channel=4")},
		{Name: "Two", GuideID: "two.example", Address: NewSecret("https://two.example/play?channel=4")},
	})
	if conflictMixedRej[RejectConflictingID] != 1 {
		t.Errorf("same-host conflicting guide IDs alongside another host: rejected %v; want 1 conflicting_id", conflictMixedRej)
	}

	// Explicit channel-id keeps id: and does not force another host onto a
	// host-qualified locator key; dropped entries do not either.
	unqualified, _ := ChannelKeys([]PlaylistEntry{
		{Name: "Station Two", GuideID: "two.example", Address: NewSecret("http://two.example:8080/hls/livestream/index.m3u8")},
	})
	explicitAndJunk, ejRej := ChannelKeys([]PlaylistEntry{
		{Name: "Station One", ChannelID: "explicit-1", GuideID: "one.example", Address: NewSecret("http://one.example:8080/hls/livestream/index.m3u8")},
		{Name: "", Address: NewSecret("http://three.example:8080/hls/livestream/index.m3u8")},
		{Name: "Station Two", GuideID: "two.example", Address: NewSecret("http://two.example:8080/hls/livestream/index.m3u8")},
	})
	if len(explicitAndJunk) != 2 || ejRej[RejectNoName] != 1 {
		t.Fatalf("explicit + junk: %d channels, rejected %v", len(explicitAndJunk), ejRej)
	}
	if explicitAndJunk[0].Key != "id:explicit-1" || explicitAndJunk[0].KeyMethod != KeyChannelID {
		t.Errorf("explicit channel-id changed: %+v", explicitAndJunk[0])
	}
	if explicitAndJunk[1].Key != unqualified[0].Key {
		t.Errorf("explicit/dropped sibling altered locator key: got %q, want %q", explicitAndJunk[1].Key, unqualified[0].Key)
	}

	// ParseHostLocatorKey extracts base and optional legacy query-only keys
	// from host-qualified keys while rejecting unqualified and non-locator keys.
	baseOnlyKey, _, hostPathKey := LocatorIdentities(NewSecret("https://one.example/hls/livestream/index.m3u8"))
	if gotBase, gotLegacy, ok := ParseHostLocatorKey(hostPathKey); !ok || gotBase != baseOnlyKey || gotLegacy != "" {
		t.Errorf("ParseHostLocatorKey(path-only %q) = (%q, %q, %t), want (%q, \"\", true)", hostPathKey, gotBase, gotLegacy, ok, baseOnlyKey)
	}
	baseQueryKey, legacyQueryKey, hostQueryKey := LocatorIdentities(NewSecret("https://one.example/hls/sample/index.m3u8?quality=hd"))
	if gotBase, gotLegacy, ok := ParseHostLocatorKey(hostQueryKey); !ok || gotBase != baseQueryKey || gotLegacy != legacyQueryKey {
		t.Errorf("ParseHostLocatorKey(folder+query %q) = (%q, %q, %t), want (%q, %q, true)", hostQueryKey, gotBase, gotLegacy, ok, baseQueryKey, legacyQueryKey)
	}
	for _, nonHost := range []string{baseOnlyKey, "loc:sha256:" + strings.Repeat("a", 64), "id:explicit-1", "loc:short:hex"} {
		if b, l, ok := ParseHostLocatorKey(nonHost); ok {
			t.Errorf("ParseHostLocatorKey(%q) = (%q, %q, true), want false", nonHost, b, l)
		}
	}
}
