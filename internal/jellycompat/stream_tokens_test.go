package jellycompat

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// A Jellyfin client's proxy redirect carries the token the proxy verifies:
// Ed25519, bound to the proxy's row and sealed under its node key, never the
// shared-secret token.
func TestProxyRedirectTokenIsTheProxysEd25519Token(t *testing.T) {
	const secret, nodeKey = "test-secret", "snk1_61_compat-proxy-node-key"
	tokens := auth.NewStreamTokens(func() string { return secret }, func(id int) (string, error) {
		if id == 61 {
			return nodeKey, nil
		}
		return "", nodepool.ErrNoNodeKey
	})
	keys, err := auth.ParseStreamSigningKeys(auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{5}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.SetKeys(keys); err != nil {
		t.Fatal(err)
	}
	keyed := &nodepool.Node{ID: 61, Type: nodepool.NodeTypeProxy, URL: "http://proxy-keyed"}

	h := &PlaybackHandler{JWTSecret: secret, StreamTokens: tokens, NodeKeys: nodeauthtest.SameKey(secret)}
	file := &models.MediaFile{FilePath: "/media/movie.mkv"}
	session := &Session{StreamAppUserID: 7, ProfileID: "profile-1"}
	redirect := func(proxy *nodepool.Node, method string) string {
		t.Helper()
		location, err := h.buildProxyRedirectURL("play-1", "upstream-1", method, file, PlaybackMediaSource{FileID: 42}, session, time.Now(), "http://transcode-1", 0, proxy, netaccess.Path{})
		if err != nil {
			t.Fatal(err)
		}
		_, rest, _ := strings.Cut(strings.TrimPrefix(location, proxy.URL+"/stream/"), "/")
		token, _, _ := strings.Cut(rest, "/")
		token, _, _ = strings.Cut(token, "?")
		return token
	}
	own := streamtoken.NewProxyVerifier(tokens.PublicKeys, func() (int, bool) { return 61, true }, func() string { return nodeKey })
	for _, method := range []string{string(playback.PlayDirect), string(playback.PlayRemux), string(playback.PlayTranscode)} {
		t.Run(method, func(t *testing.T) {
			token := redirect(keyed, method)
			if _, err := streamtoken.Verify(token, secret); err == nil {
				t.Fatal("the keyed proxy's token verifies with the shared secret")
			}
			claims, err := own.Verify(token)
			if err != nil {
				t.Fatalf("the keyed proxy does not verify its token: %v", err)
			}
			if claims.MediaPath != file.FilePath || claims.SessionID != "upstream-1" || claims.RoutingEgressNodeID != 61 {
				t.Fatalf("claims = %+v", claims)
			}
			// The core, asked by the transcode node the proxy relays to,
			// verifies the same token.
			if core, err := tokens.Verify(token); err != nil || core.MediaPath != file.FilePath {
				t.Fatalf("the core does not verify the token: %v", err)
			}
		})
	}
}
