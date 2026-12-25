package apiv2

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/transferlog"
)

// AdminMediaTransferService reads the durable transfer record
// (*transferlog.Store).
type AdminMediaTransferService interface {
	List(context.Context, transferlog.Query) ([]transferlog.Transfer, error)
}

type AdminMediaTransfer struct {
	ID            ID              `json:"id"`
	UserID        ID              `json:"user_id"`
	Username      string          `json:"username"`
	ProfileID     string          `json:"profile_id,omitempty"`
	MediaFileID   ID              `json:"media_file_id"`
	MediaItemID   string          `json:"media_item_id,omitempty" doc:"Catalog content id of the title: the episode for an episode. Absent when the file was not matched"`
	MediaTitle    string          `json:"media_title" doc:"Episode or item title; empty when the item is no longer in the catalog"`
	SeriesTitle   string          `json:"series_title,omitempty" doc:"Series title for an episode; absent otherwise"`
	Kind          string          `json:"kind" enum:"direct_download,managed_download,jellyfin_download,proxy_download,other" doc:"How the file was requested. A download a proxy node served is proxy_download, whichever way it was requested. Clients ignore values they do not know"`
	FileSize      *int64          `json:"file_size" minimum:"1" doc:"Size of the library file in bytes when the transfer started; null when unknown or when the transfer may have been a converted copy, which has a size of its own"`
	BytesSent     int64           `json:"bytes_sent" minimum:"0" doc:"Bytes the server measured itself sending. It exceeds the file's size when a client asks for parts of it again"`
	RequestCount  int64           `json:"request_count" minimum:"0" doc:"HTTP requests the transfer took; a client that seeks or resumes makes many"`
	Active        bool            `json:"active" doc:"The transfer has not ended. One whose client went quiet before it had the whole file stays active for some minutes, because the client may resume"`
	OpenRequests  int             `json:"open_requests" minimum:"0" doc:"Requests being answered when the transfer was last saved"`
	StartedAt     Instant         `json:"started_at" doc:"When the first request of the transfer arrived"`
	LastByteAt    NullableInstant `json:"last_byte_at" doc:"When bytes last reached the client"`
	EndedAt       NullableInstant `json:"ended_at" doc:"When the last byte was sent, once the transfer has ended; null while it is active"`
	PlaybackPace  *float64        `json:"playback_pace" minimum:"0" doc:"How fast the file was sent compared with how fast it plays, from the first request to the last byte: about 1 is the speed of watching it. Null when the file's size or length is unknown or the transfer ran for under a second"`
	PlaybackSpeed bool            `json:"at_playback_speed" doc:"The transfer ran for at least five minutes with a playback_pace from 0.5 to 2, as streaming the file does. A download over a connection about as fast as the file's bitrate looks the same"`
	NodeID        string          `json:"node_id,omitempty" doc:"Server or proxy that sent the bytes"`
	ClientIP      string          `json:"client_ip,omitempty"`
	ClientName    string          `json:"client_name,omitempty"`
	ClientVersion string          `json:"client_version,omitempty"`
	UserAgent     string          `json:"user_agent,omitempty"`
	DeviceID      string          `json:"device_id,omitempty"`
}

type AdminMediaTransfersInput struct {
	LimitParam
	Cursor string `query:"cursor" maxLength:"8192"`
	UserID ID     `query:"user_id" doc:"Only transfers of this login account"`
	Active bool   `query:"active" doc:"Only transfers that have not ended"`
	Speed  bool   `query:"at_playback_speed" doc:"Only transfers with at_playback_speed set"`

	Range    string `query:"range" enum:"7d,30d,90d,1y,all,custom" default:"all" doc:"Only transfers that started in this preset window, or custom. A preset starts at midnight in tz"`
	FromDate string `query:"from_date" format:"date" doc:"Inclusive local start date (YYYY-MM-DD in tz), required when range=custom"`
	ToDate   string `query:"to_date" format:"date" doc:"Inclusive local end date (YYYY-MM-DD in tz), required when range=custom"`
	TZ       string `query:"tz" maxLength:"128" default:"UTC" doc:"IANA timezone identifier"`
}

type AdminMediaTransfersOutput struct {
	Body Collection[AdminMediaTransfer]
}

// mediaTransferKind names the route a transfer used without publishing route
// patterns as API values.
func mediaTransferKind(route string) string {
	switch {
	case strings.HasPrefix(route, Prefix+"/direct-download"):
		return "direct_download"
	case strings.HasPrefix(route, Prefix+"/downloads/{id}/file"):
		return "managed_download"
	case route == "/Items/{id}/Download":
		return "jellyfin_download"
	case strings.HasPrefix(route, "/downloads/file/"):
		return "proxy_download"
	default:
		return "other"
	}
}

func adminMediaTransferOf(t transferlog.Transfer) AdminMediaTransfer {
	item := t.EpisodeID
	if item == "" {
		item = t.ContentID
	}
	var size *int64
	if t.FileSize > 0 {
		size = &t.FileSize
	}
	return AdminMediaTransfer{
		ID: IDFromInt(t.ID), UserID: IDFromInt(int64(t.UserID)), Username: t.Username, ProfileID: t.ProfileID,
		MediaFileID: IDFromInt(int64(t.MediaFileID)), MediaItemID: item, MediaTitle: t.Title, SeriesTitle: t.SeriesTitle,
		Kind: mediaTransferKind(t.Route), FileSize: size, BytesSent: t.BytesSent, RequestCount: t.RequestCount,
		Active: t.EndedAt == nil, OpenRequests: t.OpenRequests, StartedAt: NewInstant(t.StartedAt),
		LastByteAt: nullableInstantOf(t.LastByteAt), EndedAt: nullableInstantOf(t.EndedAt),
		PlaybackPace: t.Pace, PlaybackSpeed: t.AtPlaybackSpeed, NodeID: t.NodeID, ClientIP: t.ClientIP,
		ClientName: t.ClientName, ClientVersion: t.ClientVersion, UserAgent: t.UserAgent, DeviceID: t.DeviceID,
	}
}

// mediaTransferCursor keeps the first page's window, because a preset moves on
// at midnight.
type mediaTransferCursor struct {
	transferlog.Position
	From time.Time `json:"f"`
}

func registerAdminMediaTransfers(reg *Registry) {
	const operationID = "listAdminMediaTransfers"
	cursors := NewCursors(reg.deps.CursorSecret)
	op := Operation{Operation: humaOp("GET", Prefix+"/admin/media-transfers", operationID, "admin", "List the media files sent outside a playback session, newest first, as the servers measured them."), Class: ClassActingAdmin, ServiceBacked: true}
	Register(reg, op, func(ctx context.Context, in *AdminMediaTransfersInput) (*AdminMediaTransfersOutput, error) {
		if reg.deps.AdminMediaTransfers == nil {
			return nil, unavailable("media transfer record")
		}
		from, to, err := handlers.InsightsPeriod(time.Now(), in.Range, in.FromDate, in.ToDate, in.TZ)
		if err != nil {
			return nil, adminInsightsProblem(err)
		}
		query := transferlog.Query{Active: in.Active, AtPlaybackSpeed: in.Speed, From: from, To: to, Limit: in.Limit + 1}
		if in.UserID != "" {
			user, p := in.UserID.positive("query.user_id")
			if p != nil {
				return nil, p
			}
			query.UserID = user
		}
		scope := CursorScope{OperationID: operationID, Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx),
			Filter: strings.Join([]string{string(in.UserID), strconv.FormatBool(in.Active), strconv.FormatBool(in.Speed), strconv.Itoa(in.Limit),
				in.Range, in.FromDate, in.ToDate, in.TZ}, "/"), Sort: "-started_at", Tiebreaker: "id"}
		if in.Cursor != "" {
			var cursor mediaTransferCursor
			if p := cursors.Decode(scope, in.Cursor, &cursor); p != nil {
				return nil, p
			}
			query.After, query.From = cursor.Position, cursor.From
		}
		rows, err := reg.deps.AdminMediaTransfers.List(ctx, query)
		if err != nil {
			return nil, serviceProblem(err)
		}
		next := ""
		if len(rows) > in.Limit {
			rows = rows[:in.Limit]
			if next, err = cursors.Encode(scope, mediaTransferCursor{transferlog.Position{StartedAt: rows[len(rows)-1].StartedAt, ID: rows[len(rows)-1].ID}, query.From}); err != nil {
				return nil, serviceProblem(err)
			}
		}
		items := make([]AdminMediaTransfer, 0, len(rows))
		for _, row := range rows {
			items = append(items, adminMediaTransferOf(row))
		}
		return &AdminMediaTransfersOutput{Body: Paginated(items, next)}, nil
	})
}
