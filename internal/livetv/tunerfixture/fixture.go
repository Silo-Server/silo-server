package tunerfixture

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Profile is how a channel's stream is encoded.
type Profile string

const (
	// ProfileH264 is progressive H.264 with AAC: the packager's copy path.
	ProfileH264 Profile = "h264"
	// ProfileMPEG2 is interlaced MPEG-2 with AC-3, as broadcast: the
	// packager's transcode path.
	ProfileMPEG2 Profile = "mpeg2"
	// ProfileFile loops a transport stream file as it is, for what the
	// test pattern cannot make (captions, a broadcaster's oddities).
	ProfileFile Profile = "file"
	// ProfileH264Interlaced is interlaced H.264 1080i with AAC: a transcode
	// for its interlacing alone.
	ProfileH264Interlaced Profile = "h264i"
	// ProfileH264AC3 is progressive H.264 with AC-3: the video copied, the
	// audio re-encoded.
	ProfileH264AC3 Profile = "h264ac3"
	// ProfileOpenGOP is progressive H.264 whose random access points are
	// recovery points, not IDR pictures: planned as a copy, found unsafe by
	// the packager, and planned again as a transcode.
	ProfileOpenGOP Profile = "opengop"
	// ProfileAACLowRate is progressive H.264 with AAC-LC at 24 kHz, the rate
	// of HE-AAC's core: its audio is re-encoded, as HE-AAC would be.
	ProfileAACLowRate Profile = "aac24k"
	// ProfileHEVC is HEVC with AAC: copied for a player that takes it,
	// converted for others.
	ProfileHEVC Profile = "hevc"
	// ProfileHEVCHDR is HEVC in HDR10 with E-AC-3 and open groups of pictures,
	// as broadcast in UHD.
	ProfileHEVCHDR Profile = "hevchdr"
	// ProfileLoopClip is a short video-only clip sent again and again, its
	// clock going back by the clip's length each time round: what a
	// provider or a box in between sends an account that has expired or is
	// at its connection limit. The server tells it and says so.
	ProfileLoopClip Profile = "loopclip"
	// ProfileLoopClipFlagged is ProfileLoopClip with each round's seam
	// flagged as a discontinuity on a packet that carries no clock sample,
	// as some muxers mark a splice.
	ProfileLoopClipFlagged Profile = "loopclipflagged"
	// ProfileLoopClipLong is ProfileLoopClip with a clip of ten seconds,
	// long enough that a copy writes the segments a start waits for
	// before each seam.
	ProfileLoopClipLong Profile = "loopcliplong"
)

// ParseProfile reads a profile's name.
func ParseProfile(name string) (Profile, error) {
	switch p := Profile(name); p {
	case ProfileH264, ProfileMPEG2, ProfileFile, ProfileH264Interlaced, ProfileH264AC3, ProfileOpenGOP, ProfileAACLowRate, ProfileHEVC, ProfileHEVCHDR,
		ProfileLoopClip, ProfileLoopClipFlagged, ProfileLoopClipLong:
		return p, nil
	}
	return "", fmt.Errorf("unknown profile %q (want h264, mpeg2, file, h264i, h264ac3, opengop, aac24k, hevc, hevchdr, loopclip, loopclipflagged or loopcliplong)", name)
}

// The lineup's codec names.
const (
	lineupH264 = "H264"
	lineupAAC  = "AAC"
	lineupAC3  = "AC3"
	lineupHEVC = "HEVC"
)

// Codecs are the lineup's names of the profile's codecs. A looped file's are
// not known, and a device that does not know them leaves them out.
func (p Profile) codecs() (video, audio string) {
	switch p {
	case ProfileH264, ProfileH264Interlaced, ProfileOpenGOP, ProfileAACLowRate:
		return lineupH264, lineupAAC
	case ProfileH264AC3:
		return lineupH264, lineupAC3
	case ProfileMPEG2:
		return "MPEG2", lineupAC3
	case ProfileHEVC:
		return lineupHEVC, lineupAAC
	case ProfileHEVCHDR:
		return lineupHEVC, "EAC3"
	}
	return "", ""
}

// Channel is one channel of the fixture. Index is its place, from 1; the
// tuner lineup numbers it <Index>.1 and the playlist numbers it Index.
type Channel struct {
	Index   int
	Name    string
	Profile Profile
}

// GuideNumber is the channel's number in the tuner lineup.
func (c Channel) GuideNumber() string { return strconv.Itoa(c.Index) + ".1" }

// themes name the channels. They are invented and plainly test channels.
var themes = []string{"Test Card", "Tone Lab", "Pattern Works", "Signal Check", "Color Bars", "Sync Pulse", "Grey Scale", "Calibration"}

// DefaultTuners is the tuner count of a Config that names none.
const DefaultTuners = 2

// DefaultPlaylistEncoders is the playlist encoder cap of a Config that
// names none.
const DefaultPlaylistEncoders = 4

// Config is a fixture's setup.
type Config struct {
	// Channels is how many channels the fixture lists, 1 or more.
	Channels int
	// Tuners is how many tuner streams may run at once, 1 to 255 (the
	// discovery answer holds it in a byte); a tune past it is answered 503.
	// 0 is DefaultTuners. There is no "no limit": the device reports its
	// count, which the server takes as the source's stream limit, and a
	// device that reported none would leave the server at its own default.
	Tuners int
	// Profiles are given to the channels in turn: channel 1 the first, 2
	// the second and so on. Empty is h264 and mpeg2.
	Profiles []Profile
	// MaxPlaylistEncoders caps the channels that playlist readers keep
	// running: another reader of such a channel shares its encoder, and a
	// playlist reader of one more channel is answered 503. Tuner streams are
	// held to Tuners instead. 0 is DefaultPlaylistEncoders.
	MaxPlaylistEncoders int
	// DeviceID is the tuner's id: eight hexadecimal digits.
	DeviceID string
	// DRMChannels is how many channels the lineup adds at its end marked as
	// copy-protected, which the server must keep but cannot play.
	DRMChannels int
	// Account and Password go into the playlist's stream addresses.
	Account, Password string
	// GuideHours is how far ahead the guide file runs; it starts two hours
	// back.
	GuideHours int
	// Faults are the channels' faults by index, as at start.
	Faults map[int]Fault
	// Source makes a channel's stream.
	Source Source
	// Log is where the fixture says what it does; nil is the default logger.
	Log *slog.Logger
	// Now is the clock of the guide file; nil is time.Now.
	Now func() time.Time
	// Large, when its Channels is not 0, also serves a large playlist and
	// guide file of that shape at /large/playlist and /large/guide, read
	// whole for each request (the playlist with no stream behind it: its
	// addresses are on a host that does not exist). Large.Start is Now.
	Large Large
}

// Server is a running fixture.
type Server struct {
	cfg      Config
	channels []Channel
	hub      *hub
	log      *slog.Logger
	// routes maps each playlist stream address's path and query to its
	// channel.
	routes map[string]int

	mu     sync.Mutex
	faults map[int]Fault
	inUse  int
	// tunes counts the tuner streams opened, refused counts refusals.
	tunes, refused int
	// logoRequests counts the requests for logos and guide icons.
	logoRequests int
}

// New makes a fixture.
func New(cfg Config) (*Server, error) {
	if cfg.Channels < 1 {
		return nil, errors.New("tunerfixture: at least one channel")
	}
	switch {
	case cfg.Tuners == 0:
		cfg.Tuners = DefaultTuners
	case cfg.Tuners < 0 || cfg.Tuners > 255:
		return nil, fmt.Errorf("tunerfixture: %d tuners; a device has 1 to 255", cfg.Tuners)
	}
	switch {
	case cfg.MaxPlaylistEncoders == 0:
		cfg.MaxPlaylistEncoders = DefaultPlaylistEncoders
	case cfg.MaxPlaylistEncoders < 0:
		return nil, errors.New("tunerfixture: a negative playlist encoder cap")
	}
	if cfg.Source == nil {
		return nil, errors.New("tunerfixture: no stream source")
	}
	if len(cfg.Profiles) == 0 {
		cfg.Profiles = []Profile{ProfileH264, ProfileMPEG2}
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID = "1F1C0001"
	}
	if cfg.Account == "" {
		cfg.Account = "fixture-account"
	}
	if cfg.Password == "" {
		cfg.Password = "fixture-secret"
	}
	if cfg.GuideHours <= 0 {
		cfg.GuideHours = 12
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	s := &Server{cfg: cfg, log: log, faults: map[int]Fault{}}
	for i := 1; i <= cfg.Channels; i++ {
		s.channels = append(s.channels, Channel{
			Index:   i,
			Name:    fmt.Sprintf("FX %s %d", themes[(i-1)%len(themes)], i),
			Profile: cfg.Profiles[(i-1)%len(cfg.Profiles)],
		})
	}
	for i, f := range cfg.Faults {
		if i < 1 || i > cfg.Channels {
			return nil, fmt.Errorf("tunerfixture: a fault for channel %d, which the fixture does not have", i)
		}
		s.faults[i] = f
	}
	s.buildRoutes()
	s.hub = newHub(cfg.Source, log, cfg.MaxPlaylistEncoders)
	return s, nil
}

// Channels lists the fixture's channels.
func (s *Server) Channels() []Channel { return s.channels }

func (s *Server) channel(index int) (Channel, bool) {
	if index < 1 || index > len(s.channels) {
		return Channel{}, false
	}
	return s.channels[index-1], true
}

func (s *Server) fault(index int) Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.faults[index]
}

// SetFault replaces a channel's fault; the zero Fault clears it. It applies
// to the next tune.
func (s *Server) SetFault(index int, f Fault) error {
	if _, ok := s.channel(index); !ok {
		return fmt.Errorf("no channel %d", index)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if f == (Fault{}) {
		delete(s.faults, index)
	} else {
		s.faults[index] = f
	}
	return nil
}

// Drop cuts every stream of a channel now, as a device losing the signal
// does. It reports how many readers it cut.
func (s *Server) Drop(index int) int { return s.hub.cut(index) }

// Close stops every encoder.
func (s *Server) Close() { s.hub.closeAll() }

// large is the large document's shape at the fixture's now.
func (s *Server) large() Large {
	l := s.cfg.Large
	l.Start = s.cfg.Now()
	return l
}

// Handler serves the fixture's routes. It dispatches by itself rather than
// through a router: the route inventory refuses a router anywhere in the
// module outside the server's own listeners, and the fixture is not one.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.Method == http.MethodPost {
			switch path {
			case "/fixture/fault":
				s.serveSetFault(w, r)
			case "/fixture/drop":
				s.serveDrop(w, r)
			default:
				http.NotFound(w, r)
			}
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD, POST")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		switch {
		case path == "/discover.json":
			s.serveDiscover(w, r)
		case path == "/lineup.json":
			s.serveLineup(w, r)
		case path == "/lineup_status.json":
			s.serveLineupStatus(w, r)
		case path == "/playlist":
			s.servePlaylist(w, r)
		case path == "/guide":
			s.serveGuide(w, r)
		case path == "/large/playlist" && s.cfg.Large.Channels > 0:
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			_ = s.large().WritePlaylist(w)
		case path == "/large/guide" && s.cfg.Large.Channels > 0:
			w.Header().Set("Content-Type", "application/xml")
			_ = s.large().WriteGuide(w)
		case path == "/fixture/state":
			s.serveState(w, r)
		case strings.HasPrefix(path, "/auto/") && !strings.Contains(path[len("/auto/"):], "/"):
			s.serveTune(w, r, path[len("/auto/"):])
		case strings.HasPrefix(path, "/logo/") && !strings.Contains(path[len("/logo/"):], "/"):
			s.serveLogo(w, r, path[len("/logo/"):])
		case strings.HasPrefix(path, "/icon/") && !strings.Contains(path[len("/icon/"):], "/"):
			s.serveIcon(w, r, path[len("/icon/"):])
		default:
			// Every other address is a playlist stream address, or
			// nothing.
			s.servePlaylistStream(w, r)
		}
	})
}

// base is the fixture's origin as the client reached it, which is what its
// documents point back at.
func base(r *http.Request) string { return "http://" + r.Host }

func writeJSON(w http.ResponseWriter, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(append(body, '\n'))
}

// State is what /fixture/state answers.
type State struct {
	Channels     int   `json:"channels"`
	Tuners       int   `json:"tuners"`
	TunersInUse  int   `json:"tuners_in_use"`
	Tunes        int   `json:"tunes"`
	Refused      int   `json:"refused"`
	Encoders     []int `json:"encoders"`
	EncoderStart int   `json:"encoder_starts"`
	// LogoRequests counts the requests for logos and guide icons.
	LogoRequests int `json:"logo_requests"`
}

// State reports the tuners in use and the encoders running.
func (s *Server) State() State {
	s.mu.Lock()
	st := State{Channels: len(s.channels), Tuners: s.cfg.Tuners, TunersInUse: s.inUse, Tunes: s.tunes, Refused: s.refused, LogoRequests: s.logoRequests}
	s.mu.Unlock()
	st.Encoders, st.EncoderStart = s.hub.running()
	return st
}

func (s *Server) serveState(w http.ResponseWriter, _ *http.Request) { writeJSON(w, s.State()) }

// serveSetFault sets a channel's fault: channel=<n>&fault=<spec>, with an
// empty spec clearing it.
func (s *Server) serveSetFault(w http.ResponseWriter, r *http.Request) {
	index, err := strconv.Atoi(r.FormValue("channel"))
	if err != nil {
		http.Error(w, "channel=<number>", http.StatusBadRequest)
		return
	}
	f, err := ParseFault(r.FormValue("fault"))
	if err == nil {
		err = s.SetFault(index, f)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.log.InfoContext(r.Context(), "fault set", "channel", index, "fault", f.String())
	writeJSON(w, map[string]string{"channel": strconv.Itoa(index), "fault": f.String()})
}

// serveDrop cuts a channel's streams now: channel=<n>.
func (s *Server) serveDrop(w http.ResponseWriter, r *http.Request) {
	index, err := strconv.Atoi(r.FormValue("channel"))
	if _, ok := s.channel(index); err != nil || !ok {
		http.Error(w, "channel=<number of a channel>", http.StatusBadRequest)
		return
	}
	n := s.Drop(index)
	s.log.InfoContext(r.Context(), "streams dropped", "channel", index, "readers", n)
	writeJSON(w, map[string]int{"channel": index, "dropped": n})
}

// acquireTuner takes a tuner, or reports that every one is in use.
func (s *Server) acquireTuner() (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse >= s.cfg.Tuners {
		s.refused++
		return nil, false
	}
	s.inUse++
	s.tunes++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.inUse--
			s.mu.Unlock()
		})
	}, true
}

// stream serves a channel's stream to one client, applying its fault. An
// error status and a slow start come before the tuner is taken, as a device
// that cannot tune answers at once.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, ch Channel, tuner bool) {
	f := s.fault(ch.Index)
	ctx := r.Context()
	if f.StartDelay > 0 {
		t := time.NewTimer(f.StartDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
	if f.Status != 0 {
		s.log.InfoContext(ctx, "tune answered with a fault status", "channel", ch.Index, "status", f.Status)
		if says, ok := deviceErrors[f.Status]; ok {
			refuseTune(w, says)
			return
		}
		http.Error(w, http.StatusText(f.Status), f.Status)
		return
	}
	if r.Method == http.MethodHead {
		// The headers a tune would answer, without tuning.
		w.Header().Set("Content-Type", "video/mpeg")
		w.WriteHeader(http.StatusOK)
		return
	}
	if tuner {
		release, ok := s.acquireTuner()
		if !ok {
			s.log.InfoContext(ctx, "tune refused: every tuner is in use", "channel", ch.Index)
			refuseTune(w, deviceErrors[allTunersInUse])
			return
		}
		defer release()
	}
	rd, err := s.hub.subscribe(ch, !tuner)
	switch {
	case errors.Is(err, errPlaylistCap):
		s.log.InfoContext(ctx, "playlist stream refused: the playlist encoder cap is reached", "channel", ch.Index)
		http.Error(w, "too many streams", http.StatusServiceUnavailable)
		return
	case errors.Is(err, errClosed):
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	case err != nil:
		s.log.ErrorContext(ctx, "the channel's encoder did not start", "channel", ch.Index, "err", err)
		http.Error(w, "encoder failed", http.StatusInternalServerError)
		return
	}
	defer rd.leave()
	s.log.InfoContext(ctx, "stream opened", "channel", ch.Index, "tuner", tuner, "fault", f.String())
	defer s.log.InfoContext(ctx, "stream closed", "channel", ch.Index)

	w.Header().Set("Content-Type", "video/mpeg")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	var drop, stall <-chan time.Time
	if f.DropAfter > 0 {
		t := time.NewTimer(f.DropAfter)
		defer t.Stop()
		drop = t.C
	}
	if f.StallAfter > 0 {
		t := time.NewTimer(f.StallAfter)
		defer t.Stop()
		stall = t.C
	}
	chunks, done := rd.chunks, rd.done
	for {
		select {
		case <-ctx.Done():
			return
		case <-drop:
			s.log.InfoContext(ctx, "stream dropped by its fault", "channel", ch.Index)
			abort()
		case <-stall:
			// The connection stays open and nothing more comes, until
			// the client leaves or the drop, if there is one, cuts it.
			s.log.InfoContext(ctx, "stream stalled by its fault", "channel", ch.Index)
			rd.leave()
			stall, chunks, done = nil, nil, nil
		case <-done:
			// The encoder ended or the channel was dropped: the
			// connection is cut, not ended cleanly, as a device losing
			// the signal does.
			abort()
		case chunk := <-chunks:
			if _, err := w.Write(chunk); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

// abort cuts the client's connection without ending the response.
func abort() { panic(http.ErrAbortHandler) }
