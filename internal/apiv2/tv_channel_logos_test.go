package apiv2

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
)

type fakeChannelLogos struct {
	calls  int
	err    error
	panics bool
}

func (f *fakeChannelLogos) ServeLogo(w http.ResponseWriter, _ *http.Request) error {
	f.calls++
	if f.panics {
		panic("logo service fault")
	}
	if f.err != nil {
		return f.err
	}
	w.Header().Set("Content-Type", "image/webp")
	_, _ = w.Write([]byte("RIFF"))
	return nil
}

const testLogoPath = Prefix + "/tv/channel-logos/ch-1/0123456789abcdef0123456789abcdef?exp=1&sig=s"

// The logo service counts what costs it something against the client's
// address and says when one is over; the route answers 429 with
// Retry-After, and writes it to the log at info level with the address.
func TestChannelLogoRouteAnswersTheServiceRateLimit(t *testing.T) {
	buf := captureLogs(t)
	logos := &fakeChannelLogos{err: &channellogo.RateLimitedError{RetryAfter: 3 * time.Second}}
	rec := do(t, NewHandler(Dependencies{TVChannelLogos: func() TVChannelLogoService { return logos }}), http.MethodGet, testLogoPath, "", nil)
	requireProblem(t, rec, TypeRateLimited)
	if rec.Header().Get("Retry-After") != "3" {
		t.Errorf("Retry-After %q", rec.Header().Get("Retry-After"))
	}
	if !strings.Contains(buf.String(), `"level":"INFO","msg":"apiv2 request"`) {
		t.Errorf("a refusal for the budget is not in the log: %s", buf.String())
	}
}

// A guide page asks for dozens of logos at a time: each is counted, and a
// served one, or one missing or not fetched yet, writes no line to the log
// at the default level. A URL this server did not sign, a refusal for the
// budget and a server fault do.
func TestChannelLogoRequestsAreQuietInTheLog(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		panics bool
		logged bool
	}{
		{name: "served"},
		{name: "not found", err: channellogo.ErrNotFound},
		{name: "not ready", err: channellogo.ErrNotReady},
		{name: "bad signature", err: channellogo.ErrBadSignature, logged: true},
		{name: "rate limited", err: &channellogo.RateLimitedError{RetryAfter: time.Second}, logged: true},
		{name: "server fault", panics: true, logged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLogs(t)
			logos := &fakeChannelLogos{err: tc.err, panics: tc.panics}
			do(t, NewHandler(Dependencies{TVChannelLogos: func() TVChannelLogoService { return logos }}), http.MethodGet, testLogoPath, "", nil)
			if logos.calls != 1 {
				t.Fatalf("service asked %d times", logos.calls)
			}
			if got := strings.Contains(buf.String(), `"msg":"apiv2 request"`); got != tc.logged {
				t.Errorf("logged %v, want %v: %s", got, tc.logged, buf.String())
			}
		})
	}
}
