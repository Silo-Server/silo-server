package apiv2

import (
	"context"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type RequestVersionIntent struct {
	Version   int    `json:"version" minimum:"1" maximum:"1" doc:"Intent format version. Use 1."`
	Selection string `json:"selection" enum:"standard,uhd,both" doc:"The exact version or set returned by listRequestOptions."`
	Offer     string `json:"offer" minLength:"1" maxLength:"64" doc:"Scoped offer for this version, including any mandatory extra copy."`
}

func (in *RequestVersionIntent) domain() *mediarequests.CreateVersionIntent {
	if in == nil {
		return nil
	}
	return &mediarequests.CreateVersionIntent{Version: in.Version, Selection: in.Selection, Offer: in.Offer}
}

type RequestVersionOffer struct {
	AvailableSeasons []int            `json:"available_seasons,omitempty" doc:"Series upgrade seasons still available to request for this version. Reload the offer with the exact season selection before submitting."`
	Profiles         []RequestProfile `json:"profiles,omitempty" doc:"Per-copy quality profile summaries including mandatory companions."`
	Version          string           `json:"version" enum:"standard,uhd,both"`
	Offer            string           `json:"offer" doc:"Send in intent.offer and as options_offer when selecting settings."`
	Options          []RequestOption  `json:"options" doc:"Only these fields and opaque choice references apply to this version."`
	RequiresApproval bool             `json:"requires_approval" doc:"The entire selection requires approval. A missing setting can also require manual review."`
	Includes         []string         `json:"includes,omitempty" doc:"Additional versions required by the server, beyond the requested selection."`
}

type versionSupport interface {
	RequestVersionsSupported(context.Context, mediarequests.Viewer) bool
}

func requestVersionsSupported(ctx context.Context, svc any, v mediarequests.Viewer) bool {
	s, ok := svc.(versionSupport)
	return ok && !scopedAPIKey(ctx) && s.RequestVersionsSupported(ctx, v)
}

type RequestVersionPolicy struct {
	Standard *RequestVersionRule `json:"standard,omitempty"`
	UHD      *RequestVersionRule `json:"uhd,omitempty"`
}

type RequestVersionRule struct {
	Allowed         *bool `json:"allowed,omitempty" doc:"Allow this explicit version. Omit to inherit. Without a grant only the automatic plan is available."`
	RequireApproval *bool `json:"require_approval,omitempty" doc:"Require approval for this version. Omit to inherit the ordinary approval policy."`
}

func versionPolicyOf(policy *mediarequests.VersionPolicy) *RequestVersionPolicy {
	rule := func(r mediarequests.VersionRule) *RequestVersionRule {
		if r.Allowed == nil && r.RequireApproval == nil {
			return nil
		}
		return &RequestVersionRule{Allowed: r.Allowed, RequireApproval: r.RequireApproval}
	}
	if policy == nil {
		return &RequestVersionPolicy{}
	}
	return &RequestVersionPolicy{Standard: rule(policy.Standard), UHD: rule(policy.UHD)}
}

func (policy *RequestVersionPolicy) domain() *mediarequests.VersionPolicy {
	if policy == nil {
		return nil
	}
	rule := func(r *RequestVersionRule) mediarequests.VersionRule {
		if r == nil {
			return mediarequests.VersionRule{}
		}
		return mediarequests.VersionRule{Allowed: r.Allowed, RequireApproval: r.RequireApproval}
	}
	return &mediarequests.VersionPolicy{Standard: rule(policy.Standard), UHD: rule(policy.UHD)}
}
