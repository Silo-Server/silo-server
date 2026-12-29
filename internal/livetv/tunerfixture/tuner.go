package tunerfixture

import (
	"net/http"
	"strconv"
	"strings"
)

// discovery is the device's discover.json.
type discovery struct {
	FriendlyName    string `json:"FriendlyName"`
	ModelNumber     string `json:"ModelNumber"`
	FirmwareName    string `json:"FirmwareName"`
	FirmwareVersion string `json:"FirmwareVersion"`
	DeviceID        string `json:"DeviceID"`
	DeviceAuth      string `json:"DeviceAuth"`
	BaseURL         string `json:"BaseURL"`
	LineupURL       string `json:"LineupURL"`
	TunerCount      int    `json:"TunerCount"`
}

// lineupEntry is one entry of the device's lineup.json.
type lineupEntry struct {
	GuideNumber string `json:"GuideNumber"`
	GuideName   string `json:"GuideName"`
	VideoCodec  string `json:"VideoCodec,omitempty"`
	AudioCodec  string `json:"AudioCodec,omitempty"`
	HD          int    `json:"HD,omitempty"`
	DRM         int    `json:"DRM,omitempty"`
	URL         string `json:"URL"`
}

// Model is the fixture's model number, which the server shows.
const Model = "SILO-FIXTURE"

func (s *Server) serveDiscover(w http.ResponseWriter, r *http.Request) {
	b := base(r)
	writeJSON(w, discovery{
		FriendlyName: "Silo Test Tuner", ModelNumber: Model, FirmwareName: "tv-tuner-fixture", FirmwareVersion: "1",
		DeviceID: s.cfg.DeviceID, BaseURL: b, LineupURL: b + "/lineup.json", TunerCount: s.cfg.Tuners,
	})
}

// lineup is the device's lineup: every channel, then the copy-protected
// ones, whose address answers 403 as a device's does.
func (s *Server) lineup(b string) []lineupEntry {
	out := make([]lineupEntry, 0, len(s.channels)+s.cfg.DRMChannels)
	for _, ch := range s.channels {
		video, audio := ch.Profile.codecs()
		hd := 0
		if ch.Profile != ProfileFile {
			hd = 1
		}
		out = append(out, lineupEntry{
			GuideNumber: ch.GuideNumber(), GuideName: ch.Name, VideoCodec: video, AudioCodec: audio, HD: hd,
			URL: b + "/auto/v" + ch.GuideNumber(),
		})
	}
	for i := 1; i <= s.cfg.DRMChannels; i++ {
		number := strconv.Itoa(len(s.channels)+i) + ".1"
		out = append(out, lineupEntry{GuideNumber: number, GuideName: "FX Protected " + strconv.Itoa(i), VideoCodec: "MPEG2",
			AudioCodec: "AC3", HD: 1, DRM: 1, URL: b + "/auto/v" + number})
	}
	return out
}

func (s *Server) serveLineup(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.lineup(base(r))) }

func (s *Server) serveLineupStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"ScanInProgress": 0, "ScanPossible": 1, "Source": "Antenna", "SourceList": []string{"Antenna"}})
}

// serveTune tunes /auto/v<index>.1 on a tuner.
func (s *Server) serveTune(w http.ResponseWriter, r *http.Request, name string) {
	number, ok := strings.CutPrefix(name, "v")
	index, err := strconv.Atoi(strings.TrimSuffix(number, ".1"))
	if !ok || err != nil || !strings.HasSuffix(number, ".1") {
		http.NotFound(w, r)
		return
	}
	ch, ok := s.channel(index)
	if !ok {
		if index > len(s.channels) && index <= len(s.channels)+s.cfg.DRMChannels {
			http.Error(w, "copy protected", http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
		return
	}
	s.stream(w, r, ch, true)
}
