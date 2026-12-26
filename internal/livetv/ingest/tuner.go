package ingest

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Tuner is the tuner source's adapter: a network tuner that answers the
// discovery documents discover.json and lineup.json and serves a channel as
// a transport stream over HTTP. It may reach private addresses, always, and
// reaches one host only: the device's own host, on any port. A lineup entry
// whose address is on another host is rejected (other_host), and an open of
// one is refused, so a device cannot point the server elsewhere.
type Tuner struct {
	clients     *clientPool
	openTimeout time.Duration
}

var _ livetv.Adapter = (*Tuner)(nil)

func NewTuner() *Tuner { return &Tuner{clients: newClientPool(), openTimeout: OpenTimeout} }

func (a *Tuner) Kind() tv.SourceKind { return tv.SourceKindTuner }

// tunerPolicy is a tuner's: a device on the server's network, and that
// device only. A tuner on this server is held to the configured port.
func tunerPolicy(base *url.URL) livetv.AddressPolicy {
	return livetv.AddressPolicy{AllowPrivate: true, DeviceHost: base.Hostname()}.ForSource(base)
}

// deviceAddrs are the device's addresses: the one its base names, when that
// is an address literal (so another spelling of it matches), or what its
// name resolves to (a lineup lists address literals even where an
// administrator typed the device's name). A name that does not resolve now
// is ErrUpstreamUnavailable, a failure to try again, not a refused address.
func deviceAddrs(ctx context.Context, base *url.URL) ([]netip.Addr, error) {
	if literal, err := netip.ParseAddr(base.Hostname()); err == nil {
		return []netip.Addr{literal}, nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", base.Hostname())
	if err != nil || len(addrs) == 0 {
		return nil, livetv.ErrUpstreamUnavailable
	}
	return addrs, nil
}

// tunerDiscovery is the device's discover.json, as far as it is read.
type tunerDiscovery struct {
	DeviceID    string `json:"DeviceID"`
	ModelNumber string `json:"ModelNumber"`
	TunerCount  int    `json:"TunerCount"`
	LineupURL   string `json:"LineupURL"`
}

// tunerChannel is one entry of the device's lineup.json.
type tunerChannel struct {
	GuideNumber string `json:"GuideNumber"`
	GuideName   string `json:"GuideName"`
	URL         string `json:"URL"`
	VideoCodec  string `json:"VideoCodec"`
	AudioCodec  string `json:"AudioCodec"`
	DRM         int    `json:"DRM"`
}

// Keep a virtual tuner's directory prefix, including escaped profile names.
// Query parameters and fragments do not belong to the discovery documents.
func tunerBase(config livetv.SourceConfig) (*url.URL, error) {
	if config.Tuner == nil {
		return nil, livetv.ErrInvalid
	}
	u, err := parseAddress(config.Tuner.BaseURL)
	if err != nil {
		return nil, err
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}, nil
}

func (a *Tuner) readJSON(ctx context.Context, client *http.Client, u *url.URL, into any) error {
	resp, err := get(ctx, client, u, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// The whole document, within the bound: one that parses and runs on
	// past the bound is too large all the same.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTunerDocumentBytes+1))
	if err != nil {
		return documentFailure(err)
	}
	if len(body) > maxTunerDocumentBytes {
		return ErrTooLarge
	}
	if json.Unmarshal(body, into) != nil {
		return livetv.ErrUnsupportedSource
	}
	return nil
}

// discover reads the device's discovery document.
func (a *Tuner) discover(ctx context.Context, client *http.Client, base *url.URL) (tunerDiscovery, error) {
	var d tunerDiscovery
	err := a.readJSON(ctx, client, base.JoinPath("discover.json"), &d)
	d.DeviceID = cutBytes(strings.TrimSpace(validText(d.DeviceID)), 64)
	d.ModelNumber = cutBytes(strings.TrimSpace(validText(d.ModelNumber)), 64)
	return d, err
}

// Lineup reads the device's lineup. It never opens a stream. The lineup is
// read from the device's own lineup address when that is on its host, and
// from lineup.json beside discover.json otherwise.
func (a *Tuner) Lineup(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig) (livetv.Lineup, error) {
	_, lineup, err := a.read(ctx, ref, config)
	return lineup, err
}

// read reads the device's discovery document, then its lineup.
func (a *Tuner) read(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig) (tunerDiscovery, livetv.Lineup, error) {
	base, err := tunerBase(config)
	if err != nil {
		return tunerDiscovery{}, livetv.Lineup{}, err
	}
	c, draft := a.clients.get(ref, tunerPolicy(base))
	if draft {
		defer c.closeIdle()
	}
	addrs, err := deviceAddrs(ctx, base)
	if err != nil {
		return tunerDiscovery{}, livetv.Lineup{}, err
	}
	device, err := a.discover(ctx, c.document, base)
	if err != nil {
		return device, livetv.Lineup{}, err
	}
	lineupURL := base.JoinPath("lineup.json")
	if named, err := url.Parse(device.LineupURL); err == nil && device.LineupURL != "" && livetv.SameDevice(base, named, addrs...) && livetv.CheckURL(named) == nil {
		lineupURL = named
	}
	var entries []tunerChannel
	if err := a.readJSON(ctx, c.document, lineupURL, &entries); err != nil {
		return device, livetv.Lineup{}, err
	}
	lineup := tunerLineup(base, entries, addrs)
	lineup.DeviceID, lineup.Capacity = device.DeviceID, max(device.TunerCount, 0)
	if len(lineup.Channels) == 0 {
		return device, lineup, ErrNoChannels
	}
	return device, lineup, nil
}

// tunerLineup keys a device's lineup by guide number and holds every entry
// to the device's host.
func tunerLineup(base *url.URL, entries []tunerChannel, addrs []netip.Addr) livetv.Lineup {
	lineup := livetv.Lineup{Rejected: map[livetv.RejectReason]int{}}
	seen := map[string]bool{}
	for _, e := range entries {
		number := strings.TrimSpace(validText(e.GuideNumber))
		name := strings.TrimSpace(validText(e.GuideName))
		if name == "" {
			name = number
		}
		address, err := url.Parse(strings.TrimSpace(e.URL))
		switch {
		case strings.TrimSpace(e.URL) == "":
			lineup.Rejected[livetv.RejectNoAddress]++
			continue
		case err != nil || livetv.CheckURL(address) != nil:
			lineup.Rejected[livetv.RejectScheme]++
			continue
		case !livetv.SameDevice(base, address, addrs...):
			lineup.Rejected[livetv.RejectOtherHost]++
			continue
		case number == "":
			// The device names its channels by guide number: an entry
			// without one has no identity.
			lineup.Rejected[livetv.RejectNoName]++
			continue
		}
		key := livetv.BoundKey(number)
		if seen[key] {
			lineup.Rejected[livetv.RejectDuplicate]++
			continue
		}
		seen[key] = true
		channel := livetv.LineupChannel{
			Key: key, KeyMethod: livetv.KeyTuner, GuideID: cutBytes(number, livetv.MaxImportedGuideIDLen),
			Name: cutRunes(name, livetv.MaxImportedNameRunes), Number: cutRunes(number, livetv.MaxImportedNumberRunes),
			Locator:    livetv.NewSecret(address.String()),
			VideoCodec: tunerCodec(e.VideoCodec), AudioCodec: tunerCodec(e.AudioCodec),
		}
		if e.DRM == 1 || channel.AudioCodec == codecAC4 {
			channel.Unsupported = "unsupported_source"
		}
		lineup.Channels = append(lineup.Channels, channel)
	}
	return lineup
}

// tunerCodec names a lineup's codec as FFmpeg does.
func tunerCodec(name string) string {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "MPEG2":
		return codecMPEG2
	case "H264", "AVC":
		return codecH264
	case "HEVC", "H265":
		return codecHEVC
	case "AC3":
		return codecAC3
	case "EAC3":
		return codecEAC3
	case "AC4":
		return codecAC4
	case "AAC":
		return codecAAC
	case "MPEG":
		return codecMP2
	}
	return ""
}

func cutRunes(s string, limit int) string {
	if len([]rune(s)) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}

// Test reads the device's discovery document and lineup.
func (a *Tuner) Test(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig) (livetv.TestResult, error) {
	device, lineup, err := a.read(ctx, ref, config)
	if err == livetv.ErrInvalid { //nolint:errorlint // the sentinel is returned unwrapped
		return livetv.TestResult{}, err
	}
	result := livetv.TestResult{OK: err == nil, Channels: len(lineup.Channels), Capacity: max(device.TunerCount, 0),
		Rejected: lineup.Rejected, DeviceID: device.DeviceID, Model: device.ModelNumber}
	if err != nil {
		result.Failure = FailureCode(err)
		return result, nil
	}
	base, err := tunerBase(config)
	if err != nil {
		return livetv.TestResult{}, err
	}
	return withStreamCheck(ctx, result, tunerPolicy(base), lineup.Channels)
}

// tunerError is statusError for a device, which answers 503 for more than one
// thing and says which in a header of its own: a channel it cannot tune, has
// no signal for or may not send is that channel's failure. Any other 503, one
// with no such header included, is a device with no tuner free.
func tunerError(resp *http.Response) error {
	if resp.StatusCode != http.StatusServiceUnavailable {
		return statusError(resp)
	}
	switch code, _, _ := strings.Cut(resp.Header.Get("X-HDHomeRun-Error"), " "); code {
	case "806", "807", "811": // tune failed, no video data, content protection required
		return livetv.ErrStreamUnreadable
	}
	return &livetv.LimitError{Scope: livetv.LimitSource}
}

// Open tunes one channel (tunerError says what a refusal is).
func (a *Tuner) Open(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig, locator livetv.Secret) (livetv.Stream, error) {
	base, err := tunerBase(config)
	if err != nil {
		return nil, err
	}
	u, err := parseAddress(locator)
	if err != nil {
		return nil, err
	}
	addrs, err := deviceAddrs(ctx, base)
	if err != nil {
		return nil, err
	}
	if !livetv.SameDevice(base, u, addrs...) {
		return nil, livetv.ErrBlockedAddress
	}
	c, _ := a.clients.get(ref, tunerPolicy(base))
	return openStream(ctx, c.stream, func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	}, a.openTimeout, tunerError, nil)
}

func (a *Tuner) Forget(ref livetv.SourceRef) { a.clients.forget(ref) }
