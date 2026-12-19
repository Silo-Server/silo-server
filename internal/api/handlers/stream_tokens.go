package handlers

import (
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// verifiedStreamCard verifies a stream token in either format and decodes
// its reconstruction recipe, returning nil when the token is absent,
// unparseable or expired, or bound to a different session id.
//
// An Ed25519 token is always a proxy-egress token. Its card names that route,
// so the native serve handlers' egress guards refuse to rebuild or serve it
// from this server exactly as they refuse an HS256 token minted for a proxy.
func verifiedStreamCard(tokens *auth.StreamTokens, tokenStr, sessionID, secret string) (*playback.RecipeCard, *streamtoken.Claims) {
	if tokenStr == "" || secret == "" {
		return nil, nil
	}
	claims, err := auth.VerifyStreamToken(tokens, secret, tokenStr)
	if err != nil || claims.SessionID != sessionID {
		return nil, nil
	}
	card := playback.RecipeCardFromClaims(claims)
	return &card, claims
}

// verifiedStreamCard is verifiedStreamCard with the handler's token service
// and secret.
func (h *PlaybackHandler) verifiedStreamCard(tokenStr, sessionID string) (*playback.RecipeCard, *streamtoken.Claims) {
	return verifiedStreamCard(h.StreamTokens, tokenStr, sessionID, h.JWTSecret)
}

// verifiedStreamCard is verifiedStreamCard with the handler's token service
// and secret.
func (h *StreamHandler) verifiedStreamCard(tokenStr, sessionID string) (*playback.RecipeCard, *streamtoken.Claims) {
	return verifiedStreamCard(h.StreamTokens, tokenStr, sessionID, h.JWTSecret)
}

// signSessionTokenFor is signSessionToken for the proxy node the client will
// present the token to.
func (h *PlaybackHandler) signSessionTokenFor(node *nodepool.Node, card playback.RecipeCard, requireMediaAuth bool) string {
	if requireMediaAuth {
		return ""
	}
	return h.signStreamClaimsFor(node, card.ToClaims())
}

// signStreamClaimsFor is signStreamClaims for the proxy node the client will
// present the token to; a nil node is this server. A token that cannot be
// minted in the format the proxy verifies is "", never the other format, so
// the caller falls back to a route that does not cross that proxy.
func (h *PlaybackHandler) signStreamClaimsFor(node *nodepool.Node, claims streamtoken.Claims) string {
	if h.JWTSecret == "" {
		return ""
	}
	token, err := auth.SignStreamTokenFor(h.StreamTokens, h.JWTSecret, node, claims, playback.MaxTokenTTL)
	if err != nil {
		proxyID := 0
		if node != nil {
			proxyID = node.ID
		}
		slog.Warn("sign stream token failed", "error", err, "session", claims.SessionID, "playback_session_id", claims.SessionID, "proxy_node_id", proxyID)
		return ""
	}
	return token
}
