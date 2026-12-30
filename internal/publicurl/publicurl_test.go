package publicurl

import "testing"

func TestClassify(t *testing.T) {
	tests := map[Reach][]string{
		ReachUnset: {"", "  "},
		ReachUnusable: {
			"/", " // ", "silo.example.com", "ftp://silo.example.com", "http://", "http://:8080",
			"http://0.0.0.0:8080", "http://0.1.2.3", "http://[::]:8080", "http://255.255.255.255", "http://224.0.0.1",
			"https://user:secret@silo.example.com", "https://user@silo.example.com",
			"https://silo.example.com?a=b", "https://silo.example.com/?", "https://silo.example.com/#",
			"https://silo.example.com:70000", "https://silo.example.com:0",
			"https://*.example.com", "https://silo..example.com", "https://.example.com", "https://silo.example.com..", "http://.",
			// A browser opens these as IPv4 addresses.
			"http://127.1", "http://2130706433", "http://0x7f.0.0.0x1", "http://192.168.010.1", "http://1.2.3.08",
		},
		ReachThisMachine: {
			"http://localhost:8080", "http://LOCALHOST.", "http://silo.localhost", "http://127.0.0.1",
			"http://127.9.9.9:8080", "http://[::1]:8080", "http://[::ffff:127.0.0.1]",
		},
		ReachPrivate: {
			"http://10.0.0.2", "http://172.17.0.2:8080", "http://192.168.1.20:8080", "http://169.254.3.4",
			"http://100.64.0.1", "http://100.127.255.254", "http://[fd00::1]", "http://[fe80::1%25eth0]:8080",
			"http://silo:8080", "http://silo.local", "http://SILO.LOCAL.", "http://host.docker.internal:8080",
			"http://silo.lan", "http://silo.home.arpa", "https://silo.tail1234.ts.net",
		},
		ReachPublic: {
			"https://silo.example.com", "https://silo.example.com/silo/", "http://203.0.113.7:8080",
			"http://172.32.0.1", "http://100.128.0.1", "http://[2001:db8::1]", "https://local.example.com",
			"https://localhost.example.com", "https://notts.net",
		},
	}
	for want, addresses := range tests {
		for _, address := range addresses {
			if got := Classify(address); got != want {
				t.Errorf("Classify(%q) = %q, want %q", address, got, want)
			}
		}
	}
}

func TestLinksAllowed(t *testing.T) {
	const private = "http://192.168.1.20:8080"
	tests := []struct {
		name     string
		address  string
		approval Approval
		want     bool
	}{
		{"public", "https://silo.example.com", Approval{}, true},
		{"private not confirmed", private, Approval{}, false},
		{"private confirmed", private + "/", Approval{Confirmed: private}, true},
		{"private kept", private, Approval{Kept: private + "/"}, true},
		{"another private address confirmed", private, Approval{Confirmed: "http://192.168.1.21:8080", Kept: "http://silo.local"}, false},
		{"this machine", "http://localhost:8080", Approval{Confirmed: "http://localhost:8080", Kept: "http://localhost:8080"}, false},
		{"unusable", "http://0.0.0.0:8080", Approval{Confirmed: "http://0.0.0.0:8080", Kept: "http://0.0.0.0:8080"}, false},
		{"unset", "", Approval{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.approval.LinksAllowed(tc.address); got != tc.want {
				t.Fatalf("LinksAllowed(%q) = %v, want %v", tc.address, got, tc.want)
			}
		})
	}
}
