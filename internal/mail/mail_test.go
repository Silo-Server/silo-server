package mail

import (
	"context"
	"errors"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

type mapSettings map[string]string

func (m mapSettings) Get(_ context.Context, key string) (string, error) { return m[key], nil }

// smtpEnding is how the test mail server behaves from the end of the message on.
type smtpEnding struct {
	dataReply string // reply to the message; empty closes the connection instead
	closeNow  bool   // close the connection right after dataReply
	quitReply string
}

// startSMTPServer serves one plain SMTP session and returns the settings that
// point a sender at it.
func startSMTPServer(t *testing.T, ending smtpEnding) mapSettings {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		serveSMTPSession(textproto.NewConn(conn), ending)
	}()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("split listener address: %v", err)
	}
	return mapSettings{
		SettingEnabled:      "true",
		SettingSMTPHost:     host,
		SettingSMTPPort:     port,
		SettingSMTPSecurity: securityNone,
		SettingFromAddress:  "silo@example.com",
	}
}

func serveSMTPSession(conn *textproto.Conn, ending smtpEnding) {
	defer func() { _ = conn.Close() }()
	if conn.PrintfLine("220 mail.example.com ESMTP") != nil {
		return
	}
	for {
		line, err := conn.ReadLine()
		if err != nil {
			return
		}
		reply := "250 OK"
		switch verb, _, _ := strings.Cut(line, " "); strings.ToUpper(verb) {
		case "DATA":
			if conn.PrintfLine("354 go ahead") != nil {
				return
			}
			if _, err := conn.ReadDotBytes(); err != nil || ending.dataReply == "" {
				return
			}
			if conn.PrintfLine("%s", ending.dataReply) != nil || ending.closeNow {
				return
			}
			continue
		case "QUIT":
			reply = ending.quitReply
		}
		if conn.PrintfLine("%s", reply) != nil {
			return
		}
	}
}

func TestSendReportsWhetherTheServerAcceptedTheMessage(t *testing.T) {
	tests := []struct {
		name     string
		ending   smtpEnding
		accepted bool
	}{
		{"accepted, then the connection drops", smtpEnding{dataReply: "250 queued", closeNow: true}, true},
		{"accepted, then QUIT is refused", smtpEnding{dataReply: "250 queued", quitReply: "421 closing"}, true},
		{"connection drops before acceptance", smtpEnding{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NewSMTPSender(startSMTPServer(t, tt.ending)).Send(t.Context(), Message{
				To: []string{"viewer@example.com"}, Subject: "New episodes", TextBody: "Two new episodes",
			})
			if tt.accepted && err != nil {
				t.Fatalf("Send of an accepted message = %v, want nil", err)
			}
			if !tt.accepted && (err == nil || errors.Is(err, ErrNotSent)) {
				t.Fatalf("Send = %v, want an error that leaves delivery uncertain", err)
			}
		})
	}
}

// A password file keeps everything but its final line ending, and the sender
// must sign in with exactly that. The other settings are still trimmed.
func TestLoadConfigKeepsSpacesInThePassword(t *testing.T) {
	for name, tt := range map[string]struct{ file, want string }{
		"LF":   {" synthetic  value \n", " synthetic  value "},
		"CRLF": {" synthetic  value \r\n", " synthetic  value "},
		"none": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{}
			if tt.file != "" {
				path := filepath.Join(t.TempDir(), "smtp-password")
				if err := os.WriteFile(path, []byte(tt.file), 0o600); err != nil {
					t.Fatal(err)
				}
				env["SILO_SMTP_PASSWORD_FILE"] = path
			}
			fromEnv, err := config.ReadEnvSettings(func(name string) string { return env[name] },
				map[string]bool{SettingSMTPPassword: true})
			if err != nil {
				t.Fatal(err)
			}
			settings := mapSettings(fromEnv.All())
			settings[SettingEnabled] = " true "
			settings[SettingSMTPHost] = " smtp.example.com "
			settings[SettingSMTPPort] = " 2525 "
			settings[SettingFromAddress] = "silo@example.com"

			cfg, err := NewSMTPSender(settings).loadConfig(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if cfg.password != tt.want {
				t.Errorf("password differs from the file: %d bytes, want %d", len(cfg.password), len(tt.want))
			}
			if cfg.host != "smtp.example.com" || cfg.port != 2525 {
				t.Errorf("host and port = %q, %d, want them trimmed", cfg.host, cfg.port)
			}
		})
	}
}

// failingSettings fails to read one setting.
type failingSettings struct {
	mapSettings
	key string
	err error
}

func (f failingSettings) Get(ctx context.Context, key string) (string, error) {
	if key == f.key {
		return "", f.err
	}
	return f.mapSettings.Get(ctx, key)
}

func TestLoadConfigReportsAPasswordItCannotRead(t *testing.T) {
	unavailable := errors.New("settings unavailable")
	_, err := NewSMTPSender(failingSettings{
		mapSettings: mapSettings{
			SettingEnabled: "true", SettingSMTPHost: "smtp.example.com", SettingFromAddress: "silo@example.com",
		},
		key: SettingSMTPPassword,
		err: unavailable,
	}).loadConfig(t.Context())
	if !errors.Is(err, unavailable) {
		t.Fatalf("loadConfig = %v, want the read error", err)
	}
}
