package apiv2

import mediarequests "github.com/Silo-Server/silo-server/internal/requests"

// RequestTarget is one order. Two orders can share a quality or omit it.
type RequestTarget struct {
	CanClose        bool    `json:"can_close,omitempty" doc:"An unscoped administrator can stop tracking this copy in Silo."`
	Attempt         *int    `json:"attempt,omitempty" doc:"The attempt to send when closing this copy. Zero for a legacy target."`
	Closed          bool    `json:"closed,omitempty" doc:"An administrator stopped tracking this copy in Silo."`
	LibraryVerified *bool   `json:"library_verified,omitempty" doc:"Unscoped admin reads of multi-copy legacy requests. Silo found a matching file or complete season coverage at this resolution."`
	Optional        bool    `json:"optional,omitempty" doc:"Unscoped admins only. This extra order does not delay delivery of the required copies."`
	ID              ID      `json:"id" example:"42"`
	RequestID       ID      `json:"request_id" example:"1834729"`
	IntegrationID   string  `json:"integration_id,omitempty" doc:"Admins only: the download server holding this target"`
	IntegrationKind string  `json:"integration_kind,omitempty" doc:"Admins only: the download server's kind" example:"radarr"`
	InstanceName    string  `json:"instance_name,omitempty" doc:"Admins only, and left out of the admin request list for API keys with scopes: the download server's name"`
	Quality         string  `json:"quality" doc:"Empty when the order has no exact resolution" example:"1080p"`
	Variant         string  `json:"variant,omitempty" doc:"Public version or order label supplied by the plugin" example:"Standard"`
	Dispatch        string  `json:"dispatch,omitempty" doc:"Unscoped admins only. Submission state of a planned order" example:"accepted"`
	IsAnime         bool    `json:"is_anime"`
	ExternalID      string  `json:"external_id,omitempty" doc:"Admins only: the integration's own identifier"`
	ExternalStatus  string  `json:"external_status,omitempty" doc:"Admins only: the status as the download server reports it"`
	Status          string  `json:"status" example:"queued"`
	LastError       string  `json:"last_error,omitempty" doc:"Admins only, and left out of the admin request list for API keys with scopes: why the download server failed this target"`
	RouteName       string  `json:"route_name,omitempty" doc:"Admins only, and left out of the admin request list for API keys with scopes: the routing rule that sent this target to its server, as named when it was sent"`
	CreatedAt       Instant `json:"created_at" example:"2026-01-02T03:04:05.000Z"`
	UpdatedAt       Instant `json:"updated_at" example:"2026-01-02T03:04:05.000Z"`
	// Download is set while the target's router plugin reports progress.
	Download *RequestDownload `json:"download,omitempty" doc:"How far this target's downloads are, while its download server reports them"`
}

func requestTargetsOf(r *mediarequests.Request, admin bool) []RequestTarget {
	out := make([]RequestTarget, 0, len(r.Targets))
	for _, t := range r.Targets {
		target := RequestTarget{
			ID: IDFromInt(t.ID), RequestID: ID(t.RequestID), Quality: string(t.Quality), Variant: t.Variant, IsAnime: t.IsAnime,
			Status: string(t.Status), CreatedAt: NewInstant(t.CreatedAt), UpdatedAt: NewInstant(t.UpdatedAt),
			Download: requestDownloadOf(t.Download), Closed: t.Closed,
		}
		if admin {
			if r.CanCloseCopy(t) {
				target.CanClose = true
				target.Attempt = new(t.Attempt)
			}
			target.Dispatch = t.Dispatch
			target.Optional = t.Optional
			target.LibraryVerified = t.LibraryVerified
			target.IntegrationID, target.IntegrationKind, target.InstanceName = t.IntegrationID, t.IntegrationKind, t.InstanceName
			target.ExternalID, target.ExternalStatus, target.LastError, target.RouteName = t.ExternalID, t.ExternalStatus, t.LastError, t.RouteName
		}
		out = append(out, target)
	}
	return out
}

// withholdRequestDeployment drops what names the admin's download setup from
// a request and its targets for a scoped key: the free-text failures, which
// can name download servers, their addresses and routing rules, and each
// target's server name and routing-rule name. The monitoring scope never
// reads that configuration; integration_kind still says what kind of server
// took the target.
func withholdRequestDeployment(r *MediaRequest) {
	r.CanClose = false
	r.CanWithdrawPrepared = false
	r.CanRetryRequired = false
	r.LastError = ""
	for i := range r.Targets {
		r.Targets[i].CanClose = false
		r.Targets[i].Attempt = nil
		r.Targets[i].Closed = false
		r.Targets[i].Dispatch = ""
		r.Targets[i].Optional = false
		r.Targets[i].LibraryVerified = nil
		r.Targets[i].LastError, r.Targets[i].InstanceName, r.Targets[i].RouteName = "", "", ""
	}
}
