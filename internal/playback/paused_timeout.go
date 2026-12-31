package playback

import (
	"strconv"
	"strings"
	"time"
)

// The server setting that ends a native session left paused too long, and
// the value that applies while it has no stored value. The admin settings
// defaults and validation reference these so the settings form and the
// runtime agree. Zero turns the timeout off.
const (
	PausedSessionTimeoutSettingKey     = "playback.paused_session_timeout_minutes"
	DefaultPausedSessionTimeoutMinutes = 15
	MaxPausedSessionTimeoutMinutes     = 1440
)

// CastReceiverSinkV3 is output.current_sink for a play a Cast receiver
// renders. The sender keeps it going without the viewer, so the paused
// timeout exempts it.
const CastReceiverSinkV3 = "cast_receiver"

// NotInOpenWatchTogetherRoomSQL holds for lifecycle row lc when no open
// Watch Together room lists its session as a member. A room whose runtime
// holds no members object (JSON null for a nil map, or any other type) has
// none, instead of failing the whole statement. Open rooms are named by
// phase so the (phase, created_at) index skips ended rooms, which are kept.
// The paused timeout's sweep and its claim both use it to exempt members.
const NotInOpenWatchTogetherRoomSQL = `NOT EXISTS (SELECT 1 FROM watch_together_rooms r,
	jsonb_each(CASE WHEN jsonb_typeof(r.runtime->'members') = 'object' THEN r.runtime->'members' ELSE '{}'::jsonb END) m
	WHERE r.phase IN ('lobby', 'playing') AND m.value->>'session_id' = lc.session_id::text)`

// LeftBehindSQL holds for lifecycle row lc and its attempt a when the session
// was left behind: its last report was a pause, nothing has been heard from
// its player or sent to it for $1 seconds, and its device has started another
// native session since that last report. Only the apps that run one player per
// device count: a browser's tabs share a device, and one it froze is silent but
// not gone. The other session must come from the same app too: an iPad set up
// from an iPhone's backup can carry its device id, but names itself Silo iPad.
// A Cast receiver's play and a member of an open Watch Together room
// are exempt, as from the paused timeout. The lifecycle sweep and its claim
// both use it.
//
// Times are the database's: started_at is a server's clock, so the other
// session's start is its attempt's created_at.
const LeftBehindSQL = `lc.frontend = 'native' AND lc.state = 'paused'
	AND a.expires_at > NOW() AND a.stopped_at IS NULL
	AND COALESCE((a.last_sample->>'is_paused')::boolean, false)
	AND GREATEST(a.updated_at, lc.updated_at, lc.activity_at) < NOW() - make_interval(secs => $1)
	AND COALESCE(a.normalized_request #>> '{client_playback_context,output,current_sink}', '') <> '` + CastReceiverSinkV3 + `'
	AND LOWER(lc.start_facts->>'device_platform') IN ('ios', 'tvos', 'android', 'android-tv', 'roku')
	AND EXISTS (SELECT 1 FROM playback_v3_attempts newer
		JOIN playback_session_lifecycle nl ON nl.session_id = newer.session_id AND nl.frontend = 'native'
		WHERE newer.user_id = lc.user_id AND newer.session_id <> lc.session_id
		  AND newer.created_at > GREATEST(a.updated_at, lc.updated_at)
		  AND nl.start_facts->>'device_id' = NULLIF(lc.start_facts->>'device_id', '')
		  AND nl.start_facts->>'client_name' IS NOT DISTINCT FROM lc.start_facts->>'client_name')
	AND ` + NotInOpenWatchTogetherRoomSQL

// ParsePausedSessionTimeout resolves a stored paused-session timeout. An
// empty or unreadable value takes the default, so a row the admin never saved
// still ends sessions; zero (or less) disables the timeout, and a value past
// the maximum is held to it.
func ParsePausedSessionTimeout(raw string) time.Duration {
	minutes := DefaultPausedSessionTimeoutMinutes
	if configured, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
		minutes = min(max(configured, 0), MaxPausedSessionTimeoutMinutes)
	}
	return time.Duration(minutes) * time.Minute
}
