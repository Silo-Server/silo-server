package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
	"github.com/Silo-Server/silo-server/internal/tv"
)

func decodeBody(t *testing.T, rec interface{ String() string }, into any) {
	t.Helper()
	if err := json.Unmarshal([]byte(rec.String()), into); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.String())
	}
}

// fakeTV serves fixed TV settings. An update answers what it would store and
// stores nothing, so the shared fixture handler stays the same for every case.
type fakeTV struct {
	settings tv.Settings
	// liveReady says the live core is in the build and started.
	liveReady bool
	// profile, when set, answers what the capability means for a scope's
	// profile; otherwise every profile is allowed the server's capability.
	profile func(access.Scope) tv.ProfileCapability
}

func (f fakeTV) TVEnabled(context.Context) (bool, error) { return f.settings.Enabled, nil }
func (f fakeTV) TVCapability(context.Context) (tv.Capability, error) {
	return tv.CapabilityOf(f.settings, f.liveReady), nil
}
func (f fakeTV) TVProfileCapability(_ context.Context, scope access.Scope, capability tv.Capability) (tv.ProfileCapability, error) {
	if f.profile != nil {
		return f.profile(scope), nil
	}
	return tv.ProfileCapability{Allowed: true, TimeshiftWindowSeconds: capability.TimeshiftWindowSeconds}, nil
}
func (f fakeTV) ReadAdminTVSettings(context.Context) (tv.AdminSettings, error) {
	return tv.AdminSettings{Settings: f.settings, RestrictedAccess: tv.AccessCounts{Accounts: 3, Administrators: 1},
		UnratedLiveChannels: 12, GuideRatedLiveChannels: new(0)}, nil
}

func (f fakeTV) UpdateAdminTVSettings(ctx context.Context, patch tv.SettingsPatch, guard func(tv.AdminSettings) error) (tv.AdminSettings, error) {
	current, _ := f.ReadAdminTVSettings(ctx)
	if err := guard(current); err != nil {
		return tv.AdminSettings{}, err
	}
	updated, err := f.settings.Apply(patch)
	if field, ok := errors.AsType[*tv.SettingsFieldError](err); ok {
		return tv.AdminSettings{}, &handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Field: field.Setting, Message: field.Detail()}
	}
	current.Settings = updated
	return current, err
}

func wireTVFakes(deps *Dependencies) {
	off := fakeTV{settings: tv.DefaultSettings()}
	deps.TV, deps.AdminTVSettings = off, off
	deps.AdminTVAccess = newFakeTVAccess()
}

func tvFixtureCases() []fixtureCase {
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	schema := "#/components/schemas/"
	settings := Prefix + "/admin/tv/settings"
	cases := []fixtureCase{
		{name: "tv_capabilities_disabled", operationID: "getTVCapabilities", method: http.MethodGet, path: Prefix + "/tv/capabilities", headers: viewer,
			status: http.StatusOK, schema: schema + "TVCapabilities", assertHeaders: []string{"Content-Type", "Cache-Control", "ETag"},
			scenario: "A server where no administrator has turned TV channels on, the default: the document is served, disabled and not allowed."},
		{name: "tv_capabilities_available", operationID: "getTVCapabilities", method: http.MethodGet, path: Prefix + "/tv/capabilities", headers: viewer,
			status: http.StatusOK, schema: schema + "TVCapabilities", assertHeaders: []string{"Content-Type", "Cache-Control", "ETag"},
			scenario: "TV channels turned on, on a server that plays scheduled channels only.",
			deps: func(_ *testing.T, deps *Dependencies) {
				on := tv.DefaultSettings()
				on.Enabled = true
				deps.TV = fakeTV{settings: on}
			}},
		{name: "admin_tv_settings_read", operationID: "getAdminTVSettings", method: http.MethodGet, path: settings, headers: actingRequestAdmin,
			status: http.StatusOK, schema: schema + "AdminTVSettings", assertHeaders: []string{"Content-Type", "ETag"},
			scenario: "An administrator reads the TV settings of a server that has stored none: the defaults, with TV channels off."},
		{name: "admin_tv_settings_updated", operationID: "updateAdminTVSettings", method: http.MethodPatch, path: settings, headers: with(actingRequestAdmin, "If-Match", "*"),
			body: `{"enabled":true}`, status: http.StatusOK, schema: schema + "AdminTVSettings", assertHeaders: []string{"Content-Type", "ETag"},
			scenario: "Turning TV channels on while they are off: the other settings keep their values and the answer carries the new validator."},
		{name: "admin_tv_settings_access_mode_unknown", operationID: "updateAdminTVSettings", method: http.MethodPatch, path: settings, headers: with(actingRequestAdmin, "If-Match", "*"),
			body: `{"access_mode":"sometimes"}`, status: http.StatusUnprocessableEntity, schema: schema + "Problem", assertHeaders: []string{"Content-Type"},
			scenario: "An access mode other than everyone or restricted is a validation failure naming the member; nothing is stored."},
		{name: "admin_tv_settings_restricted", operationID: "updateAdminTVSettings", method: http.MethodPatch, path: settings, headers: with(actingRequestAdmin, "If-Match", "*"),
			body: `{"access_mode":"restricted"}`, status: http.StatusOK, schema: schema + "AdminTVSettings", assertHeaders: []string{"Content-Type", "ETag"},
			scenario: "Switching Live TV to restricted: from then on a profile reaches a channel only through an allowance, and restricted_access says how many accounts hold one."},
		{name: "admin_tv_settings_out_of_range", operationID: "updateAdminTVSettings", method: http.MethodPatch, path: settings, headers: with(actingRequestAdmin, "If-Match", "*"),
			body: `{"timeshift_window_seconds":3601}`, status: http.StatusUnprocessableEntity, schema: schema + "Problem", assertHeaders: []string{"Content-Type"},
			scenario: "A value outside the server's range is a validation failure naming the member; nothing is stored."},
	}
	return append(cases, tvViewerFixtureCases(viewer)...)
}

// fixtureTVViewer is the projection the viewer fixtures read: two channels,
// the first a favorite, in one collection, and a second collection the
// profile hid; the first channel has a program on air and then time with
// nothing the profile can play.
func fixtureTVViewer() *fakeTVViewer {
	channels := numberedTVChannels(2)
	channels[0].Name, channels[0].Favorite, channels[0].Tags = "Movies", true, []string{"films"}
	channels[1].Name, channels[1].ContentRating = "Cartoons", "TV-Y7"
	start := time.Date(2026, 1, 2, 17, 30, 0, 0, time.UTC)
	season, episode := 2, 5
	onAir := tv.Program{
		ID: "prog-1", ChannelID: channels[0].ID, StartAt: start, EndAt: start.Add(90 * time.Minute),
		Title: "The Long Voyage", Subtitle: "Landfall", SeasonNumber: &season, EpisodeNumber: &episode,
		Categories: []string{"Drama"}, Rating: "TV-14", Origin: tv.ProgramOriginScheduled, FileID: new(4217),
	}
	return &fakeTVViewer{
		revision: "3f6c1d0a9b8e4c57a1d2e3f405162738", channels: channels, timezone: "Europe/Berlin",
		collections: []tv.VisibleCollection{
			{Collection: tv.Collection{ID: "col-1", Name: "Everything"}, ChannelIDs: []string{channels[0].ID, channels[1].ID}},
			{Collection: tv.Collection{ID: "col-2", Name: "Kids"}, ChannelIDs: []string{channels[1].ID}, Hidden: true},
		},
		programs: map[string]tv.VisibleProgram{
			onAir.ID: {Program: onAir, MediaItemID: "episode:the-long-voyage-s02e05"},
			"prog-live": {Program: tv.Program{
				ID: "prog-live", ChannelID: channels[1].ID, StartAt: start, EndAt: start.Add(time.Hour), Origin: tv.ProgramOriginXMLTV,
				Title: "Harbor Lights", Subtitle: "The Storm", SeasonNumber: &season, EpisodeNumber: &episode, Categories: []string{"Drama"}, Rating: "TV-PG",
				Description: "A storm reaches the harbor.", Year: 2008, Date: "2008-01-20", PreviouslyShown: true, StarRating: "7.5/10", Language: "en",
				ImageURL:  "/api/v2/tv/program-images/prog-live/0123456789abcdef0123456789abcdef?exp=1767412800&sig=c2lnbmF0dXJl",
				PosterURL: "/api/v2/tv/program-images/prog-live.poster/fedcba9876543210fedcba9876543210?exp=1767412800&sig=c2lnbmF0dXJl",
				Credits:   []tv.Credit{{Role: "director", Name: "Dee Rector"}, {Role: "actor", Name: "Ann Actor", Character: "Captain Rowe"}},
			}, Channel: channels[1].Channel},
		},
		summaries: map[string]tv.ProgramSummary{"episode:the-long-voyage-s02e05": {
			MediaItemID: "episode:the-long-voyage-s02e05", Type: "episode", Title: "Landfall", SeriesID: "series:the-long-voyage", SeriesTitle: "The Long Voyage",
			SeasonNumber: &season, EpisodeNumber: &episode, Year: 2024, Runtime: 52, ContentRating: "TV-14", Genres: []string{"Drama"},
			Overview: "The crew sights land.", Date: "2025-03-14", StarRating: "8.1/10",
		}},
		credits: map[string][]tv.Credit{"episode:the-long-voyage-s02e05": {{Role: "director", Name: "Dee Rector"}, {Role: "actor", Name: "Bo Sample", Character: "The Navigator"}}},
		cells: func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
			if channel.ID != onAir.ChannelID {
				return []tv.GuideCell{{StartAt: from, EndAt: to, Unavailable: tv.UnavailableNoProgram}}
			}
			return []tv.GuideCell{
				{StartAt: from, EndAt: onAir.EndAt, Program: &onAir},
				{StartAt: onAir.EndAt, EndAt: to, Unavailable: tv.UnavailableNoProgram},
			}
		},
	}
}

func tvViewerFixtureCases(viewer map[string]string) []fixtureCase {
	schema := "#/components/schemas/"
	on := func(projection *fakeTVViewer) func(*testing.T, *Dependencies) {
		return func(_ *testing.T, deps *Dependencies) {
			settings := tv.DefaultSettings()
			settings.Enabled = true
			deps.TV, deps.TVViewer = fakeTV{settings: settings}, projection
			deps.Now = func() time.Time { return time.Date(2026, 1, 2, 18, 4, 5, 0, time.UTC) }
		}
	}
	read := func(name, operationID, path string, status int, body, scenario string) fixtureCase {
		return fixtureCase{name: name, operationID: operationID, method: http.MethodGet, path: Prefix + path, headers: viewer,
			status: status, schema: schema + body, assertHeaders: []string{"Content-Type"}, scenario: scenario, deps: on(fixtureTVViewer())}
	}
	tune := func(name, channelID string, status int, body, scenario string) fixtureCase {
		c := read(name, "tuneTVChannel", "/tv/channels/"+channelID+"/tune", status, body, scenario)
		c.method = http.MethodPost
		// The catalog shows the profile the item on air, so the tune's
		// program carries its year.
		projection := fixtureTVViewer()
		projection.summaries = map[string]tv.ProgramSummary{
			"episode:the-long-voyage-s02e05": {MediaItemID: "episode:the-long-voyage-s02e05", Type: "episode", Year: 2024},
		}
		c.deps = on(projection)
		return c
	}
	none := read("tv_channels_none_allowed", "listTVChannels", "/tv/channels", http.StatusOK, "TVChannelList",
		"A profile that is allowed no channel, such as a child profile no collection was granted to: an empty list, not an error.")
	none.deps = on(&fakeTVViewer{revision: "9d2b7c4e1f0a4b6d8c3e5a7f90123456", timezone: "UTC"})
	liveProgram := read("tv_program_read_live", "getTVProgram", "/tv/programs/prog-live", http.StatusOK, "TVProgram",
		"One program of a live channel in full: everything its guide says, with its characters, air date and poster.")
	disabled := read("tv_guide_disabled", "getTVGuide", "/tv/guide", http.StatusConflict, "Problem",
		"TV channels are turned off: every TV read answers the capability problem and says nothing else.")
	disabled.deps = nil
	return []fixtureCase{
		read("tv_collections_list", "listTVCollections", "/tv/collections", http.StatusOK, "TVCollectionList",
			"The collections the acting profile is shown, each with the channels of it the profile sees."),
		read("tv_channels_list", "listTVChannels", "/tv/channels", http.StatusOK, "TVChannelList",
			"The acting profile's channels in lineup order, the first a favorite."),
		none,
		read("tv_channel_read", "getTVChannel", "/tv/channels/ch-000", http.StatusOK, "TVChannel", "One channel the acting profile may see."),
		read("tv_channel_not_found", "getTVChannel", "/tv/channels/ch-999", http.StatusNotFound, "Problem",
			"A channel outside the acting profile's projection, whether or not it exists: one not-found answer for both."),
		read("tv_guide_page", "getTVGuide", "/tv/guide?start=2026-01-02T18:00:00Z&end=2026-01-02T20:00:00Z&limit=1", http.StatusOK, "TVGuide",
			"The first page of a two-hour window, one channel a page: a program that began before the window, then time with nothing the profile can play, and a cursor for the next channel. Instants are UTC; timezone is the profile's setting."),
		read("tv_guide_window_too_long", "getTVGuide", "/tv/guide?start=2026-01-02T18:00:00Z&end=2026-01-03T00:00:01Z", http.StatusUnprocessableEntity, "Problem",
			"A window longer than six hours is a validation failure naming end."),
		disabled,
		read("tv_program_read", "getTVProgram", "/tv/programs/prog-1", http.StatusOK, "TVProgram",
			"One program in full: a scheduled channel's slot with what the library says of the episode it plays."),
		liveProgram,
		read("tv_program_not_found", "getTVProgram", "/tv/programs/prog-999", http.StatusNotFound, "Problem",
			"A program the acting profile may not play, on a channel it does not see, or that does not exist: one not-found answer for all three."),
		tune("tv_tune_on_air", "ch-000", http.StatusOK, "TVTune",
			"Tuning a scheduled channel with a program on air: the library file, how far into it the channel is at server_time, and when the slot ends. Nothing was started; the client calls startPlayback next."),
		tune("tv_tune_unavailable", "ch-001", http.StatusOK, "TVTune",
			"Tuning a channel with nothing the profile can play right now, whether nothing is scheduled, the file is gone or the profile may not play it: no file or program, and when to ask again."),
		tune("tv_tune_not_found", "ch-999", http.StatusNotFound, "Problem",
			"Tuning a channel outside the acting profile's projection, whether or not it exists: the same not-found answer as reading it."),
	}
}

// tvGuideChannelFixtureCases are the guide reads of one channel and of a
// window with a daylight saving change. They come last among the fixture
// cases, so they renumber no other case's request id.
func tvGuideChannelFixtureCases(viewer map[string]string) []fixtureCase {
	read := func(name, query string, status int, body, scenario string) fixtureCase {
		return fixtureCase{name: name, operationID: "getTVGuide", method: http.MethodGet, path: Prefix + "/tv/guide?" + query, headers: viewer,
			status: status, schema: "#/components/schemas/" + body, assertHeaders: []string{"Content-Type"}, scenario: scenario,
			deps: func(_ *testing.T, deps *Dependencies) {
				settings := tv.DefaultSettings()
				settings.Enabled = true
				deps.TV, deps.TVViewer = fakeTV{settings: settings}, fixtureTVViewer()
				deps.Now = func() time.Time { return time.Date(2026, 1, 2, 18, 4, 5, 0, time.UTC) }
			}}
	}
	return []fixtureCase{
		read("tv_guide_channel", "channel_id=ch-000&start=2026-01-02T18:04:05Z&end=2026-01-02T20:04:05Z", http.StatusOK, "TVGuide",
			"One channel's row, for what is on now and next: the page holds that channel alone and has no further page. utc_offsets starts at the start of the program on air, which began before the window."),
		read("tv_guide_channel_not_found", "channel_id=ch-999", http.StatusNotFound, "Problem",
			"A channel_id outside the acting profile's projection, whether or not the channel exists: the not-found answer getTVChannel gives."),
		read("tv_guide_offset_change", "channel_id=ch-001&start=2026-03-28T23:00:00Z&end=2026-03-29T03:00:00Z", http.StatusOK, "TVGuide",
			"A window that crosses a daylight saving change in the profile's time zone, Europe/Berlin: utc_offsets holds the offset at start and the new offset from the instant of the change."),
	}
}

// TestTVCapabilitiesAnswerForTheProfile pins that the capability document is
// the requesting profile's: on a server with TV channels on, a profile the
// access rules allow nothing is told it is not allowed and has no timeshift,
// whatever the server's window is.
func TestTVCapabilitiesAnswerForTheProfile(t *testing.T) {
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV = fakeTV{settings: settings, profile: func(scope access.Scope) tv.ProfileCapability {
		if scope.ProfileID != "p-owner" {
			return tv.ProfileCapability{Allowed: true, TimeshiftWindowSeconds: settings.TimeshiftWindowSeconds}
		}
		return tv.ProfileCapability{}
	}}
	r := httptest.NewRequest(http.MethodGet, Prefix+"/tv/capabilities", nil)
	for name, value := range with(bearer(memberToken), "X-Profile-Id", "p-owner") {
		r.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	NewHandler(deps).ServeHTTP(rec, r)

	var doc TVCapabilities
	decodeBody(t, rec.Body, &doc)
	if rec.Code != http.StatusOK || doc.State != StateAvailable || doc.Allowed == nil || *doc.Allowed || doc.TimeshiftWindowSeconds != 0 {
		t.Fatalf("capabilities of a profile allowed nothing = %d %s; want available, not allowed, no timeshift", rec.Code, rec.Body.String())
	}
}

var pathParameter = regexp.MustCompile(`\{[^}]+\}`)

// TestTVOperationsRefuseWhileDisabled pins what a server with TV channels
// turned off answers: every /api/v2/tv operation but the capability document
// is the capability problem, decided before the request is validated, so a
// request that would not even validate, or that names a channel, learns
// nothing else. The probe shows the gate itself; the walk fails on a later
// operation declared without reg.tvOperation.
func TestTVOperationsRefuseWhileDisabled(t *testing.T) {
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	handlerWith := func(enabled bool) http.Handler {
		deps := fixtureDeps()
		settings := tv.DefaultSettings()
		settings.Enabled = enabled
		deps.TV = fakeTV{settings: settings}
		deps.testRegister = func(reg *Registry) {
			registerProbes(reg)
			op := reg.tvOperation(humaOp(http.MethodPost, Prefix+"/tv/probe", "probeTV", "probe", "probe"))
			op.RetrySafety = RetrySafetyNaturalIdempotent
			Register(reg, op, probeHandler)
		}
		return NewHandler(deps)
	}
	// The body is an empty object: the probe, and a real mutation that takes
	// a body, would fail validation if the request got as far as that.
	send := func(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", mediaTypeJSON)
		}
		for name, value := range viewer {
			r.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	off := handlerWith(false)
	requireProblem(t, send(off, http.MethodPost, Prefix+"/tv/probe", "{}"), TypeCapabilityDisabled)
	if rec := send(handlerWith(true), http.MethodPost, Prefix+"/tv/probe", "{}"); rec.Code == http.StatusConflict {
		t.Fatalf("probe with TV channels on: refused as disabled: %s", rec.Body.String())
	}
	for _, op := range DeclaredOperations() {
		// The live delivery paths are a player's, not a client's: they
		// carry no profile to refuse, and what turning TV channels off does
		// to a running stream is the delivery handler's to decide on each
		// fetch (TestTVLiveDeliveryRoutes). A channel logo is an image an
		// element loads by its signed URL: it answers not found while live
		// channels are off, from a settings read it keeps for a few seconds
		// rather than one per image (channellogo), and so does a program's
		// image, served by the same code.
		if !strings.HasPrefix(op.Path, Prefix+"/tv/") || op.OperationID == "getTVCapabilities" || strings.HasPrefix(op.Path, livetv.DeliveryPrefix) ||
			strings.HasPrefix(op.Path, channellogo.Route) || strings.HasPrefix(op.Path, channellogo.ProgramImageRoute) {
			continue
		}
		t.Run(op.OperationID, func(t *testing.T) {
			path := pathParameter.ReplaceAllString(op.Path, "x")
			rec := send(off, op.Method, path, "")
			if rec.Code == http.StatusUnsupportedMediaType {
				// The media type of an operation that takes a body is checked
				// before any operation runs.
				rec = send(off, op.Method, path, "{}")
			}
			requireProblem(t, rec, TypeCapabilityDisabled)
		})
	}
}
