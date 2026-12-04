package abs

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// keysOf returns the sorted keys of a JSON object.
func keysOf(t *testing.T, raw []byte) []string {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return slices.Sorted(maps.Keys(obj))
}

// eventNames returns the names of msgs.
func eventNames(msgs []SocketMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Event)
	}
	return out
}

// Each change through the ABS API publishes the event SocketAuthority would
// send, to the same audience and with the same payload shape: user_updated
// (built per recipient) for MeController's progress and continue-listening
// changes, user_item_progress_updated for a play's syncs, and
// user_stream_update and user_session_closed around a play.
func TestSocketEventsFollowSocketAuthority(t *testing.T) {
	c := newABSRouterClient(t)
	self := principalAudience("1", "p1")
	since := func(n int) []SocketMessage { return c.pub.messages()[n:] }

	mark := len(c.pub.messages())
	c.expect(http.MethodPatch, "/api/me/progress/book", `{"currentTime":100,"duration":300}`, http.StatusOK, "OK")
	c.expect(http.MethodPatch, "/api/me/progress/batch/update", `[{"libraryItemId":"book","currentTime":120},{"libraryItemId":"missing","currentTime":1}]`, http.StatusOK, "OK")
	for _, m := range since(mark) {
		if m.Event != socketUserUpdated || m.To != self || len(m.Data) != 0 || len(m.ContentIDs) != 0 {
			t.Fatalf("progress change published %+v; want a user_updated for the profile, built per recipient", m)
		}
	}
	if got := eventNames(since(mark)); len(got) != 2 {
		t.Fatalf("PATCH and batch update published %v; want one user_updated each", got)
	}

	mark = len(c.pub.messages())
	body := c.expect(http.MethodPost, "/api/items/book/play",
		`{"deviceInfo":{"deviceId":"phone-1","manufacturer":"Acme","model":"P9","sdkVersion":34,"clientVersion":"0.14.2"}}`, http.StatusOK, "")
	var play struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &play); err != nil {
		t.Fatal(err)
	}
	started := since(mark)
	if len(started) != 1 || started[0].Event != socketStreamUpdate || started[0].To.Kind != SocketToAdmins {
		t.Fatalf("play published %+v; want user_stream_update to administrators", started)
	}
	assertStreamUpdate(t, started[0].Data, play.ID)

	mark = len(c.pub.messages())
	c.expect(http.MethodPost, "/api/session/"+play.ID+"/sync", `{"currentTime":130,"timeListened":5}`, http.StatusOK, "OK")
	synced := since(mark)
	if len(synced) != 1 || synced[0].Event != socketItemProgressUpdated || synced[0].To != self {
		t.Fatalf("sync published %+v; want user_item_progress_updated for the profile", synced)
	}
	if got, want := keysOf(t, synced[0].Data), []string{"data", "deviceDescription", "id", "sessionId"}; !slices.Equal(got, want) {
		t.Fatalf("user_item_progress_updated keys = %v; want %v", got, want)
	}
	var progress itemProgressEvent
	if err := json.Unmarshal(synced[0].Data, &progress); err != nil {
		t.Fatal(err)
	}
	if progress.ID != ProgressID("1", "p1", "book") || progress.SessionID != play.ID || progress.Data["libraryItemId"] != "book" ||
		progress.Data["currentTime"] != 130.0 || progress.Data["id"] != progress.ID || progress.DeviceDescription == "" {
		t.Fatalf("user_item_progress_updated = %+v", progress)
	}

	mark = len(c.pub.messages())
	c.expect(http.MethodPost, "/api/session/"+play.ID+"/close", `{"currentTime":140,"timeListened":5}`, http.StatusOK, "OK")
	closed := c.pub.waitForCount(t, mark+3)[mark:]
	if got, want := eventNames(closed), []string{socketItemProgressUpdated, socketSessionClosed, socketStreamUpdate}; !slices.Equal(got, want) {
		t.Fatalf("close published %v; want %v", got, want)
	}
	if closed[1].To != self || string(closed[1].Data) != `"`+play.ID+`"` {
		t.Fatalf("user_session_closed = %+v; want the session id to the profile", closed[1])
	}
	assertStreamUpdate(t, closed[2].Data, play.ID)

	// Hiding a progress row reports the change once; hiding it again, like
	// ABS, reports nothing.
	mark = len(c.pub.messages())
	id := ProgressID("1", "p1", "book")
	c.expect(http.MethodGet, "/api/me/progress/"+id+"/remove-from-continue-listening", "", http.StatusOK, "")
	c.expect(http.MethodGet, "/api/me/progress/"+id+"/remove-from-continue-listening", "", http.StatusOK, "")
	c.expect(http.MethodDelete, "/api/me/progress/"+id, "", http.StatusOK, "OK")
	if got, want := eventNames(since(mark)), []string{socketUserUpdated, socketUserUpdated}; !slices.Equal(got, want) {
		t.Fatalf("hide, hide again and delete published %v; want %v", got, want)
	}
}

// assertStreamUpdate checks a user_stream_update payload against
// User.toJSONForPublic with the session's toJSONForClient, which ABS sends
// without its library item.
func assertStreamUpdate(t *testing.T, raw []byte, sessionID string) {
	t.Helper()
	if got, want := keysOf(t, raw), []string{"createdAt", "id", "lastSeen", "session", "type", "username"}; !slices.Equal(got, want) {
		t.Fatalf("user_stream_update keys = %v; want %v", got, want)
	}
	var update struct {
		ID      string         `json:"id"`
		Session map[string]any `json:"session"`
	}
	if err := json.Unmarshal(raw, &update); err != nil {
		t.Fatal(err)
	}
	if update.ID != "1" || update.Session["id"] != sessionID || update.Session["libraryItem"] != nil {
		t.Fatalf("user_stream_update = %s; want the user with session %s and no library item", raw, sessionID)
	}
	if _, ok := update.Session["audioTracks"]; !ok {
		t.Fatalf("user_stream_update session = %v; want toJSONForClient's audioTracks", update.Session)
	}
}

// A socket's auth event accepts what the HTTP routes accept and refuses the
// rest with SocketAuthority's auth_failed messages.
func TestAuthenticateSocket(t *testing.T) {
	c := newABSRouterClient(t)
	ctx := context.Background()

	p, err := c.h.AuthenticateSocket(ctx, c.token)
	if err != nil {
		t.Fatalf("AuthenticateSocket(access token): %v", err)
	}
	if p.UserID != "1" || p.ProfileID != "p1" || p.Admin || !slices.Equal(p.Libraries, []string{"7"}) || p.Public.ID != "1" || p.Public.Type != "user" {
		t.Fatalf("principal = %+v; want profile p1 of account 1, a user who may open library 7", p)
	}

	secret := []byte("test-secret-32-bytes-aaaaaaaaaaaaa")
	expired, err := issueJWT(secret, Claims{Type: tokenTypeAccess, UserID: "1", ProfileID: "p1", JTI: "old",
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute))}})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := ParseToken(secret, c.token)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, token, want string
		before            func()
	}{
		{name: "garbage", token: "not-a-token", want: "Invalid token"},
		{name: "empty", token: "", want: "Invalid token"},
		{name: "expired", token: expired, want: "Token expired"},
		{name: "api key without key support", token: "sa_unknown", want: "Invalid API key"},
		// The profile check bearerAuth applies on HTTP: a PIN set or changed
		// since sign-in refuses the token.
		{name: "profile no longer verified", token: c.token, want: "Invalid token", before: func() {
			c.h.deps.ProfileVerifier = &pinVerifier{revision: 99}
		}},
		{name: "revoked", token: c.token, want: "Invalid token", before: func() {
			c.h.deps.ProfileVerifier = nil
			_ = c.tokens.RevokeTokenByJTI(ctx, claims.JTI)
		}},
	} {
		if tc.before != nil {
			tc.before()
		}
		_, err := c.h.AuthenticateSocket(ctx, tc.token)
		var refused *SocketAuthError
		if !errors.As(err, &refused) || refused.Message != tc.want {
			t.Errorf("%s: err = %v; want auth_failed %q", tc.name, err, tc.want)
		}
	}
}

// RecheckSocket keeps a sign-in whose access token has expired since, as
// SocketAuthority checks expiry only at sign-in, and refuses one whose
// profile no longer verifies or whose token was revoked.
func TestRecheckSocket(t *testing.T) {
	c := newABSRouterClient(t)
	ctx := context.Background()
	p, err := c.h.AuthenticateSocket(ctx, c.token)
	if err != nil {
		t.Fatalf("AuthenticateSocket: %v", err)
	}
	claims, err := ParseToken([]byte("test-secret-32-bytes-aaaaaaaaaaaaa"), c.token)
	if err != nil {
		t.Fatal(err)
	}
	c.tokens.mu.Lock()
	row := c.tokens.tokens[claims.JTI]
	row.ExpiresAt = time.Now().Add(-time.Minute)
	c.tokens.tokens[claims.JTI] = row
	c.tokens.mu.Unlock()
	if q, err := c.h.RecheckSocket(ctx, p); err != nil || q.UserID != "1" || q.ProfileID != "p1" || !slices.Equal(q.Libraries, []string{"7"}) {
		t.Fatalf("recheck of an expired token = %+v, %v; want profile p1 still signed in", q, err)
	}

	refused := func(name string) {
		t.Helper()
		var authErr *SocketAuthError
		if _, err := c.h.RecheckSocket(ctx, p); !errors.As(err, &authErr) || authErr.Message != "Invalid token" {
			t.Fatalf("%s: recheck err = %v; want auth_failed \"Invalid token\"", name, err)
		}
	}
	c.h.deps.ProfileVerifier = &pinVerifier{revision: 99}
	refused("profile no longer verified")
	c.h.deps.ProfileVerifier = nil
	_ = c.tokens.RevokeTokenByJTI(ctx, claims.JTI)
	refused("revoked")
}

// A payload built per recipient reflects what that user may see: the user
// object, and an item only when the user sees the book.
func TestSocketPayloadPerRecipient(t *testing.T) {
	c := newABSRouterClient(t)
	ctx := context.Background()
	p, err := c.h.AuthenticateSocket(ctx, c.token)
	if err != nil {
		t.Fatal(err)
	}
	to := principalAudience("1", "p1")

	user, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: socketUserUpdated, To: to})
	if u, isUser := user.(absUser); !ok || !isUser || u.ID != "1" {
		t.Fatalf("user_updated payload = %#v, %v; want the user object", user, ok)
	}
	if _, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: socketUserUpdated, To: to, ContentIDs: []string{"a-movie"}}); ok {
		t.Fatal("a native change to an item that is no book the user sees sent user_updated")
	}
	if _, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: socketUserUpdated, To: to, ContentIDs: []string{"a-movie", "book"}}); !ok {
		t.Fatal("a native change to a book the user sees sent nothing")
	}

	item, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: SocketItemUpdated, ContentIDs: []string{"book"}})
	if li, isItem := item.(LibraryItem); !ok || !isItem || li.ID != "book" || li.LibraryID != "7" {
		t.Fatalf("item_updated payload = %#v, %v; want the expanded book", item, ok)
	}
	if _, ok := c.h.SocketPayload(ctx, p, SocketMessage{Event: SocketItemUpdated, ContentIDs: []string{"hidden"}}); ok {
		t.Fatal("item_updated for a book the user cannot see sent a payload")
	}
}

// rss_feed_open and rss_feed_closed carry Feed.toOldJSONMinified.
func TestRSSFeedEventHasABSShape(t *testing.T) {
	about := "About it"
	f := RSSFeed{ID: "feed-1", EntityType: FeedEntityLibraryItem, EntityID: "book", Slug: "my-book", Title: "The Book", Description: &about}
	raw, err := json.Marshal(rssFeedMinified(f))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := keysOf(t, raw), []string{"entityId", "entityType", "feedUrl", "id", "meta"}; !slices.Equal(got, want) {
		t.Fatalf("feed keys = %v; want %v", got, want)
	}
	var feed struct {
		EntityType string          `json:"entityType"`
		FeedURL    string          `json:"feedUrl"`
		Meta       json.RawMessage `json:"meta"`
	}
	if err := json.Unmarshal(raw, &feed); err != nil {
		t.Fatal(err)
	}
	if got, want := keysOf(t, feed.Meta), []string{"description", "ownerEmail", "ownerName", "preventIndexing", "title"}; !slices.Equal(got, want) {
		t.Fatalf("feed meta keys = %v; want %v", got, want)
	}
	if feed.EntityType != "libraryItem" || feed.FeedURL != "/feed/my-book" {
		t.Fatalf("feed = %s", raw)
	}
}
