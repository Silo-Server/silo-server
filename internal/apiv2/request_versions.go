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

type RequestResultIntent struct {
	ID    string `json:"id" pattern:"^result-[0-9a-f]{32}$" minLength:"39" maxLength:"39" doc:"Use the opaque ID from result_offers for this title."`
	Offer string `json:"offer" minLength:"1" maxLength:"64" doc:"The current offer for this result, profile and season selection."`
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

// Older clients decode these values as a closed set. Never send a result
// reference or a provider's display label in place of a version enum.
func legacyRequestVersion(intent *mediarequests.VersionIntent) (string, []string) {
	if intent != nil && intent.ResultLabel == "" {
		switch intent.Selection {
		case "standard", "uhd", "both":
			return intent.Selection, intent.Includes
		}
	}
	return "", nil
}

type RequestResultOffer struct {
	ID               string           `json:"id" doc:"Opaque result reference. Send this value in result_intent.id."`
	Label            string           `json:"label" doc:"Display name of the result offered by the provider."`
	Offer            string           `json:"offer" doc:"Token for result_intent.offer and options_offer when selecting settings."`
	Includes         []string         `json:"includes,omitempty" doc:"Display names of additional results required with this choice."`
	AvailableSeasons []int            `json:"available_seasons,omitempty" doc:"Seasons missing this result. Reload the offer for the selected seasons before submitting."`
	Options          []RequestOption  `json:"options" doc:"Settings applicable to this offer."`
	Profiles         []RequestProfile `json:"profiles,omitempty" doc:"Profile summaries for applicable copies."`
	RequiresApproval bool             `json:"requires_approval" doc:"Whether an administrator must approve this selection."`
}

type versionSupport interface {
	RequestVersionsSupported(context.Context, mediarequests.Viewer) bool
}

func requestVersionsSupported(ctx context.Context, svc any, v mediarequests.Viewer) bool {
	s, ok := svc.(versionSupport)
	return ok && !scopedAPIKey(ctx) && s.RequestVersionsSupported(ctx, v)
}

type resultSupport interface {
	RequestResultsSupported(context.Context, mediarequests.Viewer) bool
}

func requestResultsSupported(ctx context.Context, svc any, v mediarequests.Viewer) bool {
	s, ok := svc.(resultSupport)
	return ok && !scopedAPIKey(ctx) && v.GrantedAppKeyID == "" && s.RequestResultsSupported(ctx, v)
}

type RequestVersionPolicy struct {
	Standard *RequestVersionRule           `json:"standard,omitempty"`
	UHD      *RequestVersionRule           `json:"uhd,omitempty"`
	Results  map[string]RequestVersionRule `json:"results,omitempty" maxProperties:"256" doc:"Overrides by opaque result_ref from the integration description. Omit to preserve existing result rules or send an empty object to clear them."`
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
	out := &RequestVersionPolicy{Standard: rule(policy.Standard), UHD: rule(policy.UHD)}
	if policy.Results != nil {
		out.Results = make(map[string]RequestVersionRule, len(policy.Results))
		for id, r := range policy.Results {
			out.Results[id] = RequestVersionRule(r)
		}
	}
	return out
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
	out := &mediarequests.VersionPolicy{Standard: rule(policy.Standard), UHD: rule(policy.UHD)}
	if policy.Results != nil {
		out.Results = make(map[string]mediarequests.VersionRule, len(policy.Results))
		for id, r := range policy.Results {
			out.Results[id] = mediarequests.VersionRule(r)
		}
	}
	return out
}
