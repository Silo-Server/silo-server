package apiv2

import (
	"context"
	"strconv"
	"strings"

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
	FileSize      *int64          `json:"file_size" minimum:"1" doc:"Size of the library file in bytes when the transfer started; null when unknown. A prepared download has its own size, so bytes_sent need not reach it"`
	BytesSent     int64           `json:"bytes_sent" minimum:"0" doc:"Bytes the server measured itself sending. It exceeds the file's size when a client asks for parts of it again"`
	RequestCount  int64           `json:"request_count" minimum:"0" doc:"HTTP requests the transfer took; a client that seeks or resumes makes many"`
	Active        bool            `json:"active" doc:"The transfer has not ended. One whose client went quiet stays active for some minutes, because the client may resume"`
	OpenRequests  int             `json:"open_requests" minimum:"0" doc:"Requests being answered when the transfer was last saved"`
	StartedAt     Instant         `json:"started_at" doc:"When the first request of the transfer arrived"`
	LastByteAt    NullableInstant `json:"last_byte_at" doc:"When bytes last reached the client"`
	EndedAt       NullableInstant `json:"ended_at" doc:"When the last byte was sent, once the transfer has ended; null while it is active"`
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
		LastByteAt: nullableInstantOf(t.LastByteAt), EndedAt: nullableInstantOf(t.EndedAt), NodeID: t.NodeID, ClientIP: t.ClientIP,
		ClientName: t.ClientName, ClientVersion: t.ClientVersion, UserAgent: t.UserAgent, DeviceID: t.DeviceID,
	}
}

func registerAdminMediaTransfers(reg *Registry) {
	const operationID = "listAdminMediaTransfers"
	cursors := NewCursors(reg.deps.CursorSecret)
	op := Operation{Operation: humaOp("GET", Prefix+"/admin/media-transfers", operationID, "admin", "List the media files sent outside a playback session, newest first, as the servers measured them."), Class: ClassActingAdmin, ServiceBacked: true}
	Register(reg, op, func(ctx context.Context, in *AdminMediaTransfersInput) (*AdminMediaTransfersOutput, error) {
		if reg.deps.AdminMediaTransfers == nil {
			return nil, unavailable("media transfer record")
		}
		query := transferlog.Query{Active: in.Active, Limit: in.Limit + 1}
		if in.UserID != "" {
			user, p := in.UserID.positive("query.user_id")
			if p != nil {
				return nil, p
			}
			query.UserID = user
		}
		scope := CursorScope{OperationID: operationID, Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx),
			Filter: string(in.UserID) + "/" + strconv.FormatBool(in.Active) + "/" + strconv.Itoa(in.Limit), Sort: "-started_at", Tiebreaker: "id"}
		if in.Cursor != "" {
			if p := cursors.Decode(scope, in.Cursor, &query.After); p != nil {
				return nil, p
			}
		}
		rows, err := reg.deps.AdminMediaTransfers.List(ctx, query)
		if err != nil {
			return nil, serviceProblem(err)
		}
		next := ""
		if len(rows) > in.Limit {
			rows = rows[:in.Limit]
			if next, err = cursors.Encode(scope, transferlog.Position{StartedAt: rows[len(rows)-1].StartedAt, ID: rows[len(rows)-1].ID}); err != nil {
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
