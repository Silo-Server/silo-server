//nolint:goconst // Settings contract tests intentionally repeat literal keys in input and expected maps.
package config

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// TestNormalizeAdminSettingRejectsInvalidValues verifies invalid admin settings are rejected.
func TestNormalizeAdminSettingRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{key: "playback.new_profile_subtitles", value: `{"playback.subtitle_mode":"sometimes"}`},
		{key: "direct_connections.enabled", value: "maybe"},
		{key: "direct_connections.stun_servers", value: "example.com:0"},
		{key: "direct_connections.stun_servers", value: "a:1,b:1,c:1,d:1,e:1,f:1,g:1,h:1,i:1"},
		{key: "direct_connections.announced_endpoints", value: "0.0.0.0:5"},
		{key: "direct_connections.announced_endpoints", value: "127.0.0.1:5"},
		{key: "direct_connections.announced_endpoints", value: "169.254.1.1:5"},
		{key: "direct_connections.announced_endpoints", value: "bad_host:5"},
		{key: "database.max_connections", value: "0"},
		{key: "auth.access_token_expiry", value: "forever"},
		{key: AuthPasswordMinLengthSettingKey, value: "7"},
		{key: "recommendations.embeddings_cron", value: "not a cron"},
		{key: "recommendations.embeddings_cron", value: "TZ=UTC"},
		{key: "catalog.search.meilisearch.semantic_ratio", value: "1.2"},
		{key: "theme.catalog_url", value: "https://example.com/catalog.json"},
		{key: "redis.url", value: "not-a-url"},
		{key: "playback.segment_retention_seconds", value: "119"},
		{key: "opslog.capture_level", value: "chatty"},
		{key: PlaybackRoutingRemuxEgressSettingKey, value: "worker"},
		{key: ServerPublicURLSettingKey, value: "http://0.0.0.0:8080"},
		{key: ServerPublicURLSettingKey, value: "https://user:secret@silo.example.com"},
		{key: ServerPublicURLSettingKey, value: "https://silo.example.com/?a=b"},
		{key: JellyfinCompatPublicURLSettingKey, value: "http://0.0.0.0:8096"},
		{key: JellyfinCompatPublicURLSettingKey, value: "https://media.example.org:80960"},
		{key: ServerLocalURLSettingKey, value: "http://192.168.1.20:8080/silo"},
		{key: ServerLocalURLSettingKey, value: "http://user@192.168.1.20:8080"},
		// An administrator default is validated against the value schema of the
		// setting it stands in for, so the resolver never has to discard one.
		{key: "defaults.ui.title_art", value: "off"},
		{key: "autoscan.events_retention_days", value: "3651"},
		{key: DashboardHiddenAttentionSettingKey, value: `["email",null]`},
		{key: MetadataSavedLanguagesSettingKey, value: "es,x-silo-original"},
		{key: MetadataSavedLanguagesSettingKey, value: "es,all languages"},
	}
	for _, tc := range tests {
		t.Run(tc.key, func(t *testing.T) {
			if _, err := NormalizeAdminSetting(tc.key, tc.value); err == nil {
				t.Fatalf("NormalizeAdminSetting(%q, %q) returned nil error", tc.key, tc.value)
			}
		})
	}
}

func TestNormalizeAdminSettingAcceptsDirectConnectionValues(t *testing.T) {
	tests := []struct{ key, value, want string }{
		{key: "direct_connections.enabled", value: " TRUE ", want: "true"},
		{key: "direct_connections.stun_servers", value: " STUN.Example.COM:3478,stun.example.com:3478,[2001:db8::1]:19302 ", want: "stun.example.com:3478,[2001:db8::1]:19302"},
		// An IPv4-mapped literal becomes the plain IPv4 endpoint before
		// deduplication; native IPv6 literals and DNS names stay as they are.
		{key: "direct_connections.stun_servers", value: "[::ffff:192.0.2.53]:3478", want: "192.0.2.53:3478"},
		{key: "direct_connections.stun_servers", value: "192.0.2.53:3478,[::ffff:192.0.2.53]:3478", want: "192.0.2.53:3478"},
		{key: "direct_connections.announced_endpoints", value: " Home.Example.NET:51820, 203.0.113.7:50000 ,[2001:DB8::7]:50000", want: "home.example.net:51820,203.0.113.7:50000,[2001:db8::7]:50000"},
		{key: "direct_connections.announced_endpoints", value: "192.0.2.9:5,[::ffff:192.0.2.9]:5", want: "192.0.2.9:5"},
		{key: "direct_connections.announced_endpoints", value: "10.0.0.5:51820,100.64.1.2:51820,[fd00::1]:51820", want: "10.0.0.5:51820,100.64.1.2:51820,[fd00::1]:51820"},
		{key: MetadataSavedLanguagesSettingKey, value: " PT-br, es,,es ", want: "es,pt-BR"},
		{key: MetadataSavedLanguagesSettingKey, value: "All", want: "all"},
		// Zero turns the paused-session timeout off.
		{key: playback.PausedSessionTimeoutSettingKey, value: "0", want: "0"},
	}
	for _, tc := range tests {
		t.Run(tc.key, func(t *testing.T) {
			got, err := NormalizeAdminSetting(tc.key, tc.value)
			if err != nil || got != tc.want {
				t.Fatalf("NormalizeAdminSetting(%q, %q) = %q, %v; want %q", tc.key, tc.value, got, err, tc.want)
			}
		})
	}
}

// The login credential travels to this origin, so only a bare https origin may
// be stored, and a stray "?" must not leak into the published stripe URL.
func TestAdminSettingWebMediaURLValidation(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string // empty with wantErr unset means the setting is off
		err   bool
	}{
		{name: "origin", value: "https://media.example.test", want: "https://media.example.test"},
		{name: "port", value: "https://media.example.test:8443", want: "https://media.example.test:8443"},
		{name: "trailing slash", value: "https://media.example.test/", want: "https://media.example.test"},
		{name: "empty query marker", value: "https://media.example.test?", want: "https://media.example.test"},
		{name: "empty is off", value: "", want: ""},
		{name: "plain http", value: "http://media.example.test", err: true},
		{name: "user information", value: "https://user@media.example.test", err: true},
		{name: "path", value: "https://media.example.test/path", err: true},
		{name: "query", value: "https://media.example.test?q=1", err: true},
		{name: "fragment", value: "https://media.example.test#f", err: true},
		{name: "port out of range", value: "https://media.example.test:65536", err: true},
		{name: "port without a hostname", value: "https://:443", err: true},
		{name: "hostname a browser rejects", value: "https://a<b.example", err: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeAdminSetting(WebMediaURLSettingKey, tc.value)
			if tc.err {
				if err == nil {
					t.Fatalf("NormalizeAdminSetting(%q) = %q, nil; want an error", tc.value, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("NormalizeAdminSetting(%q) = %q, %v; want %q", tc.value, got, err, tc.want)
			}
		})
	}
}

func TestValidateAdminSettingsRejectsImpossibleHardPlaybackRoute(t *testing.T) {
	values := map[string]string{
		PlaybackRoutingRemuxExecutionSettingKey: "api_only",
		PlaybackRoutingRemuxEgressSettingKey:    "proxy_only",
	}
	if err := ValidateAdminSettings(values); err == nil {
		t.Fatal("API-only remux with proxy-only egress was accepted")
	}
	values = map[string]string{
		PlaybackRoutingVideoTranscodeExecutionSettingKey: "api_only",
		PlaybackRoutingVideoTranscodeEgressSettingKey:    "proxy_only",
	}
	if err := ValidateAdminSettings(values); err == nil {
		t.Fatal("API-only video transcode with proxy-only egress was accepted")
	}
}

func TestNormalizeWatchCompanionModelTrimsSpaces(t *testing.T) {
	for raw, want := range map[string]string{" gpt-6-luna ": "gpt-6-luna", "  ": ""} {
		if got, err := NormalizeAdminSetting(WatchCompanionChatModelSettingKey, raw); err != nil || got != want {
			t.Errorf("normalize %q = %q, %v; want %q, so a blank model still means the shared one", raw, got, err, want)
		}
	}
}

func TestEndsKeptPublicURL(t *testing.T) {
	const kept = "http://192.168.1.20:8080"
	stored := map[string]string{ServerPublicURLSettingKey: kept, PublicURLPrivateKeptSettingKey: kept}
	for _, tc := range []struct {
		name    string
		changes map[string]string
		want    bool
	}{
		{"another address", map[string]string{ServerPublicURLSettingKey: "http://192.168.1.21:8080"}, true},
		{"cleared address", map[string]string{ServerPublicURLSettingKey: ""}, true},
		{"same address", map[string]string{ServerPublicURLSettingKey: kept + "/"}, false},
		{"confirmation withdrawn", map[string]string{PublicURLPrivateConfirmedSettingKey: ""}, true},
		{"another setting", map[string]string{"branding.server_name": "Test"}, false},
	} {
		if got := EndsKeptPublicURL(stored, tc.changes); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The default points at the server itself and most servers use a home network
// address, so refusing unusable addresses must not refuse these.
func TestNormalizeAdminSettingAcceptsLocalJellyfinAddresses(t *testing.T) {
	for _, address := range []string{adminSettingDefaults[JellyfinCompatPublicURLSettingKey], "http://192.168.1.20:8096"} {
		if got, err := NormalizeAdminSetting(JellyfinCompatPublicURLSettingKey, address); err != nil || got != address {
			t.Errorf("NormalizeAdminSetting(%q) = %q, %v", address, got, err)
		}
	}
}
