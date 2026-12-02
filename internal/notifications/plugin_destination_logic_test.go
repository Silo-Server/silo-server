package notifications

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// The failure classification docs/architecture/notifications.md states:
// only a plugin the host couldn't reach keeps the destination enabled when
// the schedule runs out. A timeout, the send's own included, and any status
// the plugin returned are ordinary failures.
func TestPluginSendResultOf(t *testing.T) {
	outcome := func(o pluginv1.NotificationSendOutcome, retryAfter int32) *pluginv1.SendNotificationResponse {
		return &pluginv1.SendNotificationResponse{Outcome: o, RetryAfterSeconds: retryAfter, Message: "m"}
	}
	for _, tc := range []struct {
		name       string
		resp       *pluginv1.SendNotificationResponse
		err        error
		want       pluginSendOutcome
		retryAfter time.Duration
		// keepEnabled: the plugin couldn't be reached, so an exhausted
		// schedule drops the message without disabling the destination.
		keepEnabled bool
	}{
		// An empty response acknowledges, as the SDK documents.
		{name: "empty response", resp: &pluginv1.SendNotificationResponse{}, want: pluginSendDelivered},
		{name: "delivered", resp: outcome(pluginv1.NotificationSendOutcome_NOTIFICATION_SEND_OUTCOME_DELIVERED, 0), want: pluginSendDelivered},
		{name: "retry with a wait", resp: outcome(pluginv1.NotificationSendOutcome_NOTIFICATION_SEND_OUTCOME_RETRY, 120), want: pluginSendRetry, retryAfter: 2 * time.Minute},
		{name: "retry asks for days", resp: outcome(pluginv1.NotificationSendOutcome_NOTIFICATION_SEND_OUTCOME_RETRY, 7*86400), want: pluginSendRetry, retryAfter: maxPluginRetryAfter},
		{name: "failed", resp: outcome(pluginv1.NotificationSendOutcome_NOTIFICATION_SEND_OUTCOME_FAILED, 0), want: pluginSendFailed},
		{name: "destination invalid", resp: outcome(pluginv1.NotificationSendOutcome_NOTIFICATION_SEND_OUTCOME_DESTINATION_INVALID, 0), want: pluginSendInvalid},
		// An outcome from a newer SDK drops the message and keeps the destination.
		{name: "unknown outcome", resp: outcome(pluginv1.NotificationSendOutcome(99), 0), want: pluginSendFailed},
		// No enabled installation, or the client wasn't acquired in time:
		// Connect wraps both in ErrPluginChannelUnavailable.
		{name: "plugin gone", err: fmt.Errorf("%w: not installed", ErrPluginChannelUnavailable), want: pluginSendRetry, keepEnabled: true},
		{name: "start timed out", err: fmt.Errorf("%w: %w", ErrPluginChannelUnavailable, context.DeadlineExceeded), want: pluginSendRetry, keepEnabled: true},
		// The connection failed or closed: the plugin process exited mid-call.
		{name: "transport unavailable", err: status.Error(codes.Unavailable, "error reading from server: EOF"), want: pluginSendRetry, keepEnabled: true},
		{name: "connection error", err: errors.New("connection refused"), want: pluginSendRetry, keepEnabled: true},
		// The send's 15 seconds ran out, or the plugin returned a timeout or
		// cancellation itself: ordinary failures.
		{name: "send timed out", err: status.Error(codes.DeadlineExceeded, "context deadline exceeded"), want: pluginSendRetry},
		{name: "send timed out, raw", err: context.DeadlineExceeded, want: pluginSendRetry},
		{name: "plugin canceled", err: status.Error(codes.Canceled, "canceled"), want: pluginSendRetry},
		{name: "plugin error status", err: status.Error(codes.Internal, "boom"), want: pluginSendRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pluginSendResultOf(tc.resp, tc.err)
			if got.outcome != tc.want || got.retryAfter != tc.retryAfter || got.keepEnabled != tc.keepEnabled {
				t.Fatalf("pluginSendResultOf() = %+v, want outcome %v retryAfter %v keepEnabled %v", got, tc.want, tc.retryAfter, tc.keepEnabled)
			}
		})
	}
	if pluginAttemptMaxAge != 36*time.Hour {
		t.Fatalf("pluginAttemptMaxAge = %s, want half again the 24-hour schedule", pluginAttemptMaxAge)
	}
}

func TestPluginDestinationMessage(t *testing.T) {
	season, episode := 2, 5
	series, episodeID := "series-1", "episode-1"
	sender := &pluginDestinationSender{
		linkBase:  func(context.Context) string { return "https://silo.example.test/" },
		posterURL: func(context.Context, string, string) string { return "https://image.example.test/p.jpg" },
	}
	row := DeliveryRow{
		Delivery: Delivery{ID: "d1", UserID: 7, ProfileID: "p1", Type: DeliveryTypeEpisodeAvailable, SeriesID: &series, EpisodeID: &episodeID,
			ReasonFlags: []byte(`{"next_up":true}`), CreatedAt: time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)},
		SeriesTitle: "Severance", EpisodeTitle: "Hello, Ms. Cobel", SeasonNumber: &season, EpisodeNumber: &episode,
	}

	message := sender.message(t.Context(), row, false)
	if message.GetTitle() != "Severance" || message.GetBody() != "New episode · S02E05 · Hello, Ms. Cobel" ||
		message.GetUrl() != "https://silo.example.test/item/episode-1" || message.GetImageUrl() != "https://image.example.test/p.jpg" {
		t.Fatalf("message = %v", message)
	}
	// Details carry the event catalog's shape, with the account.
	details := message.GetDetails().AsMap()
	if details["user_id"] != "7" || details["profile_id"] != "p1" || details["series_title"] != "Severance" {
		t.Fatalf("details = %v", details)
	}

	test := sender.message(t.Context(), row, true)
	if test.GetType() != "test" || test.GetDetails() != nil {
		t.Fatalf("test message = %v, want type test and no details", test)
	}
}

// The host enforces the destination form's own rules before the plugin sees
// the settings, and reports each failing field.
func TestCheckPluginSettings(t *testing.T) {
	channels, _ := (&scriptedChannelHost{}).Channels(t.Context())
	channel := channels[0]
	for _, tc := range []struct {
		name     string
		settings map[string]any
		want     []PluginSettingError
	}{
		{name: "valid", settings: map[string]any{"topic": "alerts", "token": "s3cret", "priority": float64(3), "sound": "bell"}},
		{name: "required missing", settings: map[string]any{"token": "s3cret"}, want: []PluginSettingError{{Field: "topic", Code: "required"}}},
		{name: "object refused", settings: map[string]any{"topic": map[string]any{"nested": "x"}}, want: []PluginSettingError{{Field: "topic", Code: "invalid_type"}}},
		{name: "array refused", settings: map[string]any{"topic": "alerts", "token": []any{"a"}}, want: []PluginSettingError{{Field: "token", Code: "invalid_type"}}},
		{name: "integer type", settings: map[string]any{"topic": "alerts", "priority": 2.5}, want: []PluginSettingError{{Field: "priority", Code: "invalid_type"}}},
		{name: "bounds", settings: map[string]any{"topic": "this topic name is longer than thirty-two", "priority": float64(9)},
			want: []PluginSettingError{{Field: "priority", Code: "out_of_range"}, {Field: "topic", Code: "out_of_range"}}},
		{name: "enum", settings: map[string]any{"topic": "alerts", "sound": "siren"}, want: []PluginSettingError{{Field: "sound", Code: "invalid_enum"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkPluginSettings(channel, tc.settings)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("checkPluginSettings() = %v, want nil", err)
				}
				return
			}
			invalid, ok := errors.AsType[*PluginDestinationSettingsError](err)
			if !ok || !errors.Is(err, ErrPluginDestinationInvalid) {
				t.Fatalf("checkPluginSettings() = %v, want a settings error", err)
			}
			got := make([]PluginSettingError, 0, len(invalid.Fields))
			for _, field := range invalid.Fields {
				got = append(got, PluginSettingError{Field: field.Field, Code: field.Code})
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("fields = %+v, want %+v", got, tc.want)
			}
		})
	}

	// An integer a plugin can't receive exactly is refused, even where the
	// schema sets no bound. 9007199254740993 decodes to ...992, still beyond.
	unbounded := channel
	unbounded.Schema = &pluginv1.ConfigSchema{JsonSchema: `{"type":"object","properties":{"count":{"type":"integer"}}}`}
	unbounded.PublicFields, unbounded.SecretFields = []string{"count"}, nil
	for _, value := range []any{float64(9007199254740993), float64(-9007199254740993), int64(1 << 60)} {
		err := checkPluginSettings(unbounded, map[string]any{"count": value})
		invalid, ok := errors.AsType[*PluginDestinationSettingsError](err)
		if !ok || len(invalid.Fields) != 1 || invalid.Fields[0].Field != "count" || invalid.Fields[0].Code != "out_of_range" {
			t.Fatalf("checkPluginSettings(%v) = %v, want count out_of_range", value, err)
		}
	}
	if err := checkPluginSettings(unbounded, map[string]any{"count": float64(9007199254740991)}); err != nil {
		t.Fatalf("checkPluginSettings(2^53-1) = %v, want nil", err)
	}
	// Too large to carry outranks not being one of a select's options.
	choice := channel
	choice.Schema = &pluginv1.ConfigSchema{JsonSchema: `{"type":"object","properties":{"count":{"type":"integer","enum":[1,2]}}}`}
	choice.PublicFields, choice.SecretFields = []string{"count"}, nil
	err := checkPluginSettings(choice, map[string]any{"count": float64(1 << 53)})
	if invalid, ok := errors.AsType[*PluginDestinationSettingsError](err); !ok || len(invalid.Fields) != 1 || invalid.Fields[0].Code != "out_of_range" {
		t.Fatalf("checkPluginSettings(2^53 on a select) = %v, want one out_of_range", err)
	}
}

// A plugin's text can quote a credential it was given. Every value that
// isn't a declared public field is masked, including a stored secret the
// current schema no longer declares; public values stay readable.
// A write the shared merge refuses comes back as the destination API's
// errors: an undeclared field as a field error, a clear of a plain field as
// invalid.
func TestMergePluginSettingsErrors(t *testing.T) {
	channel := PluginChannel{PublicFields: []string{"topic"}, SecretFields: []string{"token"}}
	_, err := mergePluginSettings(channel, pluginSettings{}, map[string]any{"server_url": "http://10.0.0.1"}, nil)
	var settingsErr *PluginDestinationSettingsError
	if !errors.As(err, &settingsErr) || len(settingsErr.Fields) != 1 || settingsErr.Fields[0].Field != "server_url" ||
		settingsErr.Fields[0].Code != "unknown_field" {
		t.Fatalf("undeclared field: %v, want an unknown_field error on server_url", err)
	}
	if _, err := mergePluginSettings(channel, pluginSettings{Values: map[string]any{"topic": "alerts"}}, nil, []string{"topic"}); !errors.Is(err, ErrPluginDestinationInvalid) {
		t.Fatalf("clearing a plain field: %v, want ErrPluginDestinationInvalid", err)
	}
}

// A stored schema that doesn't compile is a permanent condition: the
// channel counts as not provided, which the API answers without Retry-After.
func TestCheckPluginSettingsUncompilableSchema(t *testing.T) {
	channel := PluginChannel{Schema: &pluginv1.ConfigSchema{JsonSchema: `{"type":"object","properties":{"topic":{"type":"string","pattern":"("}}}`}}
	if err := checkPluginSettings(channel, map[string]any{"topic": "x"}); !errors.Is(err, ErrPluginChannelNotProvided) {
		t.Fatalf("checkPluginSettings() = %v, want ErrPluginChannelNotProvided", err)
	}
}
