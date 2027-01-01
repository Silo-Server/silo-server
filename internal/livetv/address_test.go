package livetv

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
)

// TestSameAddress pins which spellings of a web address are one address, and
// that another account at the same host is another.
func TestSameAddress(t *testing.T) {
	const address = "http://lists.example/get.php?username=u&password=p"
	for other, want := range map[string]bool{
		address: true,
		" HTTP://LISTS.example:80/get.php?password=p&username=u#top ": true,
		"https://lists.example/get.php?username=u&password=p":         false,
		"http://lists.example/get.php?username=u&password=P":          false,
		"http://lists.example/get.php":                                false,
		"http://lists.example:8080/get.php?username=u&password=p":     false,
		"": false,
	} {
		if got := SameAddress(NewSecret(address), NewSecret(other)); got != want {
			t.Errorf("SameAddress(%q) = %v, want %v", other, got, want)
		}
	}
	if SameAddress(NewSecret(""), NewSecret("")) {
		t.Error("no address is the same as no address")
	}
}

// TestAddressOriginShowsNoAccount pins what of an address is shown back:
// where it is, and nothing that can hold an account.
func TestAddressOriginShowsNoAccount(t *testing.T) {
	for address, want := range map[string]string{
		"https://lists.example/get.php?username=u&password=p": "https://lists.example",
		"http://lists.example:8080/u/p/list.m3u#x":            "http://lists.example:8080",
		"http://u:p@lists.example/list":                       "http://lists.example",
		"http://192.168.1.9":                                  "http://192.168.1.9",
		"lists/home.m3u":                                      "",
		"":                                                    "",
	} {
		if got := AddressOrigin(NewSecret(address)); got != want {
			t.Errorf("AddressOrigin(%q) = %q, want %q", address, got, want)
		}
	}
}

// TestAddressPolicy pins which addresses a source may reach: never the
// server itself, loopback, link-local or metadata; a private network only
// when allowed; a public address always.
func TestAddressPolicy(t *testing.T) {
	own := []netip.Addr{netip.MustParseAddr("192.168.1.20"), netip.MustParseAddr("203.0.114.9")}
	for addr, want := range map[string][2]bool{ // {public-only source, allow-private source}
		"93.184.216.34":        {true, true},
		"2606:2800:220:1::1":   {true, true},
		"192.168.1.50":         {false, true},
		"10.0.0.7":             {false, true},
		"172.20.3.4":           {false, true},
		"100.64.0.1":           {false, true},
		"fd12:3456::1":         {false, true},
		"192.168.1.20":         {false, false}, // the server's own address
		"203.0.114.9":          {false, false}, // the server's own public address
		"127.0.0.1":            {false, false},
		"::1":                  {false, false},
		"::ffff:127.0.0.1":     {false, false},
		"::ffff:192.168.1.20":  {false, false},
		"169.254.169.254":      {false, false}, // metadata
		"169.254.10.1":         {false, false},
		"fe80::1%eth0":         {false, false},
		"0.0.0.0":              {false, false},
		"224.0.0.251":          {false, false},
		"255.255.255.255":      {false, false},
		"192.0.2.10":           {false, false},
		"240.0.0.1":            {false, false},
		"64:ff9b::7f00:1":      {false, false}, // NAT64 of loopback
		"64:ff9b::5db8:d822":   {true, true},   // NAT64 of a public address
		"64:ff9b::a00:7":       {false, true},  // NAT64 of a private address
		"64:ff9b::a9fe:a9fe":   {false, false}, // NAT64 of the metadata address
		"64:ff9b:1::5db8:d822": {false, false}, // local-use NAT64
		"fd00:ec2::254":        {false, false}, // metadata over IPv6
		"fd20:ce::254":         {false, false}, // another provider's
		"100.100.100.200":      {false, false}, // metadata in the carrier range
		"168.63.129.16":        {false, false}, // platform address in public space
		"::7f00:1":             {false, false}, // IPv4-compatible loopback
		"::ffff:0:7f00:1":      {false, false}, // IPv4-translated loopback
		"::a00:7":              {false, true},
		"::ffff:0:c0a8:114":    {false, false}, // IPv4-translated own address
		"2002:7f00:1::1":       {false, false}, // 6to4 of loopback
		"2002:a9fe:a9fe::1":    {false, false}, // 6to4 of the metadata address
		"2002:5db8:d822::1":    {true, true},   // 6to4 of a public address
		"2002:c0a8:132::1":     {false, true},  // 6to4 of a private address
		"2001:0:5db8:d822::1":  {false, false}, // Teredo
		"fec0::1":              {false, true},  // site-local
		"::ffff:10.0.0.7":      {false, true},
		"::ffff:93.184.216.34": {true, true},
	} {
		parsed := netip.MustParseAddr(addr)
		if got := (AddressPolicy{}).Allows(parsed, own); got != want[0] {
			t.Errorf("a public-only source reaching %s: %t, want %t", addr, got, want[0])
		}
		if got := (AddressPolicy{AllowPrivate: true}).Allows(parsed, own); got != want[1] {
			t.Errorf("an allow-private source reaching %s: %t, want %t", addr, got, want[1])
		}
	}
	for raw, ok := range map[string]bool{
		"http://stream.example.test/a.ts": true, "https://stream.example.test:8443/a": true,
		"ftp://stream.example.test/a": false, "file:///etc/passwd": false, "http:///a": false,
		"http://user:pass@stream.example.test/a": false, "rtsp://stream.example.test/a": false,
	} {
		u, _ := url.Parse(raw)
		if err := CheckURL(u); (err == nil) != ok {
			t.Errorf("CheckURL(%s scheme) = %v, want allowed %t", u.Scheme, err, ok)
		}
	}
}

// A server using host networking shares the playlist service's interface.
// Only an administrator's explicit endpoint can admit a local connection.
func TestSameHostSourceValidation(t *testing.T) {
	for _, addr := range OwnAddresses() {
		if !addr.IsGlobalUnicast() || !(AddressPolicy{AllowPrivate: true}).Allows(addr, nil) {
			continue
		}
		for _, tc := range []struct {
			port             string
			private, allowed bool
		}{
			{"9191", true, true}, {"9191", false, false}, {"", true, false},
			{"8080", true, false}, {"08080", true, false}, {"8096", true, false}, {"13378", true, false},
			{"5432", true, false}, {"6379", true, false},
		} {
			host := net.JoinHostPort(addr.String(), tc.port)
			if tc.port == "" {
				host = strings.TrimSuffix(host, ":")
			}
			location := Location{URL: NewSecret("http://" + host + "/output/m3u")}
			err := ValidateLocation("playlist.", location, nil, tc.private)
			if (err == nil) != tc.allowed {
				t.Errorf("port %q, private %t: %v, want allowed %t", tc.port, tc.private, err, tc.allowed)
			}
		}
		return
	}
	t.Skip("requires a non-loopback network interface")
}

// TestGuardedClient pins the client: it refuses a loopback address even for
// a source that allows private ones, reaches what the policy allows, checks
// the address of every redirect again, and its errors carry no address.
func TestGuardedClient(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "document") }))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("to"), http.StatusFound)
	}))
	defer redirector.Close()

	for name, policy := range map[string]AddressPolicy{"public only": {}, "private allowed": {AllowPrivate: true}} {
		err := fetch(GuardedClient(policy, 5*time.Second), target.URL)
		if !errors.Is(err, ErrBlockedAddress) || !errors.Is(RequestFailure(err), ErrUpstreamDenied) {
			t.Errorf("%s: a request to a loopback address: %v, want it refused", name, err)
		}
		if failure := RequestFailure(err); strings.Contains(failure.Error(), "127.0.0.1") || strings.Contains(failure.Error(), target.URL) {
			t.Errorf("%s: the failure names the address: %v", name, failure)
		}
	}

	// With loopback allowed for the test, the client works, and a redirect
	// is followed only to an address and a scheme the rule allows.
	local := GuardedClient(AddressPolicy{allowLoopback: true}, 5*time.Second)
	res, err := local.Get(redirector.URL + "/?to=" + url.QueryEscape(target.URL))
	if err != nil {
		t.Fatalf("a redirect to an allowed address: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if string(body) != "document" {
		t.Errorf("read %q through the redirect", body)
	}
	for name, to := range map[string]string{
		"a file":          "file:///etc/hostname",
		"credentials":     "http://user:pass@127.0.0.1/",
		"another scheme":  "gopher://127.0.0.1/",
		"link-local":      "http://169.254.169.254/latest/meta-data/",
		"a private range": "http://10.255.255.1/",
	} {
		short := GuardedClient(AddressPolicy{allowLoopback: true}, 2*time.Second)
		if err := fetch(short, redirector.URL+"/?to="+url.QueryEscape(to)); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("a redirect to %s: %v, want it refused", name, err)
		}
	}
	loop := httptest.NewServer(nil)
	defer loop.Close()
	loop.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, loop.URL, http.StatusFound) })
	if err := fetch(local, loop.URL); !errors.Is(err, ErrUpstreamUnavailable) || errors.Is(err, ErrBlockedAddress) {
		t.Errorf("a redirect loop: %v, want a source that cannot be reached", err)
	}
}

// TestOpenImportFile pins the one way a document is read from disk: a file
// inside the import directory opens, and nothing outside it does, whether
// named by "..", by an absolute path or through a symbolic link.
func TestOpenImportFile(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "import")
	outside := filepath.Join(base, "outside.txt")
	for path, content := range map[string]string{
		filepath.Join(dir, "channels.txt"):           "playlist",
		filepath.Join(dir, "guide", "guide.xml"):     "guide",
		outside:                                      "secret",
		filepath.Join(base, "elsewhere", "file.txt"): "secret",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"link-out.txt": outside, "dir-out": filepath.Join(base, "elsewhere"), "link-in.txt": "channels.txt", "link-up.txt": "../outside.txt",
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{"channels.txt": "playlist", "guide/guide.xml": "guide", "./guide/../channels.txt": "playlist", "link-in.txt": "playlist"} {
		file, err := OpenImportFile(t.Context(), dir, path)
		if err != nil {
			t.Errorf("%s: %v, want it opened", path, err)
			continue
		}
		got, _ := io.ReadAll(file)
		_ = file.Close()
		if string(got) != want {
			t.Errorf("%s read %q, want %q", path, got, want)
		}
	}
	for _, path := range []string{
		"../outside.txt", "guide/../../outside.txt", outside, "/etc/hostname", "link-out.txt", "link-up.txt", "dir-out/file.txt",
		"missing.txt", "guide", "", "  ", "channels.txt\x00.xml",
	} {
		if file, err := OpenImportFile(t.Context(), dir, path); !errors.Is(err, ErrImportFile) {
			if file != nil {
				_ = file.Close()
			}
			t.Errorf("%q: %v, want it refused", path, err)
		}
	}
	if _, err := OpenImportFile(t.Context(), "", "channels.txt"); !errors.Is(err, ErrImportFile) || !errors.Is(err, ErrUpstreamUnavailable) {
		t.Errorf("no import directory: %v", err)
	}
}

// An open that hangs, here on a pipe nobody writes, ends with its context and
// says the source cannot be reached, not that the file is missing. The file is
// not opened again until that open has returned.
func TestOpenImportFileGivesUpAStuckOpen(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "guide.xml")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	unreachable := func(err error) bool { return errors.Is(err, ErrUpstreamUnavailable) && !errors.Is(err, ErrImportFile) }
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := OpenImportFile(ctx, dir, "guide.xml"); !unreachable(err) {
		t.Fatalf("a stuck open: %v", err)
	}
	if _, err := OpenImportFile(t.Context(), dir, "guide.xml"); !unreachable(err) {
		t.Fatalf("the file again while its open is stuck: %v", err)
	}
	// A writer lets the open return; a pipe is then no file to read.
	writer, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := OpenImportFile(t.Context(), dir, "guide.xml")
		if errors.Is(err, ErrImportFile) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("once the open returned: %v", err)
		}
		time.Sleep(time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state
	}
}

// fetch asks for an address and reports only whether the client refused.
func fetch(client *http.Client, address string) error {
	res, err := client.Get(address)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

func TestSameHost(t *testing.T) {
	base, _ := url.Parse("http://192.168.1.50")
	for candidate, want := range map[string]bool{
		"http://192.168.1.50/auto/v5.1":    true,
		"http://192.168.1.50:80/auto/v5.1": true,
		"http://192.168.1.50:5004/auto/v5": false,
		"http://192.168.1.51/auto/v5.1":    false,
		"https://192.168.1.50/auto/v5.1":   false,
		"http://tuner.example.test/auto":   false,
	} {
		u, _ := url.Parse(candidate)
		if got := SameHost(base, u); got != want {
			t.Errorf("SameHost(%s) = %t, want %t", candidate, got, want)
		}
	}
	if SameHost(nil, base) || SameHost(base, nil) {
		t.Error("a missing address is on the same host")
	}
}

// TestRedirectsToAnotherHostCarryNoSourceHeaders pins what a source's own
// headers follow: a redirect on the host and port they were entered for,
// and nothing else. Off it, only the headers that describe the request go
// along; back on it, they are sent again.
func TestRedirectsToAnotherHostCarryNoSourceHeaders(t *testing.T) {
	seen := map[string]http.Header{}
	record := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			seen[name+r.URL.Path] = r.Header.Clone()
			if to := r.URL.Query().Get("to"); to != "" {
				http.Redirect(w, r, to, http.StatusFound)
				return
			}
			_, _ = io.WriteString(w, "document")
		}
	}
	origin := httptest.NewServer(record("origin"))
	defer origin.Close()
	other := httptest.NewServer(record("other"))
	defer other.Close()

	client := GuardedClient(AddressPolicy{allowLoopback: true}, 5*time.Second)
	get := func(address string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"Authorization": "Bearer s3cret", "X-Api-Key": "k3y", "Cookie": "sid=1", "X-Custom": "v",
			"User-Agent": "silo-test", "Accept": "application/xml", "If-None-Match": `"v1"`} {
			req.Header.Set(name, value)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	// origin/a -> origin/b (same host) -> other/c -> origin/d.
	back := origin.URL + "/d"
	hop := other.URL + "/c?to=" + url.QueryEscape(back)
	get(origin.URL + "/a?to=" + url.QueryEscape(origin.URL+"/b?to="+url.QueryEscape(hop)))

	for _, same := range []string{"origin/a", "origin/b", "origin/d"} {
		if h := seen[same]; h.Get("X-Api-Key") != "k3y" || h.Get("X-Custom") != "v" || h.Get("User-Agent") != "silo-test" {
			t.Errorf("%s, on the host the headers were entered for, got %v", same, h)
		}
	}
	away := seen["other/c"]
	if away == nil {
		t.Fatal("the redirect to the other host was not followed")
	}
	for _, name := range []string{"Authorization", "X-Api-Key", "Cookie", "X-Custom"} {
		if away.Get(name) != "" {
			t.Errorf("the other host was sent %s", name)
		}
	}
	if away.Get("User-Agent") != "silo-test" || away.Get("Accept") != "application/xml" || away.Get("If-None-Match") != `"v1"` {
		t.Errorf("the other host was not sent the headers that describe the request: %v", away)
	}
}

// TestStreamClientFollowsARedirectToHTTP pins what a playlist's channel may do
// that no other request may: go on from https to http. It still reaches no
// private address from there, even for a source that allows them.
func TestStreamClientFollowsARedirectToHTTP(t *testing.T) {
	var from string // the client's end of the last connection to plain
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from = r.RemoteAddr
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "stream")
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("to"), http.StatusFound)
	}))
	defer secure.Close()
	trust := secure.Client().Transport.(*http.Transport).TLSClientConfig
	to := func(server *httptest.Server, address string) string {
		return server.URL + "/?to=" + url.QueryEscape(address)
	}

	policy := AddressPolicy{AllowPrivate: true, allowLoopback: true}
	stream := StreamClient(policy)
	defer stream.CloseIdleConnections()
	stream.Timeout = 5 * time.Second
	transports := stream.Transport.(namedTransport).next.(downgradeTransport)
	transports.guarded.TLSClientConfig, transports.public.TLSClientConfig = trust.Clone(), trust.Clone()
	var conns []string
	for _, address := range []string{plain.URL, to(secure, plain.URL)} {
		res, err := stream.Get(address)
		if err != nil {
			t.Fatalf("a channel at http, or redirected there from https: %v", err)
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if string(body) != "stream" {
			t.Errorf("read %q", body)
		}
		conns = append(conns, from)
	}
	// The first connection may be to a private host the source allows.
	if conns[0] == conns[1] {
		t.Error("the redirect to http reused a connection opened before it")
	}
	const private = "http://10.255.255.1/"
	for name, address := range map[string]string{"at once": to(secure, private), "a redirect later": to(secure, to(plain, private))} {
		if err := fetch(stream, address); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("a private address after the redirect to http, %s: %v, want it refused", name, err)
		}
	}

	document := GuardedClient(policy, 5*time.Second)
	defer document.CloseIdleConnections()
	document.Transport.(namedTransport).next.(*http.Transport).TLSClientConfig = trust.Clone()
	if err := fetch(document, to(secure, plain.URL)); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("a document redirected from https to http: %v, want it refused", err)
	}
}

// TestARedirectBackInClearCarriesNoSourceHeaders pins the chain that comes
// back to the source's own host and port over http: the client copies the
// first request's headers onto every redirect, whatever the hop before was.
func TestARedirectBackInClearCarriesNoSourceHeaders(t *testing.T) {
	request := func(address string) *http.Request {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer s3cret")
		req.Header.Set("User-Agent", "silo-test")
		return req
	}
	last := request("http://provider.test:8443/live")
	via := []*http.Request{request("https://provider.test:8443/live"), request("http://elsewhere.test/live")}
	if err := StreamClient(AddressPolicy{}).CheckRedirect(last, via); err != nil {
		t.Fatal(err)
	}
	if last.Header.Get("Authorization") != "" || last.Header.Get("User-Agent") != "silo-test" {
		t.Errorf("sent in clear: %v, want the User-Agent alone", last.Header)
	}
}

func TestSameDevice(t *testing.T) {
	base, _ := url.Parse("http://192.168.1.50")
	named, _ := url.Parse("http://Tuner.example.test:80")
	resolved := []netip.Addr{netip.MustParseAddr("192.168.1.50")}
	for candidate, want := range map[string][2]bool{ // {against the address, against the name with its resolved address}
		"http://192.168.1.50/lineup.json":    {true, true},
		"http://192.168.1.50:5004/auto/v5.1": {true, true}, // the device's stream port
		"https://192.168.1.50:8443/auto/v5":  {true, true},
		"http://192.168.1.51:5004/auto/v5.1": {false, false},
		"http://tuner.example.test:5004/a":   {false, true},
		"http://other.example.test:5004/a":   {false, false},
		"http://127.0.0.1:5004/auto/v5.1":    {false, false},
		"http://[::ffff:192.168.1.50]:5004/": {false, true},
	} {
		u, _ := url.Parse(candidate)
		if got := SameDevice(base, u); got != want[0] {
			t.Errorf("SameDevice(address, %s) = %t, want %t", candidate, got, want[0])
		}
		if got := SameDevice(named, u, resolved...); got != want[1] {
			t.Errorf("SameDevice(name, %s) = %t, want %t", candidate, got, want[1])
		}
	}
	if SameDevice(nil, base) || SameDevice(base, nil) || SameDevice(base, &url.URL{Path: "/x"}) {
		t.Error("a missing address is on the device")
	}
}

// TestADeviceClientStaysOnItsDevice pins what DeviceHost does to a client: it
// reaches the device on its document port and on another port, as a tuner
// that serves its streams apart needs, and reaches no other host, directly
// or through a redirect the device answers; and the rest of the rule still
// applies to it.
func TestADeviceClientStaysOnItsDevice(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "stream")
	})
	documents, streams := httptest.NewServer(handler), httptest.NewServer(handler)
	defer documents.Close()
	defer streams.Close()
	// Another host: a second loopback address stands in for another machine
	// of the network.
	listener, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skipf("this machine has no second loopback address: %v", err)
	}
	elsewhere := httptest.NewUnstartedServer(handler)
	elsewhere.Listener = listener
	elsewhere.Start()
	defer elsewhere.Close()

	device := GuardedClient(AddressPolicy{AllowPrivate: true, DeviceHost: "127.0.0.1", allowLoopback: true}, 5*time.Second)
	for name, address := range map[string]string{
		"the document port":                  documents.URL + "/lineup.json",
		"another port of the device":         streams.URL + "/auto/v5.1",
		"a redirect to another of its ports": documents.URL + "/?to=" + url.QueryEscape(streams.URL+"/auto/v5.1"),
	} {
		if err := fetch(device, address); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, address := range map[string]string{
		"another host":               elsewhere.URL + "/auto/v5.1",
		"a redirect to another host": documents.URL + "/?to=" + url.QueryEscape(elsewhere.URL+"/auto/v5.1"),
		"a redirect off the network": documents.URL + "/?to=" + url.QueryEscape("http://93.184.216.34/"),
	} {
		if err := fetch(device, address); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("%s: %v, want it refused", name, err)
		}
	}
	// Without the device rule the same client reaches the other host: the
	// refusals above are the rule's, not the test's.
	if err := fetch(GuardedClient(AddressPolicy{AllowPrivate: true, allowLoopback: true}, 5*time.Second), elsewhere.URL); err != nil {
		t.Fatalf("the other host without the device rule: %v", err)
	}
	// A device cannot be the server itself: loopback is refused as ever.
	if err := fetch(GuardedClient(AddressPolicy{AllowPrivate: true, DeviceHost: "127.0.0.1"}, 5*time.Second), documents.URL); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("a device at a loopback address: %v, want it refused", err)
	}
	own := []netip.Addr{netip.MustParseAddr("192.168.1.20")}
	for _, addr := range []string{"127.0.0.1", "192.168.1.20", "169.254.169.254"} {
		if (AddressPolicy{AllowPrivate: true, DeviceHost: addr}).Allows(netip.MustParseAddr(addr), own) {
			t.Errorf("a tuner policy admits %s", addr)
		}
	}
}

// TestCheckAddressAppliesTheRuleWithoutConnecting pins the check a caller
// makes before it would connect: the same verdict the guarded dial gives,
// for an address literal and for a name, with nothing dialed. A listener
// that would accept is never reached.
func TestCheckAddressAppliesTheRuleWithoutConnecting(t *testing.T) {
	accepted := make(chan struct{}, 8)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			_ = conn.Close()
		}
	}()
	local := "http://" + listener.Addr().String() + "/stream.ts"
	for name, tc := range map[string]struct {
		policy  AddressPolicy
		address string
		want    error
	}{
		"a public address":                       {AddressPolicy{}, "http://93.184.216.34/a.ts", nil},
		"a private address without the switch":   {AddressPolicy{}, "http://192.168.1.50:8080/a.ts", ErrBlockedAddress},
		"a private address with the switch":      {AddressPolicy{AllowPrivate: true}, "http://192.168.1.50:8080/a.ts", nil},
		"a metadata address with the switch":     {AddressPolicy{AllowPrivate: true}, "http://169.254.169.254/latest", ErrBlockedAddress},
		"loopback":                               {AddressPolicy{AllowPrivate: true}, local, ErrBlockedAddress},
		"loopback allowed for a test":            {AddressPolicy{allowLoopback: true}, local, nil},
		"a name that is loopback":                {AddressPolicy{AllowPrivate: true}, "http://localhost:8080/a.ts", ErrBlockedAddress},
		"another scheme":                         {AddressPolicy{}, "rtsp://93.184.216.34/a", ErrBlockedAddress},
		"credentials in the authority":           {AddressPolicy{}, "http://user:pass@93.184.216.34/a.ts", ErrBlockedAddress},
		"a device's own host":                    {AddressPolicy{AllowPrivate: true, DeviceHost: "192.168.1.50"}, "http://192.168.1.50:5004/auto/v5", nil},
		"another host than the device":           {AddressPolicy{AllowPrivate: true, DeviceHost: "192.168.1.50"}, "http://192.168.1.51:5004/auto/v5", ErrBlockedAddress},
		"a name that does not resolve":           {AddressPolicy{}, "http://no-such-host.invalid/a.ts", ErrUpstreamUnavailable},
		"an IPv6 form that carries a private v4": {AddressPolicy{}, "http://[64:ff9b::a00:7]/a.ts", ErrBlockedAddress},
	} {
		u, err := url.Parse(tc.address)
		if err != nil {
			t.Fatal(err)
		}
		got := CheckAddress(t.Context(), tc.policy, u)
		if (tc.want == nil) != (got == nil) || (tc.want != nil && !errors.Is(got, tc.want)) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
		if got != nil && (strings.Contains(got.Error(), u.Hostname()) || strings.Contains(got.Error(), "192.168")) {
			t.Errorf("%s: the error names the address: %v", name, got)
		}
	}
	if err := CheckAddress(t.Context(), AddressPolicy{}, nil); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("no address: %v", err)
	}
	select {
	case <-accepted:
		t.Fatal("checking an address connected to it")
	case <-time.After(50 * time.Millisecond):
	}
}

// fakeNames resolves the names of a test, and literals to themselves, with
// no query. A name mapped to nil waits for the context to end.
func fakeNames(names map[string][]string) lookupFunc {
	return func(ctx context.Context, _ string, host string) ([]netip.Addr, error) {
		if addr, err := netip.ParseAddr(host); err == nil {
			return []netip.Addr{addr}, nil
		}
		list, known := names[host]
		if !known {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		if list == nil {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := make([]netip.Addr, 0, len(list))
		for _, s := range list {
			out = append(out, netip.MustParseAddr(s))
		}
		return out, nil
	}
}

func TestCheckAddressJudgesEveryAddressOfAName(t *testing.T) {
	lookup := fakeNames(map[string][]string{
		"public.test":     {"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"},
		"private.test":    {"10.0.0.7"},
		"mixed.test":      {"93.184.216.34", "10.0.0.7"},
		"mixed-last.test": {"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946", "169.254.169.254"},
		"mixed-v6.test":   {"93.184.216.34", "fd00::7"},
		"mapped.test":     {"::ffff:10.0.0.7"},
		"loop6.test":      {"::1"},
		"device.test":     {"192.168.1.50"},
		"device-two.test": {"192.168.1.50", "192.168.1.51"},
		"elsewhere.test":  {"192.168.1.51"},
	})
	device := AddressPolicy{AllowPrivate: true, DeviceHost: "device.test"}
	for name, tc := range map[string]struct {
		policy  AddressPolicy
		address string
		want    error
	}{
		"a public name":                           {AddressPolicy{}, "https://public.test/a.ts", nil},
		"a private name without the switch":       {AddressPolicy{}, "http://private.test/a.ts", ErrBlockedAddress},
		"a private name with the switch":          {AddressPolicy{AllowPrivate: true}, "http://private.test/a.ts", nil},
		"one private address among public":        {AddressPolicy{}, "http://mixed.test/a.ts", ErrBlockedAddress},
		"mixed, with the switch":                  {AddressPolicy{AllowPrivate: true}, "http://mixed.test/a.ts", nil},
		"a refused address last of three":         {AddressPolicy{AllowPrivate: true}, "http://mixed-last.test/a.ts", ErrBlockedAddress},
		"a private v6 address among public":       {AddressPolicy{}, "http://mixed-v6.test/a.ts", ErrBlockedAddress},
		"a v4 address mapped into v6":             {AddressPolicy{}, "http://mapped.test/a.ts", ErrBlockedAddress},
		"a name that is v6 loopback":              {AddressPolicy{AllowPrivate: true}, "http://loop6.test/a.ts", ErrBlockedAddress},
		"a public v6 literal":                     {AddressPolicy{}, "http://[2606:2800:220:1:248:1893:25c8:1946]:8080/a.ts", nil},
		"a unique local v6 literal":               {AddressPolicy{}, "http://[fd00::7]/a.ts", ErrBlockedAddress},
		"a unique local v6 literal, switched on":  {AddressPolicy{AllowPrivate: true}, "http://[fd00::7]/a.ts", nil},
		"a link local v6 literal":                 {AddressPolicy{AllowPrivate: true}, "http://[fe80::1]/a.ts", ErrBlockedAddress},
		"the v6 loopback literal":                 {AddressPolicy{AllowPrivate: true}, "http://[::1]:8080/a.ts", ErrBlockedAddress},
		"a mapped private literal":                {AddressPolicy{}, "http://[::ffff:192.168.1.50]/a.ts", ErrBlockedAddress},
		"a name that does not resolve":            {AddressPolicy{}, "http://nowhere.test/a.ts", ErrUpstreamUnavailable},
		"the device by name, another port":        {device, "http://device.test:5004/auto/v5", nil},
		"the device by its address":               {device, "http://192.168.1.50:5004/auto/v5", nil},
		"another host than the device":            {device, "http://elsewhere.test:5004/auto/v5", ErrBlockedAddress},
		"a name only partly the device":           {device, "http://device-two.test:5004/auto/v5", ErrBlockedAddress},
		"a device whose name does not resolve":    {AddressPolicy{AllowPrivate: true, DeviceHost: "nowhere.test"}, "http://192.168.1.50/a", ErrUpstreamUnavailable},
		"a device rule does not lift the address": {AddressPolicy{DeviceHost: "device.test"}, "http://device.test/a", ErrBlockedAddress},
	} {
		u, err := url.Parse(tc.address)
		if err != nil {
			t.Fatal(err)
		}
		got := checkAddress(t.Context(), lookup, time.Second, tc.policy, u)
		if !errors.Is(got, tc.want) || (tc.want == nil && got != nil) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
		if got != nil && strings.Contains(got.Error(), u.Hostname()) {
			t.Errorf("%s: the error names the host: %v", name, got)
		}
		// The dial of a GuardedClient reaches the same verdict.
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
		}
		if _, dial := tc.policy.admitted(t.Context(), lookup, u.Hostname(), port); !errors.Is(dial, tc.want) || (tc.want == nil && dial != nil) {
			t.Errorf("%s: the dial says %v, the check %v", name, dial, got)
		}
	}
}

func TestCheckAddressBoundsItsOwnResolution(t *testing.T) {
	lookup := fakeNames(map[string][]string{"slow.test": nil, "private.test": {"10.0.0.7"}, "public.test": {"93.184.216.34"}})
	parse := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	// A name that never answers costs one call its own bound, and reads as
	// unavailable: the caller's context is still alive.
	began := time.Now()
	err := checkAddress(t.Context(), lookup, 40*time.Millisecond, AddressPolicy{}, parse("http://slow.test/a.ts"))
	if !errors.Is(err, ErrUpstreamUnavailable) || errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("a name that does not answer: %v", err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the resolution was not bounded: %v", took)
	}
	// The next call has its whole bound again.
	if err := checkAddress(t.Context(), lookup, 40*time.Millisecond, AddressPolicy{}, parse("http://private.test/a.ts")); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("the call after a slow one: %v", err)
	}
	// A slow device name is bounded the same way.
	if err := checkAddress(t.Context(), lookup, 40*time.Millisecond, AddressPolicy{AllowPrivate: true, DeviceHost: "slow.test"}, parse("http://192.168.1.50/a")); !errors.Is(err, ErrUpstreamUnavailable) {
		t.Fatalf("a device name that does not answer: %v", err)
	}

	for name, ended := range map[string]func() (context.Context, context.CancelFunc){
		"past its deadline": func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		},
		"canceled": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, cancel
		},
	} {
		ctx, cancel := ended()
		// A name gets no verdict from a context that has ended, and the
		// answer is neither a pass nor "unavailable": it is the context's.
		for _, address := range []string{"http://private.test/a.ts", "http://public.test/a.ts", "http://slow.test/a.ts"} {
			err := checkAddress(ctx, lookup, time.Second, AddressPolicy{}, parse(address))
			if err == nil || !errors.Is(err, ctx.Err()) || errors.Is(err, ErrUpstreamUnavailable) || errors.Is(err, ErrBlockedAddress) {
				t.Errorf("%s, a name: %v", name, err)
			}
		}
		// A literal needs no resolution: its verdict stands.
		if err := checkAddress(ctx, lookup, time.Second, AddressPolicy{}, parse("http://10.0.0.7/a.ts")); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("%s, a refused literal: %v", name, err)
		}
		if err := checkAddress(ctx, lookup, time.Second, AddressPolicy{}, parse("http://93.184.216.34/a.ts")); err != nil {
			t.Errorf("%s, an allowed literal: %v", name, err)
		}
		// The real resolver answers the same way.
		if err := CheckAddress(ctx, AddressPolicy{}, parse("http://169.254.169.254/latest")); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("%s, the real resolver and a refused literal: %v", name, err)
		}
		if err := CheckAddress(ctx, AddressPolicy{AllowPrivate: true}, parse("http://localhost:8080/a.ts")); err == nil || !errors.Is(err, ctx.Err()) {
			t.Errorf("%s, the real resolver and a name: %v", name, err)
		}
		cancel()
	}
}

func TestCheckAddressCountsATestServerAsTheDialDoes(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	u, err := url.Parse("http://" + listener.Addr().String() + "/a.ts")
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckAddress(t.Context(), AddressPolicy{}, u); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("before the test server is named: %v", err)
	}
	remove := AllowTestServer(listener.Addr())
	if err := CheckAddress(t.Context(), AddressPolicy{}, u); err != nil {
		t.Fatalf("the test's own server: %v", err)
	}
	other, _ := url.Parse("http://127.0.0.1:1/a.ts")
	if err := CheckAddress(t.Context(), AddressPolicy{}, other); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("another loopback port: %v", err)
	}
	remove()
	if err := CheckAddress(t.Context(), AddressPolicy{}, u); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("after the test ends: %v", err)
	}
}

// A request that names no client names the server, as its other outbound
// requests do, a redirect's to another host included; a client a request
// names is kept.
func TestGuardedClientNamesTheServer(t *testing.T) {
	agents := map[string]string{}
	var mu sync.Mutex
	record := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			agents[name] = r.Header.Get("User-Agent")
			mu.Unlock()
			if to := r.URL.Query().Get("to"); to != "" {
				http.Redirect(w, r, to, http.StatusFound)
			}
		}
	}
	origin := httptest.NewServer(record("origin"))
	defer origin.Close()
	other := httptest.NewServer(record("other"))
	defer other.Close()
	client := GuardedClient(AddressPolicy{allowLoopback: true}, 5*time.Second)
	for _, named := range []string{"", "Custom-Player/2"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL+"/a?to="+url.QueryEscape(other.URL+"/b"), nil)
		want := buildinfo.UserAgent()
		if named != "" {
			req.Header.Set("User-Agent", named)
			want = named
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		mu.Lock()
		if agents["origin"] != want || agents["other"] != want {
			t.Errorf("asked by %v, want %q", agents, want)
		}
		mu.Unlock()
		if req.Header.Get("User-Agent") != named {
			t.Error("the caller's request was changed")
		}
	}
}

// answeringNames is a resolver that answers its names whatever the context,
// as the real one may when it reads them from the hosts file or a cache.
func answeringNames(names map[string]string) lookupFunc {
	return func(_ context.Context, _ string, host string) ([]netip.Addr, error) {
		if addr, err := netip.ParseAddr(host); err == nil {
			return []netip.Addr{addr}, nil
		}
		if s, ok := names[host]; ok {
			return []netip.Addr{netip.MustParseAddr(s)}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
}

// TestAnEndedContextGetsNoVerdictForAName pins that a name resolved while
// the caller's context ended gets no verdict, even from a resolver that
// answered: the answer is the context's, neither a pass nor a refusal nor
// "unavailable". A literal needs no resolution, and its verdict stands. A
// live context's verdicts are as they were.
func TestAnEndedContextGetsNoVerdictForAName(t *testing.T) {
	lookup := answeringNames(map[string]string{"private.test": "10.0.0.7", "public.test": "93.184.216.34",
		"loopback.test": "127.0.0.1", "device.test": "192.168.1.50"})
	parse := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	type check struct {
		policy  AddressPolicy
		address string
		live    error // the verdict with a live context
	}
	names := []check{
		{AddressPolicy{}, "http://private.test/a.ts", ErrBlockedAddress},
		{AddressPolicy{}, "http://public.test/a.ts", nil},
		{AddressPolicy{}, "http://loopback.test/a.ts", ErrBlockedAddress},
		{AddressPolicy{AllowPrivate: true}, "http://private.test/a.ts", nil},
		{AddressPolicy{AllowPrivate: true}, "http://loopback.test:8080/a.ts", ErrBlockedAddress},
		{AddressPolicy{AllowPrivate: true, DeviceHost: "device.test"}, "http://192.168.1.50/a", nil},
		{AddressPolicy{AllowPrivate: true, DeviceHost: "device.test"}, "http://192.168.1.51/a", ErrBlockedAddress},
	}
	literals := []check{
		{AddressPolicy{}, "http://10.0.0.7/a.ts", ErrBlockedAddress},
		{AddressPolicy{}, "http://93.184.216.34/a.ts", nil},
		{AddressPolicy{}, "http://[::1]/a.ts", ErrBlockedAddress},
		{AddressPolicy{AllowPrivate: true}, "http://10.0.0.7/a.ts", nil},
	}
	verdict := func(err, want error) bool {
		if want == nil {
			return err == nil
		}
		return errors.Is(err, want)
	}
	for _, c := range append(slices.Clone(names), literals...) {
		if err := checkAddress(t.Context(), lookup, time.Second, c.policy, parse(c.address)); !verdict(err, c.live) {
			t.Errorf("a live context, %s %+v: %v, want %v", c.address, c.policy, err, c.live)
		}
	}
	for name, ended := range map[string]func() (context.Context, context.CancelFunc){
		"past its deadline": func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		},
		"canceled": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, cancel
		},
	} {
		ctx, cancel := ended()
		for _, c := range names {
			err := checkAddress(ctx, lookup, time.Second, c.policy, parse(c.address))
			if err == nil || !errors.Is(err, ctx.Err()) || errors.Is(err, ErrBlockedAddress) || errors.Is(err, ErrUpstreamUnavailable) {
				t.Errorf("%s, %s %+v: %v, want the context's error", name, c.address, c.policy, err)
			}
		}
		for _, c := range literals {
			if err := checkAddress(ctx, lookup, time.Second, c.policy, parse(c.address)); !verdict(err, c.live) {
				t.Errorf("%s, the literal %s %+v: %v, want %v", name, c.address, c.policy, err, c.live)
			}
		}
		cancel()
	}
}
