package tunerfixture

import (
	"bufio"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// shapes are the stream address shapes the playlist uses in turn, the ones
// the server's stream id rule is pinned against: the stream named in the
// query string, in a host-and-port path segment, in a numbered directory
// before a fixed file name, in a directory before a fixed word, in the file
// name with the account and password in the path before it, and in the
// query with no directory. Each returns the path and query of channel n.
var shapes = []func(account, password string, n int) string{
	func(a, _ string, n int) string {
		return fmt.Sprintf("/stream.ts?id=%d&token=%s", n, url.QueryEscape(a))
	},
	func(_, _ string, n int) string { return fmt.Sprintf("/udp/239.1.%d.%d:1234", n/256, n%256) },
	func(_, p string, n int) string {
		return fmt.Sprintf("/live/%d/index.ts?password=%s", n, url.QueryEscape(p))
	},
	func(a, p string, n int) string {
		return fmt.Sprintf("/play/%d/mpegts?username=%s&password=%s", n, url.QueryEscape(a), url.QueryEscape(p))
	},
	func(a, p string, n int) string {
		return fmt.Sprintf("/live/%s/%s/%d.ts", url.PathEscape(a), url.PathEscape(p), n)
	},
	func(a, p string, n int) string {
		return fmt.Sprintf("/%s/play?channel=%d&sig=%s", url.PathEscape(a), n, url.QueryEscape(p))
	},
}

// streamPath is the path and query of channel n's playlist address.
func (s *Server) streamPath(n int) string {
	return shapes[(n-1)%len(shapes)](s.cfg.Account, s.cfg.Password, n)
}

// GuideID is a channel's guide id in the playlist, empty when it has none:
// every seventh channel has none, and a channel numbered 3, 13, 23 and so on
// shares the id of the channel before it, as an HD and an SD feed of one
// station do.
func GuideID(index int) string {
	switch {
	case index%7 == 0:
		return ""
	case index%10 == 3 && (index-1)%7 != 0:
		return GuideID(index - 1)
	}
	return fmt.Sprintf("fx%d.fixture.test", index)
}

// offAirGuideIDs are guide channels no playlist entry names, as a guide file
// for a larger package has.
var offAirGuideIDs = []string{"fx-offair-1.fixture.test", "fx-offair-2.fixture.test"}

// PlaylistRejects is how many entries past the channels the playlist adds,
// each of which the server must leave out: the first channel listed again
// (a duplicate), one with a user name and password in the address's
// authority (refused as unsupported_scheme) and one that names a manifest
// (not_a_transport_stream).
const PlaylistRejects = 3

func (s *Server) group(ch Channel) string {
	switch ch.Profile {
	case ProfileH264:
		return "FX Progressive"
	case ProfileMPEG2:
		return "FX Interlaced"
	}
	return "FX File"
}

// servePlaylist writes the playlist: every channel with its guide id, name,
// number, logo (logo.go) and group, then the entries the server must reject.
func (s *Server) servePlaylist(w http.ResponseWriter, r *http.Request) {
	b := base(r)
	w.Header().Set("Content-Type", "audio/x-mpegurl")
	out := bufio.NewWriter(w)
	defer func() { _ = out.Flush() }()
	_, _ = out.WriteString("#EXTM3U\n")
	entry := func(ch Channel, group, address string) {
		var attrs strings.Builder
		if id := GuideID(ch.Index); id != "" {
			fmt.Fprintf(&attrs, ` tvg-id="%s"`, id)
		}
		// Every fifth entry has no name attribute: its name is the title.
		if ch.Index%5 != 0 {
			fmt.Fprintf(&attrs, ` tvg-name="%s"`, ch.Name)
		}
		fmt.Fprintf(&attrs, ` tvg-chno="%d"`, ch.Index)
		if !GuideIconOnly(ch.Index) {
			fmt.Fprintf(&attrs, ` tvg-logo="%s%s"`, b, LogoPath(ch.Index))
		}
		fmt.Fprintf(&attrs, ` group-title="%s"`, group)
		_, _ = fmt.Fprintf(out, "#EXTINF:-1%s,%s\n%s\n", attrs.String(), ch.Name, address)
	}
	for _, ch := range s.channels {
		entry(ch, s.group(ch), b+s.streamPath(ch.Index))
	}
	first := s.channels[0]
	entry(first, "FX Favorites", b+s.streamPath(first.Index))
	withUser := &url.URL{Scheme: "http", User: url.UserPassword(s.cfg.Account, s.cfg.Password), Host: r.Host, Path: "/play/1/mpegts"}
	entry(Channel{Index: len(s.channels) + 1, Name: "FX Account In Address"}, "FX Rejected", withUser.String())
	entry(Channel{Index: len(s.channels) + 2, Name: "FX Manifest"}, "FX Rejected", fmt.Sprintf("%s/live/%d/index.mpd", b, len(s.channels)+2))
}

// servePlaylistStream serves a playlist stream address. Playlist streams
// take no tuner: a provider's limit is the source's stream limit, which the
// server keeps itself.
func (s *Server) servePlaylistStream(w http.ResponseWriter, r *http.Request) {
	key := r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		key += "?" + r.URL.RawQuery
	}
	index, ok := s.routes[key]
	if !ok {
		http.NotFound(w, r)
		return
	}
	ch, _ := s.channel(index)
	s.stream(w, r, ch, false)
}

// buildRoutes maps every playlist stream address's path and query to its
// channel.
func (s *Server) buildRoutes() {
	s.routes = make(map[string]int, len(s.channels))
	for _, ch := range s.channels {
		s.routes[s.streamPath(ch.Index)] = ch.Index
	}
}

// guideTime is the guide file's time format.
const guideTime = "20060102150405 -0700"

// elementProgram is the guide format's element for one program.
const elementProgram = "programme" //nolint:misspell // the element's name in the format

// programTitles are the guide's invented program titles.
var programTitles = []string{
	"Morning Test Card", "Tone and Bars", "The Pattern Hour", "Signal Report",
	"Grey Scale Tonight", "Calibration Classics", "Sync Pulse Weekly", "Late Night Color Bars",
}

// slot is the guide's program length.
const slot = 30 * time.Minute

// serveGuide writes the guide file: a channel for every guide id the
// playlist names, each with an icon (logo.go), and two it does not, and
// programs of half an hour from two hours back to GuideHours ahead.
func (s *Server) serveGuide(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	out := bufio.NewWriter(w)
	defer func() { _ = out.Flush() }()
	text := func(v string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(v))
		return b.String()
	}
	_, _ = out.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<tv generator-info-name=\"tv-tuner-fixture\">\n")
	type guideChannel struct {
		id, name string
		seed     int
	}
	var ids []guideChannel
	seen := map[string]bool{}
	for _, ch := range s.channels {
		if id := GuideID(ch.Index); id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, guideChannel{id: id, name: ch.Name, seed: ch.Index})
		}
	}
	for i, id := range offAirGuideIDs {
		ids = append(ids, guideChannel{id: id, name: "FX Off Air " + strconv.Itoa(i+1), seed: i})
	}
	// The writes go to the buffer; a failed write to the client is the
	// client gone, which Flush reports and nothing need answer.
	for _, c := range ids {
		icon := ""
		if c.seed >= 1 && c.seed <= len(s.channels) && !strings.HasPrefix(c.id, "fx-offair") {
			icon = fmt.Sprintf("<icon src=\"%s%s\"/>", base(r), IconPath(c.seed))
		}
		_, _ = fmt.Fprintf(out, "  <channel id=\"%s\"><display-name>%s</display-name>%s</channel>\n", text(c.id), text(c.name), icon)
	}
	start := s.cfg.Now().UTC().Truncate(slot).Add(-2 * time.Hour)
	slots := s.cfg.GuideHours*2 + 4
	for _, c := range ids {
		for k := range slots {
			from := start.Add(time.Duration(k) * slot)
			title := programTitles[(c.seed+k)%len(programTitles)]
			_, _ = fmt.Fprintf(out, "  <%s start=\"%s\" stop=\"%s\" channel=\"%s\"><title>%s</title><desc>A synthetic program of the test fixture.</desc><category>Test</category><episode-num system=\"onscreen\">E%d</episode-num></%s>\n",
				elementProgram, from.Format(guideTime), from.Add(slot).Format(guideTime), text(c.id), text(title), k+1, elementProgram)
		}
	}
	_, _ = out.WriteString("</tv>\n")
}
