package api

import (
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// Stream tokens come in two formats (docs/architecture/proxy-nodes.md,
// "Stream tokens"). Dependencies.StreamTokens is the one service that mints
// and verifies both; this file is where the router hands it to the parts
// that are not a handler field.

// streamReferenceVerifier verifies the stream token a media request names as
// its credential, in either format; without the token service, the
// shared-secret format under secret.
func (d Dependencies) streamReferenceVerifier(secret string) func(reference string) (*streamtoken.Claims, error) {
	tokens := d.StreamTokens
	return func(reference string) (*streamtoken.Claims, error) {
		return auth.VerifyStreamToken(tokens, secret, reference)
	}
}

// wireNodeStreamTokens gives the node control routes the token service:
// resolve verifies the tokens nodes pass through in both formats, and a
// proxy's configuration document carries the public keys. Without the
// service both stay as they were: HS256 under StreamSecret, and no keys.
func (d Dependencies) wireNodeStreamTokens(opts *nodecontrol.Options) {
	if d.StreamTokens == nil {
		return
	}
	opts.StreamTokens = d.StreamTokens
	opts.StreamTokenKeys = d.StreamTokens.PublicKeys
}
