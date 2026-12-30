package apiv2

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
)

type fakeAdminPlaybackSessions struct {
	calls, lastLimit int
}

func (*fakeAdminPlaybackSessions) AdminPlaybackSessionsAvailable() bool { return true }
func (f *fakeAdminPlaybackSessions) ReadAdminPlaybackSessions(_ context.Context, query handlers.PlaybackSessionsQuery, after string, limit int) ([]handlers.AdminPlaybackSessionView, error) {
	f.calls++
	f.lastLimit = limit
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.FixedZone("offset", 3600))
	rows := []handlers.AdminPlaybackSessionView{
		{SessionID: "b", UserID: 7, ProfileID: "child", MediaFileID: 42, RequestedMediaFileID: 41, StartedAt: at, UpdatedAt: at, PositionUpdatedAt: new(at), RoutingExecutionNodeID: new(9), RoutingNetworkProvider: new("tailscale"), TargetAudioChannels: new(2), SourceAudioChannels: new(8), EffectivePlayMethod: "transcode", IsJellyfinClient: true, HasPlaybackControl: true},
		{SessionID: "a", UserID: 7, ProfileID: "primary", MediaFileID: 44, RequestedMediaFileID: 44, ClientIP: "127.0.0.1", StartedAt: at, UpdatedAt: at, MediaTransport: playback.MediaTransportDirectV3,
			Subtitle: &playback.SessionSubtitle{TrackID: "file:44:subtitle:2", Language: "en", Codec: "subrip", Format: "vtt", Source: "external", Delivery: "sidecar", HearingImpaired: true}},
	}
	slices.SortFunc(rows, func(a, b handlers.AdminPlaybackSessionView) int { return cmp.Compare(a.SessionID, b.SessionID) })
	out := []handlers.AdminPlaybackSessionView{}
	for _, row := range rows {
		if row.SessionID > after && (query.UserID == 0 || row.UserID == query.UserID) {
			out = append(out, row)
		}
	}
	return out[:min(len(out), limit+1)], nil
}

func (f *fakeAdminPlaybackSessions) ReadAdminPlaybackSummary(ctx context.Context, query handlers.PlaybackSessionsQuery, limit int) ([]handlers.AdminPlaybackSessionView, int, error) {
	rows, err := f.ReadAdminPlaybackSessions(ctx, query, "", 100)
	for i := range rows {
		rows[i].ClientIP = "192.0.2.1"
		rows[i].ClientUserAgent = "private-agent"
		rows[i].ProfileName = "Private profile"
	}
	return rows[:min(len(rows), limit)], len(rows), err
}

func adminSessionFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_playback_sessions", operationID: "listAdminPlaybackSessions", method: "GET", path: Prefix + "/admin/sessions", headers: bearer(adminToken), status: 200, schema: "#/components/schemas/CollectionAdminPlaybackSession", assertHeaders: []string{"Content-Type"}, scenario: "Diagnostic rows retain account/profile and chosen/requested file distinctions with canonical string IDs and instants."},
	}
}

// adminSessionEgressFixtureCases runs last so the request ids of every earlier
// fixture stay put.
func adminSessionEgressFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_playback_sessions_egress", operationID: "listAdminPlaybackSessions", method: "GET", path: Prefix + "/admin/sessions?include_egress=true", headers: bearer(adminToken), status: 200, schema: "#/components/schemas/CollectionAdminPlaybackSession", assertHeaders: []string{"Content-Type"}, scenario: "With include_egress, a row carries the viewer bytes the merged stream telemetry counted for it, without the relay hop between Silo's own nodes; a session telemetry has no record of omits egress."},
	}
}

type fakeAdminSessionEgress struct {
	view   streamtelemetry.EgressView
	status streamtelemetry.ViewCacheStatus
	reads  int
}

func (f *fakeAdminSessionEgress) SessionEgress(context.Context) (streamtelemetry.EgressView, streamtelemetry.ViewCacheStatus) {
	f.reads++
	return f.view, f.status
}

var egressFixtureAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func egressReport(publisher string, epoch int64, capturedAt time.Time, session string, role streamtelemetry.Role, bytes int64) streamtelemetry.Snapshot {
	return streamtelemetry.Snapshot{PublisherID: publisher, PublisherEpoch: epoch, Sequence: 4, CapturedAt: capturedAt,
		Sessions: []streamtelemetry.SessionView{{SessionID: session, Routes: []streamtelemetry.RouteActivityView{{Method: "GET", Pattern: "/api/v2/stream/{session_id}", Role: role, BytesAccepted: bytes}}}}}
}

// mergedSessionEgress serves what the view cache would for these publisher
// reports, merged by the real BuildGlobalView.
func mergedSessionEgress(distributed bool, reports ...streamtelemetry.Snapshot) *fakeAdminSessionEgress {
	set := streamtelemetry.PublisherSet{Snapshots: reports}
	for _, report := range reports {
		set.Members = append(set.Members, streamtelemetry.Member{PublisherID: report.PublisherID, LastHeartbeat: egressFixtureAt})
	}
	view := streamtelemetry.BuildGlobalView(set, egressFixtureAt, streamtelemetry.ViewParams{Freshness: time.Minute, MembershipTTL: 2 * time.Minute})
	egress := view.Egress()
	egress.Distributed = distributed
	return &fakeAdminSessionEgress{view: egress, status: streamtelemetry.ViewCacheStatus{Available: true, RefreshedAt: egressFixtureAt}}
}

// fixtureSessionEgress merges two publishers' reports for session a, as an API
// server and a transcode node would send them: 1000 bytes to the viewer and a
// 500-byte relay hop between the two, which must not count. Session b has no
// telemetry.
func fixtureSessionEgress() *fakeAdminSessionEgress {
	return mergedSessionEgress(true,
		egressReport("api-1", 1, egressFixtureAt, "a", streamtelemetry.RoleViewerEgress, 1000),
		egressReport("transcode-1", 2, egressFixtureAt, "a", streamtelemetry.RoleInternalRelay, 500))
}
