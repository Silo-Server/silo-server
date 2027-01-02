// Package mail provides Silo's shared outbound email facility. It is
// deliberately feature-agnostic: notifications, password resets, invites, and
// any future feature send through the same Sender so SMTP configuration,
// security policy, and diagnostics live in exactly one place.
//
// Configuration is read live from server settings (no restart required):
//
//	email.enabled        bool, default false
//	email.smtp_host      hostname (required to enable)
//	email.smtp_port      default 587
//	email.smtp_security  starttls (default) | tls | none
//	email.smtp_username  optional
//	email.smtp_password  optional; encrypted at rest (SensitiveSettingKeys)
//	email.from_address   required to enable
//	email.from_name      default "Silo"
package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	gomail "github.com/wneessen/go-mail"
)

// Server-setting keys. email.smtp_password must stay registered in
// catalog.SensitiveSettingKeys so it is encrypted at rest and redacted from
// the admin API.
const (
	SettingEnabled      = "email.enabled"
	SettingSMTPHost     = "email.smtp_host"
	SettingSMTPPort     = "email.smtp_port"
	SettingSMTPSecurity = "email.smtp_security"
	SettingSMTPUsername = "email.smtp_username"
	SettingSMTPPassword = "email.smtp_password"
	SettingFromAddress  = "email.from_address"
	SettingFromName     = "email.from_name"
)

const sendTimeout = 30 * time.Second

// Security modes for email.smtp_security.
const (
	securityStartTLS = "starttls"
	securityTLS      = "tls"
	securityNone     = "none"
)

// ErrNotConfigured is returned by Send when email is disabled or incomplete.
// Callers treat email as an optional transport and degrade gracefully.
var ErrNotConfigured = errors.New("email is not configured")

// ErrNotSent marks a Send failure before the message reached the mail server
// (building it, connecting, or authenticating), so it was certainly not
// delivered. Any other Send error leaves delivery uncertain: the server may
// have accepted the message before the failure.
var ErrNotSent = errors.New("email was not sent")

// Message is one outbound email. At least one body variant is required; when
// both are set the message is sent as multipart/alternative.
type Message struct {
	To       []string
	Subject  string
	TextBody string
	HTMLBody string
	// ReplyTo optionally overrides the reply address.
	ReplyTo string
	// Headers sets additional top-level headers (e.g. List-Unsubscribe).
	Headers map[string]string
	// Inline holds images the HTML body references as cid:<ContentID>.
	Inline []InlineImage
}

// InlineImage is an image embedded in the message rather than linked, so it
// renders without a remote-content prompt and without the recipient reaching
// the server.
type InlineImage struct {
	ContentID   string // referenced from HTML as cid:<ContentID>
	Filename    string
	ContentType string
	Data        []byte
}

// Sender is the feature-facing abstraction. Implementations must be safe for
// concurrent use.
type Sender interface {
	// Enabled reports whether email is configured and turned on, so features
	// can skip composing messages that could never send.
	Enabled(ctx context.Context) bool
	// Send delivers one message, returning ErrNotConfigured when email is off.
	// It returns nil once the mail server has accepted the message, so callers
	// may retry any error without repeating mail known to be accepted.
	Send(ctx context.Context, msg Message) error
}

// SettingReader reads live server settings. Satisfied by
// catalog.EncryptedSettingsRepo (which transparently decrypts the password).
type SettingReader interface {
	Get(ctx context.Context, key string) (string, error)
}

// SMTPSender sends through a user-configured SMTP server. Settings are read
// on every send: email volume is low (notifications, account flows) and live
// reads mean admin changes apply without a restart.
type SMTPSender struct {
	settings SettingReader
}

// NewSMTPSender creates the shared SMTP sender.
func NewSMTPSender(settings SettingReader) *SMTPSender {
	return &SMTPSender{settings: settings}
}

type smtpConfig struct {
	host        string
	port        int
	security    string
	username    string
	password    string
	fromAddress string
	fromName    string
}

// SMTPSettingKeys lists every setting the sender reads to reach and sign in
// to the SMTP server, as loadConfig reads them.
func SMTPSettingKeys() []string {
	rec := &recordingReader{}
	_, _ = (&SMTPSender{settings: rec}).loadConfig(context.Background())
	return rec.keys
}

// recordingReader answers every setting as set and records which were read.
type recordingReader struct{ keys []string }

func (r *recordingReader) Get(_ context.Context, key string) (string, error) {
	r.keys = append(r.keys, key)
	return "1", nil
}

func (s *SMTPSender) loadConfig(ctx context.Context) (*smtpConfig, error) {
	if s == nil || s.settings == nil {
		return nil, ErrNotConfigured
	}
	// A settings-store failure must surface as an error, never be mistaken
	// for "email is not configured" — that would silently hide real backend
	// problems behind a graceful-degradation path.
	var readErr error
	read := func(key string) string {
		value, err := s.settings.Get(ctx, key)
		if err != nil && readErr == nil {
			readErr = fmt.Errorf("read setting %s: %w", key, err)
		}
		return value
	}
	get := func(key string) string { return strings.TrimSpace(read(key)) }
	enabled := truthy(get(SettingEnabled))
	if readErr != nil {
		return nil, readErr
	}
	if !enabled {
		return nil, ErrNotConfigured
	}
	// Spaces can be part of the password. Line breaks around it can't be: they
	// come from a password file with a blank line.
	cfg := &smtpConfig{
		host:        get(SettingSMTPHost),
		port:        587,
		security:    strings.ToLower(get(SettingSMTPSecurity)),
		username:    get(SettingSMTPUsername),
		password:    strings.Trim(read(SettingSMTPPassword), "\r\n"),
		fromAddress: get(SettingFromAddress),
		fromName:    get(SettingFromName),
	}
	portRaw := get(SettingSMTPPort)
	if readErr != nil {
		return nil, readErr
	}
	if cfg.host == "" || cfg.fromAddress == "" {
		return nil, ErrNotConfigured
	}
	if raw := portRaw; raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("invalid email.smtp_port %q", raw)
		}
		cfg.port = port
	}
	switch cfg.security {
	case "":
		cfg.security = securityStartTLS
	case securityStartTLS, securityTLS, securityNone:
	default:
		return nil, fmt.Errorf("invalid email.smtp_security %q", cfg.security)
	}
	if cfg.fromName == "" {
		cfg.fromName = "Silo"
	}
	return cfg, nil
}

// Enabled reports whether email can send right now.
func (s *SMTPSender) Enabled(ctx context.Context) bool {
	_, err := s.loadConfig(ctx)
	return err == nil
}

// Send delivers one message over SMTP.
func (s *SMTPSender) Send(ctx context.Context, msg Message) error {
	cfg, err := s.loadConfig(ctx)
	if err != nil {
		return err
	}
	if len(msg.To) == 0 {
		return errors.New("email message has no recipients")
	}
	if msg.TextBody == "" && msg.HTMLBody == "" {
		return errors.New("email message has no body")
	}

	message, err := buildMessage(cfg, msg)
	if err != nil {
		return errors.Join(ErrNotSent, err)
	}
	client, err := newClient(cfg)
	if err != nil {
		return errors.Join(ErrNotSent, fmt.Errorf("smtp client: %w", err))
	}

	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	// Dial and send separately, so a failure to connect or authenticate is
	// known not to have delivered anything.
	conn, err := client.DialToSMTPClientWithContext(sendCtx)
	if err != nil {
		return errors.Join(ErrNotSent, fmt.Errorf("smtp dial: %w", err))
	}
	sendErr := client.SendWithSMTPClient(conn, message)
	closeErr := client.CloseWithSMTPClient(conn)
	// The client still sends RSET and QUIT after the server accepts the
	// message. A failure there does not undo the delivery, and reporting it
	// would make callers send the same message again.
	if message.IsDelivered() {
		if sendErr != nil || closeErr != nil {
			// Log which step failed and its reply code, not the error: the mail
			// server chooses that text, and it can name the recipient. go-mail
			// sends NOOP before RSET and its error doesn't say which one failed.
			slog.WarnContext(ctx, "email: the mail server accepted the message, but the session did not end cleanly",
				"component", "mail",
				"noop_or_reset_failed", sendErr != nil, "noop_or_reset_reply_code", smtpReplyCode(sendErr),
				"quit_failed", closeErr != nil, "quit_reply_code", smtpReplyCode(closeErr))
		}
		return nil
	}
	if sendErr != nil {
		sendErr = fmt.Errorf("smtp send: %w", sendErr)
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("smtp close: %w", closeErr)
	}
	return errors.Join(sendErr, closeErr)
}

// smtpReplyCode returns the SMTP reply code err carries, or 0 when it carries
// none, such as after a dropped connection or a refused NOOP.
func smtpReplyCode(err error) int {
	if sendErr, ok := errors.AsType[*gomail.SendError](err); ok {
		return sendErr.ErrorCode()
	}
	if reply, ok := errors.AsType[*textproto.Error](err); ok {
		return reply.Code
	}
	return 0
}

func buildMessage(cfg *smtpConfig, msg Message) (*gomail.Msg, error) {
	message := gomail.NewMsg()
	if err := message.FromFormat(cfg.fromName, cfg.fromAddress); err != nil {
		return nil, fmt.Errorf("invalid from address: %w", err)
	}
	if err := message.To(msg.To...); err != nil {
		return nil, fmt.Errorf("invalid recipient: %w", err)
	}
	if msg.ReplyTo != "" {
		if err := message.ReplyTo(msg.ReplyTo); err != nil {
			return nil, fmt.Errorf("invalid reply-to address: %w", err)
		}
	}
	message.Subject(msg.Subject)
	for key, value := range msg.Headers {
		message.SetGenHeader(gomail.Header(key), value)
	}
	switch {
	case msg.HTMLBody != "" && msg.TextBody != "":
		message.SetBodyString(gomail.TypeTextPlain, msg.TextBody)
		message.AddAlternativeString(gomail.TypeTextHTML, msg.HTMLBody)
	case msg.HTMLBody != "":
		message.SetBodyString(gomail.TypeTextHTML, msg.HTMLBody)
	default:
		message.SetBodyString(gomail.TypeTextPlain, msg.TextBody)
	}
	for _, image := range msg.Inline {
		if err := message.EmbedReader(image.Filename, bytes.NewReader(image.Data),
			gomail.WithFileContentID("<"+image.ContentID+">"),
			gomail.WithFileContentType(gomail.ContentType(image.ContentType)),
		); err != nil {
			return nil, fmt.Errorf("embed %s: %w", image.Filename, err)
		}
	}
	return message, nil
}

func newClient(cfg *smtpConfig) (*gomail.Client, error) {
	options := []gomail.Option{
		gomail.WithPort(cfg.port),
		gomail.WithTimeout(sendTimeout),
	}
	switch cfg.security {
	case securityTLS: // implicit TLS (typically port 465)
		options = append(options, gomail.WithSSL())
	case securityNone:
		options = append(options, gomail.WithTLSPolicy(gomail.NoTLS))
	default: // starttls
		options = append(options, gomail.WithTLSPolicy(gomail.TLSMandatory))
	}
	if cfg.username != "" {
		options = append(options,
			gomail.WithSMTPAuth(gomail.SMTPAuthAutoDiscover),
			gomail.WithUsername(cfg.username),
			gomail.WithPassword(cfg.password),
		)
	}
	return gomail.NewClient(cfg.host, options...)
}

func truthy(value string) bool {
	switch strings.ToLower(value) {
	case "true", "1", "yes", "on":
		return true
	default:
		return false
	}
}
