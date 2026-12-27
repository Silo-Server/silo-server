package startbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Server is a running Silo server, signed in to as an administrator.
type Server struct {
	Base    string
	client  *http.Client
	token   string
	profile string
	install string
	// holds is a server that holds the read of a session that is starting (TakesParts).
	holds bool
}

// errMaybeIn is a login that nobody can end, if there is one.
var errMaybeIn = errors.New("the server did not respond and may have left a login open")

// outlasting is for a request that opens something. Only the answer tells what there is to
// end, so a run that is stopped waits for it too, if not as long.
func outlasting(ctx context.Context) (context.Context, context.CancelFunc) {
	asking, cancel := context.WithCancel(context.WithoutCancel(ctx))
	unhook := context.AfterFunc(ctx, func() { time.AfterFunc(repeatIn, cancel) })
	return asking, func() { unhook(); cancel() }
}

// SignIn signs in to a server. The caller signs out again.
func SignIn(ctx context.Context, base, user, password string) (_ *Server, err error) {
	s := &Server{Base: strings.TrimSuffix(base, "/"), client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}}}
	var login struct {
		AccessToken string `json:"access_token"`
		Tokens      struct {
			AccessToken string `json:"access_token"`
		} `json:"tokens"`
	}
	asking, cancel := outlasting(ctx)
	defer cancel()
	if _, err := s.call(asking, http.MethodPost, "/auth/login", map[string]string{"username": user, "password": password}, "", &login); err != nil {
		if unanswered(err) {
			err = fmt.Errorf("%w: %w", errMaybeIn, err)
		}
		return nil, fmt.Errorf("signing in: %w", err)
	}
	if s.token = login.AccessToken; s.token == "" {
		s.token = login.Tokens.AccessToken
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.SignOut())
		}
	}()
	var profiles struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if _, err := s.call(ctx, http.MethodGet, "/profiles", nil, "", &profiles); err != nil {
		return nil, fmt.Errorf("reading profiles: %w", err)
	}
	if len(profiles.Items) == 0 {
		return nil, errors.New("the account has no profile")
	}
	s.profile = profiles.Items[0].ID
	var playback struct {
		InstallationID string `json:"installation_id"`
	}
	if _, err := s.call(ctx, http.MethodGet, "/playback/capabilities", nil, "", &playback); err != nil {
		return nil, fmt.Errorf("reading the installation: %w", err)
	}
	s.install = playback.InstallationID
	return s, nil
}

const signOutPath = "/auth/logout"

// answerIn is longer than any answer takes. A server that takes a connection and never
// answers would have the run wait for good.
const answerIn = 2 * time.Minute

// SignOut ends the login, which would last for weeks. It does so for a run that was
// stopped too.
func (s *Server) SignOut() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.call(ctx, http.MethodPost, signOutPath, nil, "", nil); err != nil {
		return fmt.Errorf("signing out: %w", err)
	}
	return nil
}

// withoutURL is what went wrong with a request, without the address the client
// puts in front: that of a playlist or a segment carries the session's grant,
// and errors are printed and kept.
func withoutURL(err error) error {
	if failed, ok := errors.AsType[*url.Error](err); ok {
		err = failed.Err
	}
	// net/http quotes the address of a redirect it can't read.
	if strings.Contains(err.Error(), "Location header") {
		return errors.New("redirected to an address that can't be read")
	}
	return err
}

// problemTypes is where the types of the API's problems are.
const problemTypes = "https://siloserver.org/docs/api/v2/problems/"

// refusal is an answer that is no success. silo is one that the API gave, and not
// something on the way to it, and wait how long it says to leave it alone.
type refusal struct {
	said   string
	status int
	silo   bool
	wait   time.Duration
}

func (r refusal) Error() string { return r.said }

// unanswered is the web app's isUnanswered: whether a request came to nothing on its
// way. The server may have done what it asked all the same.
func unanswered(err error) bool {
	no, ok := errors.AsType[refusal](err)
	if !ok {
		return true
	}
	passing := no.status < 400 || no.status >= 500 || no.status == http.StatusRequestTimeout || no.status == http.StatusTooManyRequests
	return passing && !no.silo
}

// refused is what the server says went wrong: the status, and the type and codes
// of its problem. The rest of the answer can repeat an address, with a token in it.
func refused(resp *http.Response, body []byte) error {
	var problem struct {
		Type   string `json:"type"`
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	said := fmt.Sprintf("status %d", resp.StatusCode)
	_ = json.Unmarshal(body, &problem)
	name, silo := strings.CutPrefix(problem.Type, problemTypes)
	if silo {
		said += " " + name
		for _, e := range problem.Errors {
			said += " " + e.Code
		}
	}
	wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	return refusal{said, resp.StatusCode, silo, time.Duration(wait) * time.Second}
}

func (s *Server) call(ctx context.Context, method, path string, body any, match string, into any) (etag string, err error) {
	var sent io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		sent = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, answerIn)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, s.Base+"/api/v2"+path, sent)
	if err != nil {
		return "", withoutURL(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	if s.profile != "" {
		req.Header.Set("X-Profile-Id", s.profile)
	}
	if match != "" {
		req.Header.Set("If-Match", match)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", withoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return "", err
	}
	if resp.Request.Method != method {
		// A redirect made it a GET of something else.
		return "", refusal{said: "redirected", status: http.StatusFound}
	}
	ok := resp.StatusCode/100 == 2
	if method == http.MethodDelete || path == signOutPath {
		// Silo ends a session and a login with this one, and a sign-in page has another.
		ok = resp.StatusCode == http.StatusNoContent
	}
	if !ok {
		return "", refused(resp, raw)
	}
	if into != nil {
		err = json.Unmarshal(raw, into)
	}
	return resp.Header.Get("ETag"), err
}

// Source is a source of the server's, as the bench adds it.
type Source struct {
	Name string
	// Kind is playlist or tuner, and Address what the administrator types. No
	// two sources have the same.
	Kind, Address string
	Limit         int
}

// AddSource adds a source, or takes the one of that name, has the server read
// it, and answers the ids of its channels by name. A channel of channels that
// is not among them is an error.
func (s *Server) AddSource(ctx context.Context, src Source, channels []Channel) (map[string]string, error) {
	// The server gives up on a source itself well before this.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	etag, err := s.call(ctx, http.MethodGet, "/admin/tv/settings", nil, "", nil)
	if err != nil {
		return nil, err
	}
	if _, err := s.call(ctx, http.MethodPatch, "/admin/tv/settings", map[string]bool{"enabled": true, "live_enabled": true}, etag, nil); err != nil {
		return nil, fmt.Errorf("turning live TV on: %w", err)
	}
	id, err := s.sourceID(ctx, src)
	if err != nil {
		return nil, err
	}
	if err := s.refresh(ctx, id); err != nil {
		return nil, fmt.Errorf("refreshing the source: %w", err)
	}
	lineup, err := s.lineup(ctx, id)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, ch := range channels {
		if lineup[ch.Name()] == "" {
			missing = append(missing, ch.Name())
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the server does not list %s", strings.Join(missing, ", "))
	}
	return lineup, nil
}

// sourceID finds the source or adds it. The server doesn't tell a source's
// address, only which source has one. So an address is given to one source
// only, and a source that is there already is taken when it has this one.
func (s *Server) sourceID(ctx context.Context, src Source) (string, error) {
	var have struct {
		Items []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Kind  string `json:"kind"`
			Limit int    `json:"stream_limit"`
		} `json:"items"`
	}
	if _, err := s.call(ctx, http.MethodGet, "/admin/tv/sources", nil, "", &have); err != nil {
		return "", err
	}
	var at struct {
		ID string `json:"id"`
	}
	if _, err := s.call(ctx, http.MethodPost, "/admin/tv/sources/lookup", map[string]string{"url": src.Address}, "", &at); err != nil {
		return "", fmt.Errorf("looking the address up: %w", err)
	}
	limit := max(src.Limit, 1)
	for _, item := range have.Items {
		named, there := item.Name == src.Name, item.ID == at.ID
		alike := item.Kind == src.Kind && (src.Kind == "tuner" || item.Limit == limit)
		switch {
		case named && there && alike:
			return item.ID, nil
		case named:
			return "", errors.New("the server has a source of this name with a different address, kind, or stream limit: remove it, or use a fresh server")
		case there:
			return "", fmt.Errorf("the server has this address as %q: remove that source, or use a fresh server", item.Name)
		}
	}
	body := map[string]any{"kind": src.Kind, "name": src.Name, "enabled": true, "new_channels": "on"}
	if src.Kind == "tuner" {
		body["tuner"] = map[string]any{"base_url": src.Address}
	} else {
		body["playlist"] = map[string]any{"url": src.Address, "allow_private": true}
		body["stream_limit"] = limit
	}
	var made struct {
		ID string `json:"id"`
	}
	if _, err := s.call(ctx, http.MethodPost, "/admin/tv/sources", body, "", &made); err != nil {
		return "", fmt.Errorf("adding the source: %w", err)
	}
	return made.ID, nil
}

// refresh has the server read a source again, and waits until it has.
func (s *Server) refresh(ctx context.Context, id string) error {
	var job struct {
		ID       string `json:"id"`
		Terminal bool   `json:"terminal"`
		Failure  string `json:"failure"`
		// Held is there when the job ended well and changed nothing: too many of
		// the source's channels would have gone.
		Held *struct {
			Code string `json:"code"`
		} `json:"held"`
	}
	_, err := s.call(ctx, http.MethodPost, "/admin/tv/sources/"+id+"/refresh", nil, "", &job)
	for err == nil && !job.Terminal {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		_, err = s.call(ctx, http.MethodGet, "/admin/tv/jobs/"+job.ID, nil, "", &job)
	}
	switch {
	case err != nil:
		return err
	case job.Failure != "":
		return errors.New(job.Failure)
	case job.Held != nil:
		return fmt.Errorf("the server held the refresh (%s) and kept the earlier run's channels: remove the bench sources or use a fresh server", job.Held.Code)
	}
	return nil
}

// lineup is the ids of the channels a source has on, by name.
func (s *Server) lineup(ctx context.Context, source string) (map[string]string, error) {
	out := map[string]string{}
	for cursor := ""; ; {
		var page struct {
			Items []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"items"`
			Page struct {
				NextCursor string `json:"next_cursor"`
			} `json:"page"`
		}
		path := "/admin/tv/channels?kind=live&available=true&listed=true&limit=200&source_id=" + url.QueryEscape(source)
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		if _, err := s.call(ctx, http.MethodGet, path, nil, "", &page); err != nil {
			return nil, err
		}
		for _, ch := range page.Items {
			out[ch.Name] = ch.ID
		}
		if cursor = page.Page.NextCursor; cursor == "" {
			return out, nil
		}
	}
}

// session is a live session as the player reads it.
type session struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	State     string `json:"state"`
	EndReason string `json:"end_reason"`
	MasterURL string `json:"master_url"`
	Refusal   *struct {
		Type string `json:"type"`
		Code string `json:"code"`
	} `json:"refusal"`
	Playback struct {
		Video struct {
			Codec string `json:"codec"`
		} `json:"video"`
	} `json:"playback"`
}

// of reports whether it is one that a start of channel is answered with.
func (s session) of(channel string) bool {
	switch s.State {
	case "starting", "ended":
	case "ready", "reconnecting":
		if s.MasterURL == "" {
			return false
		}
	default:
		return false
	}
	return s.ID != "" && s.ChannelID == channel
}

// Takes is what a player takes beyond H.264.
type Takes struct {
	HEVC   bool
	Ranges []string
	// Parts is a player that begins on a fraction of a second.
	Parts bool
}

// Seat is a player that goes from channel to channel: each start replaces the
// session of the one before.
type Seat struct{ player, session string }

// The web app's START_DEADLINE_MS and REPEAT_DEADLINE_MS: how long the answer to a start
// is waited for, and to one that is repeated.
const (
	startIn  = 35 * time.Second
	repeatIn = 10 * time.Second
)

// reconnect is the first of the web app's RECONNECT_MS, the waits before it repeats a
// start. It goes on for ten minutes.
var reconnect = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

// errNoSession is an answer that should be a session and is something else.
var errNoSession = errors.New("no session returned")

// errUnanswered is a start of which nobody knows whether it made a session.
var errUnanswered = errors.New("the server did not respond to a start request and may have opened a session")

// start asks for a session, again with the same attempt when no answer comes: the
// server answers what the first one made.
func (s *Server) start(ctx context.Context, channel string, seat Seat, takes Takes) (session, error) {
	capabilities := map[string]any{}
	if takes.HEVC {
		capabilities["video_codecs"] = []string{"hevc"}
		capabilities["dynamic_ranges"] = takes.Ranges
	}
	if takes.Parts {
		capabilities["quick_start"] = true
	}
	body := map[string]any{"installation_id": s.install, "player_instance_id": seat.player, "attempt_id": newID(), "client_capabilities": capabilities}
	if seat.session != "" {
		body["replace_session_id"] = seat.session
	}
	asking, cancel := outlasting(ctx)
	defer cancel()
	limit := startIn
	for try := 0; ; try++ {
		var out session
		within, done := context.WithTimeout(asking, limit)
		_, err := s.call(within, http.MethodPost, "/tv/channels/"+channel+"/session", body, "", &out)
		done()
		if err == nil && !out.of(channel) {
			err = errNoSession
		}
		// A repeat that is refused says nothing of what the first one made.
		if err == nil || try == 0 && !unanswered(err) {
			return out, err
		}
		if try == len(reconnect) || asking.Err() != nil {
			return session{}, fmt.Errorf("%w: %w", errUnanswered, err)
		}
		limit = repeatIn
		told, _ := errors.AsType[refusal](err)
		select {
		case <-asking.Done():
		case <-time.After(max(reconnect[try], told.wait)):
		}
	}
}

// read is a session as it is now, or once there is something to tell when the server
// is to hold the answer for wait seconds.
func (s *Server) read(ctx context.Context, id string, wait int) (session, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(wait)*time.Second+firstByteIn)
	defer cancel()
	path := "/tv/sessions/" + id
	if wait > 0 {
		path += "?wait_seconds=" + strconv.Itoa(wait)
	}
	var out session
	_, err := s.call(ctx, http.MethodGet, path, nil, "", &out)
	if err == nil && out.ID != id {
		err = errNoSession
	}
	return out, err
}

// TakesParts reports whether the server starts a player on a fraction of a second. One
// that does holds the read of a session that is starting too, for any player, and is
// taken for it from then on.
func (s *Server) TakesParts(ctx context.Context) (bool, error) {
	var out struct {
		QuickStart bool `json:"live_quick_start"`
	}
	_, err := s.call(ctx, http.MethodGet, "/tv/capabilities", nil, "", &out)
	s.holds = out.QuickStart
	return s.holds, err
}

// stop ends a session. It fails when the session isn't known to be over: its
// channel can still be open then, and the next start of it would not be cold.
func (s *Server) stop(id string) error {
	if id == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := retrying(ctx, always, func() error {
		_, err := s.call(ctx, http.MethodDelete, "/tv/sessions/"+id, nil, "", nil)
		return err
	})
	if err != nil {
		return fmt.Errorf("the server did not end a session: %w", err)
	}
	return nil
}

// firstByteIn and wholeIn are how long the web app's hls.js waits for an answer to
// begin, and for all of it.
const (
	firstByteIn = 10 * time.Second
	wholeIn     = 20 * time.Second
)

// errLate is an answer that took longer.
var errLate = errors.New("timed out")

// fetch reads one delivery address whole.
func (s *Server) fetch(ctx context.Context, address string) (body []byte, code int, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	late := time.AfterFunc(firstByteIn, func() { cancel(errLate) })
	defer late.Stop()
	defer func() {
		if err != nil && errors.Is(context.Cause(ctx), errLate) {
			err = errLate
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, 0, withoutURL(err)
	}
	asked := time.Now()
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, withoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	late.Reset(wholeIn - time.Since(asked))
	body, err = io.ReadAll(resp.Body)
	return body, resp.StatusCode, err
}
