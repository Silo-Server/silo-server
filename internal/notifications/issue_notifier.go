package notifications

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/oklog/ulid/v2"

	"github.com/Silo-Server/silo-server/internal/issues"
)

// Issue deliveries, one per reporter and timeline entry, deduped on
// (account, profile, activity id) by notification_deliveries_issue_activity_key.
const (
	// DeliveryTypeIssueResolved tells a reporter their problem was resolved.
	DeliveryTypeIssueResolved = "issue.resolved"
	// DeliveryTypeIssueDismissed tells a reporter their problem was dismissed.
	DeliveryTypeIssueDismissed = "issue.dismissed"
	// DeliveryTypeIssueReply tells a reporter an administrator replied.
	DeliveryTypeIssueReply = "issue.reply"
)

// IssueFlags are an issue delivery's reason_flags. Title fields are
// empty when the recipient can no longer open the title: the notice then
// says only that a problem they reported changed.
type IssueFlags struct {
	ActivityID    string `json:"activity_id"`
	IssueID       string `json:"issue_id"`
	ReportID      string `json:"report_id"`
	Category      string `json:"category"`
	TargetKind    string `json:"target_kind,omitempty"`
	Title         string `json:"title,omitempty"`
	SeasonNumber  *int   `json:"season_number,omitempty"`
	EpisodeNumber *int   `json:"episode_number,omitempty"`
	EpisodeTitle  string `json:"episode_title,omitempty"`
	Note          string `json:"note,omitempty"`
}

func isIssueDeliveryType(deliveryType string) bool {
	return deliveryType == DeliveryTypeIssueResolved || deliveryType == DeliveryTypeIssueDismissed ||
		deliveryType == DeliveryTypeIssueReply
}

func parseIssueFlags(raw json.RawMessage) IssueFlags {
	var flags IssueFlags
	_ = json.Unmarshal(raw, &flags)
	return flags
}

// IssueNotifier delivers issue notices to reporters through
// operational dispatch. It implements issues.NotificationSink.
type IssueNotifier struct {
	system *System
}

// NewIssueNotifier returns nil when there is no notification system.
func NewIssueNotifier(system *System) *IssueNotifier {
	if system == nil {
		return nil
	}
	return &IssueNotifier{system: system}
}

var _ issues.NotificationSink = (*IssueNotifier)(nil)

// CanOpen reports whether the recipient may open a catalog item now.
func (n *IssueNotifier) CanOpen(ctx context.Context, userID int, profileID, contentID string) (bool, error) {
	recipient := newRecipientAccess(n.system.scopes)
	if _, err := recipient.scope(ctx, userID, profileID); err != nil {
		return false, err
	}
	tx, err := n.system.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return recipient.canOpen(ctx, tx, userID, profileID, contentID, 0)
}

// NotifyReporter creates one durable delivery for a reporter. A visible
// notice names the title and links it, and operational dispatch rechecks
// access; an invisible one names nothing.
func (n *IssueNotifier) NotifyReporter(ctx context.Context, notice issues.ReporterNotice) error {
	var deliveryType string
	switch {
	case notice.Activity.Kind == issues.ActivityComment:
		deliveryType = DeliveryTypeIssueReply
	case notice.Activity.StatusTo == issues.StatusResolved:
		deliveryType = DeliveryTypeIssueResolved
	case notice.Activity.StatusTo == issues.StatusDismissed:
		deliveryType = DeliveryTypeIssueDismissed
	default:
		return nil
	}
	prefs, err := n.system.Preferences.Get(ctx, notice.UserID, notice.ProfileID)
	if err != nil {
		return err
	}
	if !prefs.Enabled {
		return nil
	}
	flags := IssueFlags{
		ActivityID: notice.Activity.ID, IssueID: notice.Issue.ID, ReportID: notice.ReportID, Category: notice.Issue.Category,
	}
	delivery := Delivery{ID: ulid.Make().String(), UserID: notice.UserID, ProfileID: notice.ProfileID, Type: deliveryType}
	if notice.Visible {
		flags.TargetKind = notice.Issue.Kind
		flags.Title = notice.Issue.Title
		flags.SeasonNumber, flags.EpisodeNumber = notice.Issue.SeasonNumber, notice.Issue.EpisodeNumber
		flags.EpisodeTitle = notice.Issue.EpisodeTitle
		flags.Note = truncateDisplayText(notice.Activity.Body, displayBodyMaxLen)
		// The delivery reader joins series_id to the movie or series and
		// episode_id to the episode.
		series := notice.Issue.AccessContentID()
		delivery.SeriesID = &series
		if notice.Issue.Kind == issues.KindEpisode {
			episode := notice.Issue.ContentID
			delivery.EpisodeID = &episode
		}
	}
	delivery.ReasonFlags, _ = json.Marshal(flags)
	_, err = n.system.DispatchOperational(ctx, delivery, OperationalDispatch{
		// Issue notices ride the requests switch, as watchlist arrivals do:
		// both are news about something the profile asked for.
		WebhookFilter:           func(hook Webhook) bool { return hook.NotifyRequests },
		PluginDestinationFilter: func(d PluginDestination) bool { return d.NotifyRequests },
	})
	return err
}

// issueDisplay renders an issue delivery for native notifications.
func issueDisplay(row DeliveryRow, display NotificationDisplay) NotificationDisplay {
	flags := parseIssueFlags(row.ReasonFlags)
	display.ThreadID = "issue:" + flags.IssueID
	display.URL = "/issues"
	if flags.ReportID != "" {
		display.URL = "/issues/" + flags.ReportID
	}
	subject := issueSubject(flags)
	switch row.Type {
	case DeliveryTypeIssueResolved:
		display.Category = "issue_resolved"
		display.Title = "Your issue was resolved"
		if subject != "" {
			display.Title = "Resolved: " + subject
		}
		display.Body = "Thanks for reporting it."
	case DeliveryTypeIssueDismissed:
		display.Category = "issue_dismissed"
		display.Title = "Your issue was dismissed"
		if subject != "" {
			display.Title = "Dismissed: " + subject
		}
		display.Body = "An admin dismissed your issue."
	case DeliveryTypeIssueReply:
		display.Category = "issue_reply"
		display.Title = "An admin replied to your issue"
		if subject != "" {
			display.Title = "Reply: " + subject
		}
		display.Body = "Open the issue to read it."
	}
	if flags.Note != "" {
		display.Body = flags.Note
	}
	return display
}

// issueSubject names the target, such as "Severance S01E03" or "Arrival",
// with the episode code zero-padded as the clients' episode cards show it.
func issueSubject(flags IssueFlags) string {
	if flags.Title == "" {
		return ""
	}
	switch {
	case flags.EpisodeNumber != nil && flags.SeasonNumber != nil:
		return fmt.Sprintf("%s S%02dE%02d", flags.Title, *flags.SeasonNumber, *flags.EpisodeNumber)
	case flags.SeasonNumber != nil:
		return fmt.Sprintf("%s season %d", flags.Title, *flags.SeasonNumber)
	}
	return flags.Title
}
