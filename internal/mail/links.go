package mail

import (
	"context"
	"strings"

	"github.com/Silo-Server/silo-server/internal/branding"
	"github.com/Silo-Server/silo-server/internal/publicurl"
)

// Settings that decide the address links use. internal/config names the same
// keys, but importing it here would be a cycle.
const (
	keyPublicURL                 = "server.public_url"
	keyPublicURLPrivateConfirmed = "server.public_url_private_confirmed"
	keyPublicURLPrivateKept      = "server.public_url_private_kept"
)

// AccountLinkBase is the origin that emails and account links (invitations,
// password resets, sign-in links) are built on: the server.public_url
// setting, else fallback. Empty, so no link can be made, when neither is set,
// when only the server itself can open the address, and while a home network or
// VPN address waits for an administrator to confirm it.
func AccountLinkBase(ctx context.Context, settings SettingReader, fallback string) string {
	read := func(key string) string {
		if settings == nil {
			return ""
		}
		value, err := settings.Get(ctx, key)
		if err != nil {
			return ""
		}
		return publicurl.Canonical(value)
	}
	base := read(keyPublicURL)
	if base == "" {
		base = publicurl.Canonical(fallback)
	}
	var approval publicurl.Approval
	if publicurl.Classify(base) == publicurl.ReachPrivate {
		approval = publicurl.Approval{Confirmed: read(keyPublicURLPrivateConfirmed), Kept: read(keyPublicURLPrivateKept)}
	}
	if !approval.LinksAllowed(base) {
		return ""
	}
	return base
}

// AccountLink is the address of the web screen at path that redeems a
// one-time token, such as a password reset or an invitation. The token is the
// URL fragment, which browsers never send to the server, so it stays out of
// the access logs and Referer headers of anything in front of Silo.
func AccountLink(base, path, token string) string {
	return base + path + "#" + token
}

// ServerName is the branded server name account emails and their landing
// screens show, defaulting to "Silo".
func ServerName(ctx context.Context, settings SettingReader) string {
	if settings != nil {
		if name, err := settings.Get(ctx, branding.KeyServerName); err == nil {
			if name = strings.TrimSpace(name); name != "" {
				return name
			}
		}
	}
	return branding.DefaultServerName
}
