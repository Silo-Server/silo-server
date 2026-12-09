package lantls

import "testing"

// A pinned client must dial the port the address was served on: an http
// address without a port is the listener on 80, not something on 443.
func TestPinnedURLKeepsThePort(t *testing.T) {
	for raw, want := range map[string]string{
		"http://192.168.1.10":          "https://192.168.1.10:80",
		"http://192.168.1.10:8090/":    "https://192.168.1.10:8090/",
		"http://[fd00::1]/silo":        "https://[fd00::1]:80/silo",
		"https://192.168.1.10":         "https://192.168.1.10",
		"https://192.168.1.10:8090":    "https://192.168.1.10:8090",
		"HTTP://silo.home.example:80/": "https://silo.home.example:80/",
	} {
		if got, err := PinnedURL(raw); err != nil || got != want {
			t.Errorf("PinnedURL(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
}
