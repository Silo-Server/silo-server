package apiv2

import (
	"context"
	"errors"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type AdminDashboardInsightsService interface {
	ReadAdminTimeseries(context.Context, int, bool) (*handlers.AdminTimeseries, error)
	ReadAdminPlaybackActivity(context.Context, int, bool) (*handlers.AdminPlaybackActivity, error)
	ReadAdminTopActivity(context.Context, int, int, bool) (*handlers.AdminTopActivity, error)
	ReadAdminDownloadsStats(context.Context, int, bool) (*handlers.AdminDownloadsStats, error)
}
type AdminDashboardWindowInput struct {
	Hours   int  `query:"hours" minimum:"1" maximum:"744" default:"24" doc:"Window length in hours (1 to 744, up to 31 days)."`
	Refresh bool `query:"refresh" default:"false" doc:"Invalidate the cached aggregate before reading; ignored for scoped API keys."`
}
type AdminDashboardTopInput struct {
	Days    int  `query:"days" minimum:"1" maximum:"30" default:"7"`
	Limit   int  `query:"limit" minimum:"1" maximum:"25" default:"10"`
	Refresh bool `query:"refresh" default:"false" doc:"Invalidate the cached aggregate before reading; ignored for scoped API keys."`
}
type AdminDashboardDownloadsInput struct {
	Limit   int  `query:"limit" minimum:"1" maximum:"25" default:"10"`
	Refresh bool `query:"refresh" default:"false" doc:"Invalidate the cached aggregate before reading; ignored for scoped API keys."`
}

// cacheRefresh honors a refresh request from administrators only. A scoped API
// key reads the shared cached aggregate, so a monitoring tool polling these
// reads cannot force the aggregate queries on every call.
func cacheRefresh(ctx context.Context, requested bool) bool {
	return requested && !scopedAPIKey(ctx)
}

type AdminDashboardTimeseriesPoint struct {
	T                  Instant                       `json:"t" doc:"Start of the bucket in UTC."`
	Streams            int64                         `json:"streams" doc:"Peak concurrent playback sessions in the bucket."`
	Direct             int64                         `json:"direct" doc:"Peak direct-play sessions in the bucket; taken independently of streams and may come from a different minute. Use streams_by_method to stack methods."`
	Remux              int64                         `json:"remux" doc:"Peak remux sessions in the bucket; taken independently of streams. Use streams_by_method to stack methods."`
	Transcode          int64                         `json:"transcode" doc:"Peak transcode sessions in the bucket; taken independently of streams. Use streams_by_method to stack methods."`
	EgressKbps         int64                         `json:"egress_kbps" doc:"Peak viewer-facing Silo egress in kbps for the bucket, summing API stream telemetry and enabled healthy stream nodes with internal relay hops excluded."`
	DownloadEgressKbps int64                         `json:"download_egress_kbps" doc:"Peak API file-transfer egress subset in kbps (offline and direct downloads, ebook/audiobook fetches, theme audio, bandwidth probes). Proxy nodes do not split downloads out. Past a 2-hour window this peak can come from a different minute than egress_kbps, so do not subtract them to derive playback rate."`
	EgressBySource     map[string]int64              `json:"egress_by_source" doc:"egress_kbps split by egress_sources key, from the bucket's peak-egress minute. Egress no listed source accounts for, such as minutes sampled before per-source rows existed, is egress_kbps minus the sum of these values."`
	StreamsByMethod    AdminDashboardStreamsByMethod `json:"streams_by_method" doc:"streams split by play method, from the bucket's peak-streams minute, so the parts add up to no more than streams and can be stacked. direct, remux and transcode on the point are each their own peak and may come from different minutes. Sessions with any other play method are streams minus the sum of these values."`
}
type AdminDashboardStreamsByMethod struct {
	Direct    int64 `json:"direct" doc:"Direct-play sessions during the bucket's peak-streams minute."`
	Remux     int64 `json:"remux" doc:"Remux sessions during the bucket's peak-streams minute."`
	Transcode int64 `json:"transcode" doc:"Transcode sessions during the bucket's peak-streams minute."`
}
type AdminDashboardEgressSource struct {
	Key         string `json:"key" doc:"The key used in a point's egress_by_source: \"api\" or \"node:<node_id>\"."`
	Kind        string `json:"kind" enum:"api,node" doc:"api is every API server process together; node is one stream node."`
	NodeID      *ID    `json:"node_id,omitempty" doc:"The stream node, for kind node."`
	Name        string `json:"name" doc:"Display name. A node deleted since it was sampled is named \"Removed node <id>\"."`
	EgressBytes int64  `json:"egress_bytes" doc:"Data this source served over the whole window, integrated from every sampled minute like the window's egress_bytes. Rank sources by this rather than by the per-point split, which shows only each bucket's peak minute."`
}
type AdminDashboardTimeseries struct {
	ResolutionSeconds   int                             `json:"resolution_seconds" doc:"Bucket width in seconds chosen for the requested window (60 for <=2h, 300 for <=48h, 1800 for <=336h, 7200 wider)."`
	From                Instant                         `json:"from" doc:"Start of the requested window in UTC."`
	To                  Instant                         `json:"to" doc:"End of the requested window in UTC."`
	OldestSampleAt      NullableInstant                 `json:"oldest_sample_at" doc:"Timestamp of the oldest retained minute sample, or null until the first sample is written."`
	EgressBytes         int64                           `json:"egress_bytes" doc:"Total viewer-facing egress served over the window in bytes, integrated from every sampled minute rather than from peak-per-bucket points."`
	DownloadEgressBytes int64                           `json:"download_egress_bytes" doc:"Total API file-transfer egress over the window in bytes, integrated from every sampled minute; subset of egress_bytes."`
	EgressSources       []AdminDashboardEgressSource    `json:"egress_sources" doc:"Every source with samples in the window, which covers every key a point's egress_by_source uses; the API source first, then nodes by name."`
	Points              []AdminDashboardTimeseriesPoint `json:"points" doc:"Sampled buckets in ascending time order; buckets with no sample are omitted rather than zero-filled. Wider buckets report per-column peak minutes."`
}
type AdminDashboardTimeseriesOutput struct{ Body AdminDashboardTimeseries }
type AdminDashboardPlaybackBucket struct {
	Hour      Instant `json:"hour"`
	Direct    int64   `json:"direct"`
	Remux     int64   `json:"remux"`
	Transcode int64   `json:"transcode"`
}
type AdminDashboardPlaybackActivity struct {
	Hours             int                            `json:"hours"`
	BucketSeconds     int                            `json:"bucket_seconds"`
	From              Instant                        `json:"from"`
	To                Instant                        `json:"to"`
	Buckets           []AdminDashboardPlaybackBucket `json:"buckets"`
	Reliability       AdminPlaybackReliability       `json:"reliability"`
	ProfilesActive24h int64                          `json:"profiles_active_24h"`
}
type AdminDashboardPlaybackActivityOutput struct {
	Body AdminDashboardPlaybackActivity
}
type AdminDashboardTopProfile struct {
	UserID       ID     `json:"user_id"`
	Username     string `json:"username"`
	ProfileID    ID     `json:"profile_id"`
	ProfileName  string `json:"profile_name" doc:"Current display name of the profile; its latest recorded name, or the profile id, when the current name is unavailable"`
	Plays        int64  `json:"plays"`
	TotalSeconds int64  `json:"total_seconds"`
}
type AdminDashboardTopActivity struct {
	Days     int                        `json:"days"`
	Limit    int                        `json:"limit"`
	Titles   []AdminTopTitle            `json:"titles"`
	Profiles []AdminDashboardTopProfile `json:"profiles"`
}
type AdminDashboardTopActivityOutput struct{ Body AdminDashboardTopActivity }
type AdminDashboardDownloadsUser struct {
	UserID     ID     `json:"user_id"`
	Username   string `json:"username"`
	Downloads  int64  `json:"downloads"`
	TotalBytes int64  `json:"total_bytes"`
}
type AdminDashboardDownloadsStats struct {
	UsersWithDownloads    int64                         `json:"users_with_downloads"`
	ActiveDownloads       int64                         `json:"active_downloads"`
	TotalBytes            int64                         `json:"total_bytes"`
	DownloadsStarted24h   int64                         `json:"downloads_started_24h"`
	DownloadsCompleted24h int64                         `json:"downloads_completed_24h"`
	Limit                 int                           `json:"limit"`
	TopUsers              []AdminDashboardDownloadsUser `json:"top_users"`
}
type AdminDashboardDownloadsOutput struct{ Body AdminDashboardDownloadsStats }

func adminDashboardInsightProblem(err error) error {
	if errors.Is(err, handlers.ErrAdminDashboardUnavailable) {
		return unavailable("dashboard statistics")
	}
	return NewProblem(TypeInternalError, "Dashboard statistics could not be read")
}
func registerAdminDashboardInsights(reg *Registry) {
	op := func(path, id, summary string) Operation {
		return Operation{Operation: humaOp("GET", Prefix+"/admin/stats/"+path, id, "admin-observability", summary), Class: ClassActingAdmin, ServiceBacked: true}
	}
	Register(reg, op("timeseries", "getAdminDashboardTimeseries", "Read sampled stream counts and egress with the existing database window and bucket resolution."), func(ctx context.Context, in *AdminDashboardWindowInput) (*AdminDashboardTimeseriesOutput, error) {
		if reg.deps.AdminDashboardInsights == nil {
			return nil, unavailable("dashboard statistics")
		}
		s, err := reg.deps.AdminDashboardInsights.ReadAdminTimeseries(ctx, in.Hours, cacheRefresh(ctx, in.Refresh))
		if err != nil || s == nil {
			return nil, adminDashboardInsightProblem(err)
		}
		body := AdminDashboardTimeseries{ResolutionSeconds: s.ResolutionSeconds, From: NewInstant(s.From), To: NewInstant(s.To), EgressBytes: s.EgressBytes, DownloadEgressBytes: s.DownloadEgressBytes, EgressSources: make([]AdminDashboardEgressSource, 0, len(s.EgressSources)), Points: make([]AdminDashboardTimeseriesPoint, 0, len(s.Points))}
		for _, source := range s.EgressSources {
			wire := AdminDashboardEgressSource{Key: source.Key, Kind: source.Kind, Name: source.Name, EgressBytes: source.EgressBytes}
			if source.Kind == handlers.EgressSourceKindNode {
				wire.NodeID = new(IDFromInt(int64(source.NodeID)))
			}
			body.EgressSources = append(body.EgressSources, wire)
		}
		if s.OldestSampleAt != nil {
			body.OldestSampleAt = NullableInstant{Valid: true, Time: NewInstant(*s.OldestSampleAt)}
		}
		for _, p := range s.Points {
			body.Points = append(body.Points, AdminDashboardTimeseriesPoint{T: NewInstant(p.T), Streams: p.Streams, Direct: p.Direct, Remux: p.Remux, Transcode: p.Transcode, EgressKbps: p.EgressKbps, DownloadEgressKbps: p.DownloadEgressKbps, EgressBySource: egressBySourceOf(p.EgressBySource), StreamsByMethod: AdminDashboardStreamsByMethod{Direct: p.StreamsByMethod.Direct, Remux: p.StreamsByMethod.Remux, Transcode: p.StreamsByMethod.Transcode}})
		}
		return &AdminDashboardTimeseriesOutput{Body: body}, nil
	})
	Register(reg, op("playback-activity", "getAdminDashboardPlaybackActivity", "Read playback method buckets, finalized-session reliability, and rolling active profiles."), func(ctx context.Context, in *AdminDashboardWindowInput) (*AdminDashboardPlaybackActivityOutput, error) {
		if reg.deps.AdminDashboardInsights == nil {
			return nil, unavailable("dashboard statistics")
		}
		s, err := reg.deps.AdminDashboardInsights.ReadAdminPlaybackActivity(ctx, in.Hours, cacheRefresh(ctx, in.Refresh))
		if err != nil || s == nil {
			return nil, adminDashboardInsightProblem(err)
		}
		body := AdminDashboardPlaybackActivity{Hours: s.Hours, BucketSeconds: s.BucketSeconds, From: NewInstant(s.From), To: NewInstant(s.To), Reliability: AdminPlaybackReliability(s.Reliability), ProfilesActive24h: s.ProfilesActive24h, Buckets: make([]AdminDashboardPlaybackBucket, 0, len(s.Buckets))}
		for _, b := range s.Buckets {
			body.Buckets = append(body.Buckets, AdminDashboardPlaybackBucket{Hour: NewInstant(b.Hour), Direct: b.Direct, Remux: b.Remux, Transcode: b.Transcode})
		}
		return &AdminDashboardPlaybackActivityOutput{Body: body}, nil
	})
	Register(reg, op("top-activity", "getAdminDashboardTopActivity", "Read bounded title and household-profile leaderboards from existing watch history aggregates."), func(ctx context.Context, in *AdminDashboardTopInput) (*AdminDashboardTopActivityOutput, error) {
		if reg.deps.AdminDashboardInsights == nil {
			return nil, unavailable("dashboard statistics")
		}
		s, err := reg.deps.AdminDashboardInsights.ReadAdminTopActivity(ctx, in.Days, in.Limit, cacheRefresh(ctx, in.Refresh))
		if err != nil || s == nil {
			return nil, adminDashboardInsightProblem(err)
		}
		body := AdminDashboardTopActivity{Days: s.Days, Limit: s.Limit, Titles: make([]AdminTopTitle, 0, len(s.Titles)), Profiles: make([]AdminDashboardTopProfile, 0, len(s.Profiles))}
		for _, title := range s.Titles {
			body.Titles = append(body.Titles, AdminTopTitle(title))
		}
		for _, p := range s.Profiles {
			body.Profiles = append(body.Profiles, AdminDashboardTopProfile{UserID: IDFromInt(int64(p.UserID)), Username: p.Username, ProfileID: ID(p.ProfileID), ProfileName: p.ProfileName, Plays: p.Plays, TotalSeconds: p.TotalSeconds})
		}
		return &AdminDashboardTopActivityOutput{Body: body}, nil
	})
	Register(reg, op("downloads", "getAdminDashboardDownloadsStats", "Read account-level managed-download counts and bounded top users, retaining existing lifecycle definitions."), func(ctx context.Context, in *AdminDashboardDownloadsInput) (*AdminDashboardDownloadsOutput, error) {
		if reg.deps.AdminDashboardInsights == nil {
			return nil, unavailable("dashboard statistics")
		}
		s, err := reg.deps.AdminDashboardInsights.ReadAdminDownloadsStats(ctx, in.Limit, cacheRefresh(ctx, in.Refresh))
		if err != nil || s == nil {
			return nil, adminDashboardInsightProblem(err)
		}
		body := AdminDashboardDownloadsStats{UsersWithDownloads: s.UsersWithDownloads, ActiveDownloads: s.ActiveDownloads, TotalBytes: s.TotalBytes, DownloadsStarted24h: s.DownloadsStarted24h, DownloadsCompleted24h: s.DownloadsCompleted24h, Limit: s.Limit, TopUsers: make([]AdminDashboardDownloadsUser, 0, len(s.TopUsers))}
		for _, u := range s.TopUsers {
			body.TopUsers = append(body.TopUsers, AdminDashboardDownloadsUser{UserID: IDFromInt(int64(u.UserID)), Username: u.Username, Downloads: u.Downloads, TotalBytes: u.TotalBytes})
		}
		return &AdminDashboardDownloadsOutput{Body: body}, nil
	})
}

// AdminPlaybackReliability is the native transport projection, independent of handler views.
type AdminPlaybackReliability struct {
	SessionsStarted   int64   `json:"sessions_started"`
	TranscodeStarts   int64   `json:"transcode_starts"`
	FinalizedSessions int64   `json:"finalized_sessions"`
	CompletedSessions int64   `json:"completed_sessions"`
	CompletionRate    float64 `json:"completion_rate"`
	UniqueProfiles    int64   `json:"unique_profiles"`
}

// AdminTopTitle is the native transport projection, independent of handler views.
type AdminTopTitle struct {
	MediaItemID string `json:"media_item_id"`
	Title       string `json:"title"`
	MediaType   string `json:"media_type"`
	Plays       int64  `json:"plays"`
	// TotalSeconds is watched time summed from finalized playback sessions, not
	// the runtime of the titles played. A title with no finalized session in
	// the window reports 0.
	TotalSeconds int64 `json:"total_seconds"`
}

// egressBySourceOf keeps egress_by_source an object on the wire even for a
// point the provider left without a breakdown.
func egressBySourceOf(bySource map[string]int64) map[string]int64 {
	if bySource == nil {
		return map[string]int64{}
	}
	return bySource
}
