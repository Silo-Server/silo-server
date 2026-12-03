package apibench

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// sample is one executed request.
type sample struct {
	worker    int
	identity  string
	seq       int64
	startedAt time.Time
	latency   time.Duration
	status    int
	raw       []byte
	requestID string
	err       error
	unsent    bool
	ok        bool
	failure   string // why a response counted as failed
	// missed: non-append captures of the request that took no value from
	// this response (the old value, if any, stays for later requests).
	missed []string
}

func (s sample) reason() string {
	switch {
	case s.err != nil:
		return s.err.Error()
	case s.failure != "":
		return fmt.Sprintf("status %d: %s", s.status, s.failure)
	}
	return fmt.Sprintf("status %d", s.status)
}

// exec sends one request as worker w. extra binds teardown_each's variable.
func (r *Runner) exec(ctx context.Context, w *worker, q *request, extra map[string]string) sample {
	w.seq++
	s := sample{worker: w.index, identity: w.identity.Name, seq: w.seq, startedAt: time.Now().UTC()}
	requestUUID := uuid.NewString()
	lookup := func(name string) (string, bool) {
		if v, ok := extra[name]; ok {
			return v, true
		}
		switch name {
		case varSeq:
			return strconv.FormatInt(s.seq, 10), true
		case varUUID:
			return requestUUID, true
		case varWorker:
			return strconv.Itoa(w.index), true
		case varRun:
			return r.runID, true
		case varIdentity:
			return w.identity.Name, true
		}
		if v, ok := w.slot.vars[name]; ok {
			return v, true
		}
		v, ok := w.identity.Vars[name]
		return v, ok
	}
	req, err := r.build(ctx, w.identity, q, lookup)
	if err != nil {
		s.err, s.unsent = err, true
		return s
	}
	start := time.Now()
	resp, err := r.Client.Do(req)
	if err != nil {
		s.latency, s.err = time.Since(start), err
		return s
	}
	s.raw, err = io.ReadAll(resp.Body)
	s.latency = time.Since(start)
	if closeErr := resp.Body.Close(); err == nil {
		err = closeErr
	}
	s.status, s.err = resp.StatusCode, err
	s.requestID = resp.Header.Get("X-Request-ID")
	if s.err != nil {
		return s
	}
	var doc any
	var docErr error
	parsed := false
	docFor := func() (any, error) {
		if !parsed {
			parsed = true
			doc, docErr = decodeJSON(s.raw)
		}
		return doc, docErr
	}
	s.ok, s.failure = q.expect.check(s.status, docFor)
	if !s.ok {
		return s
	}
	// missed lets after_each act only on what this response opened, not on
	// a value an earlier response left behind.
	if len(q.capture) == 0 {
		return s
	}
	missed := func(c Capture) {
		if !c.Append {
			s.missed = append(s.missed, c.Name)
		}
	}
	body, err := docFor()
	for _, c := range q.capture {
		if err != nil {
			missed(c)
			continue
		}
		if c.When != nil {
			if ok, _ := c.When.check(body); !ok {
				missed(c) // the old value stays for later requests
				continue
			}
		}
		v, found := lookupJSON(body, c.JSON)
		if !found || v == nil {
			missed(c)
			if !c.Append {
				delete(w.slot.vars, c.Name)
			}
			continue
		}
		if c.Append {
			w.slot.lists[c.Name] = append(w.slot.lists[c.Name], jsonString(v))
		} else {
			w.slot.vars[c.Name] = jsonString(v)
		}
	}
	return s
}

func (r *Runner) build(ctx context.Context, id *Identity, q *request, lookup func(string) (string, bool)) (*http.Request, error) {
	base := r.Plan.NativeBaseURL
	if q.surface == SurfaceJellycompat {
		if r.Plan.JellycompatBaseURL == "" {
			return nil, errors.New("jellycompat_base_url not configured")
		}
		base = r.Plan.JellycompatBaseURL
	}
	u, err := expandVars(q.url, lookup)
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if q.body != nil {
		b, err := expandVars(*q.body, lookup)
		if err != nil {
			return nil, err
		}
		rd = strings.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, q.method, base+u, rd)
	if err != nil {
		return nil, err
	}
	if q.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Credentials expand from the environment only, at load. One still naming
	// a ${VAR} fails the request rather than sending the placeholder, and is
	// never filled from request variables such as ${run}.
	for k, v := range id.authHeaders(q.surface) {
		if strings.Contains(v, "${") {
			return nil, fmt.Errorf("credential header %s names an unset variable", k)
		}
		req.Header.Set(k, v)
	}
	for _, hs := range []map[string]string{q.headers, id.Headers} {
		for k, v := range hs {
			v, err := expandVars(v, lookup)
			if err != nil {
				return nil, err
			}
			req.Header.Set(k, v)
		}
	}
	return req, nil
}

// authHeaders are the identity's credentials for a surface.
func (id *Identity) authHeaders(surface string) map[string]string {
	h := map[string]string{}
	if surface == SurfaceJellycompat {
		if id.EmbyToken != "" {
			h["X-Emby-Token"] = id.EmbyToken
		}
		return h
	}
	if id.Bearer != "" {
		h["Authorization"] = "Bearer " + id.Bearer
	}
	if id.ProfileID != "" {
		h["X-Profile-Id"] = id.ProfileID
	}
	return h
}

// check reports whether a response is ok: its status is listed (any 2xx by
// default) and every JSON check passes.
func (e *Expect) check(status int, doc func() (any, error)) (bool, string) {
	if e == nil || len(e.Status) == 0 {
		if status < 200 || status > 299 {
			return false, "status not 2xx"
		}
	} else {
		listed := false
		for _, st := range e.Status {
			listed = listed || st == status
		}
		if !listed {
			return false, fmt.Sprintf("status not in %v", e.Status)
		}
	}
	if e == nil {
		return true, ""
	}
	if len(e.JSON) == 0 {
		return true, ""
	}
	body, err := doc()
	if err != nil {
		return false, "response is not valid JSON: " + err.Error()
	}
	for _, c := range e.JSON {
		if ok, why := c.check(body); !ok {
			return false, why
		}
	}
	return true, ""
}

func (c *JSONCheck) path() string {
	if c.Path != "" {
		return c.Path
	}
	return c.JSON
}

func (c *JSONCheck) check(doc any) (bool, string) {
	v, found := lookupJSON(doc, c.path())
	switch {
	case !found:
		return false, fmt.Sprintf("json %q missing", c.path())
	case len(c.Equals) > 0 && !jsonEqual(v, c.Equals):
		return false, fmt.Sprintf("json %q is %s, want %s", c.path(), jsonString(v), string(c.Equals))
	case c.MinLen != nil && jsonLen(v) < *c.MinLen:
		return false, fmt.Sprintf("json %q has length %d, want at least %d", c.path(), jsonLen(v), *c.MinLen)
	}
	return true, ""
}
