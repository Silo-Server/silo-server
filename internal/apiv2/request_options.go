package apiv2

import (
	"context"
	"strconv"
	"strings"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type requesterOptions interface {
	RequesterOptions(context.Context, mediarequests.Viewer, mediarequests.MediaType, int, ...int) (mediarequests.RequesterOffer, error)
}

type RequestOption struct {
	SingleProfile bool                 `json:"single_profile,omitempty" doc:"The only permitted profile is the default. Submit it without asking for a selection."`
	Version       string               `json:"version,omitempty" enum:"standard,uhd" doc:"Copy this field applies to when version profiles are grouped."`
	Key           string               `json:"key" doc:"Opaque field reference for one destination in this offer."`
	Label         string               `json:"label"`
	Destination   string               `json:"destination,omitempty" doc:"Display label to distinguish destinations when a title has multiple orders."`
	Default       string               `json:"default" doc:"The saved or configured choice. Empty when a selection is required."`
	Choices       []RequestOptionValue `json:"choices"`
}

type RequestOptionValue struct {
	Value string `json:"value" doc:"Opaque choice reference scoped to the field and offer."`
	Label string `json:"label"`
}

type RequestProfile struct {
	Version    string `json:"version" enum:"standard,uhd"`
	Editable   bool   `json:"editable" doc:"The viewer may select a quality profile using the options for this version."`
	Label      string `json:"label,omitempty" doc:"Read-only profile label when safe and known. Otherwise display Server default."`
	SelectedBy string `json:"selected_by,omitempty" enum:"requester,approver" doc:"Role responsible for a saved read-only selection. Omitted for server defaults."`
}

func requestProfiles(profiles []mediarequests.RequestProfile) []RequestProfile {
	var out []RequestProfile
	for _, p := range profiles {
		out = append(out, RequestProfile{Version: p.Version, Editable: p.Editable, Label: p.Label, SelectedBy: p.SelectedBy})
	}
	return out
}

// RequestSelection is the viewer-safe summary of a single active selection.
// Its owner, destination and options stay private.
type RequestSelection struct {
	ResultLabels      []string `json:"result_labels,omitempty" doc:"Display names of the results this selection requires."`
	ID                ID       `json:"id" doc:"Stable request ID of this selection. Use this ID for selection actions."`
	Version           string   `json:"version" enum:"standard,uhd,both,automatic" doc:"Effective result, including required copies. Automatic means the exact outcome is not known."`
	Status            string   `json:"status" doc:"The status of this selection, independent of other versions."`
	Seasons           []int    `json:"seasons,omitempty" doc:"Explicit seasons in this selection. Omitted for movies or automatic coverage."`
	RequestedByViewer bool     `json:"requested_by_viewer" doc:"This profile initiated the selection."`
	Following         bool     `json:"following" doc:"This profile requested or follows this result."`
	CanCancel         bool     `json:"can_cancel" doc:"This profile can withdraw this selection. Rechecked when canceling."`
}

type RequestOptionList struct {
	ResultOffers         []RequestResultOffer  `json:"result_offers,omitempty" doc:"Provider results permitted for this title, requester and season selection."`
	ResultLabels         []string              `json:"result_labels,omitempty" doc:"Saved provider result and required companion labels when reviewing an existing request."`
	Upgrade              bool                  `json:"upgrade,omitempty" doc:"The title is present or has active work. Only offered versions can be added explicitly."`
	Selections           []RequestSelection    `json:"selections,omitempty" doc:"Active selections for this title, with profile-specific actions."`
	Profiles             []RequestProfile      `json:"profiles,omitempty" doc:"Per-copy profile summaries for multi-version requests. Only options carry selectable references."`
	AutomaticUnavailable bool                  `json:"automatic_unavailable,omitempty" doc:"Automatic settings could not be loaded. Only submit an explicit selection the requester has confirmed."`
	RequestedVersion     string                `json:"requested_version,omitempty" enum:"standard,uhd,both" doc:"Explicit version requested. Absent for automatic routing."`
	IncludedVersions     []string              `json:"included_versions,omitempty" doc:"Additional versions required by server policy."`
	Versions             []RequestVersionOffer `json:"versions,omitempty" doc:"Supported, permitted explicit selections for the selected title and scope. The top-level options belong to automatic routing."`

	Saved                        []RequestOptionChoice `json:"saved,omitempty" doc:"Last saved selection labels for this approval, read with the offer. A saved choice may require reselection."`
	ReviewRequired               bool                  `json:"review_required,omitempty" doc:"Saved settings have expired. Confirm the current offer and any required replacement choices before approving. Removed fields use the current locked settings."`
	RequesterReselectionRequired bool                  `json:"requester_reselection_required,omitempty" doc:"The requester must update a setting before this request can be approved."`
	Offer                        string                `json:"offer" doc:"Send as options_offer with the selections. For a read-only review, send an empty options object and the returned offer."`
	Options                      []RequestOption       `json:"options" doc:"Fields the current viewer may choose for this title."`
}

type RequestOptionListOutput struct{ Body RequestOptionList }
type RequestOptionListInput struct {
	RequestMediaDetailInput
	Seasons string `query:"seasons" maxLength:"2200" doc:"Series only. Comma-separated season numbers as in createRequest. Omit for automatic season selection."`
}

func (reg *Registry) listRequestOptions(ctx context.Context, in *RequestOptionListInput) (*RequestOptionListOutput, error) {
	svc, viewer, p := reg.requestViewer(ctx)
	if p != nil {
		return nil, p
	}
	source, ok := svc.(requesterOptions)
	if !ok {
		return nil, unavailable("request options")
	}
	var seasons []int
	if in.Seasons != "" {
		for part := range strings.SplitSeq(in.Seasons, ",") {
			season, err := strconv.Atoi(part)
			if mediarequests.MediaType(in.MediaType) != mediarequests.MediaTypeSeries || err != nil || season < 1 || len(seasons) >= 200 {
				return nil, NewProblem(TypeValidationFailed, "Use up to 200 positive season numbers for a series.").WithErrors(ProblemError{Location: "query.seasons", Code: codeInvalid, Detail: "Invalid season selection."})
			}
			seasons = append(seasons, season)
		}
	}
	offer, err := source.RequesterOptions(ctx, viewer, mediarequests.MediaType(in.MediaType), in.TMDBID, seasons...)
	return requestOptionListOf(offer, err)
}

func requestOptionListOf(offer mediarequests.RequesterOffer, err error) (*RequestOptionListOutput, error) {
	if err != nil {
		return nil, requestProblem(err)
	}
	out := RequestOptionList{Upgrade: offer.Upgrade, Profiles: requestProfiles(offer.Profiles), AutomaticUnavailable: offer.AutomaticUnavailable, Offer: offer.Token, Options: requestOptionFields(offer.Options)}
	for _, selection := range offer.Selections {
		out.Selections = append(out.Selections, RequestSelection{ID: ID(selection.ID), Version: selection.Version, ResultLabels: selection.ResultLabels, Status: string(selection.Status), Seasons: selection.Seasons, RequestedByViewer: selection.RequestedByViewer, Following: selection.Following, CanCancel: selection.CanCancel})
	}
	out.ResultLabels = offer.Saved.ResultLabels()
	out.RequestedVersion, out.IncludedVersions = legacyRequestVersion(offer.Saved.Intent)
	for _, v := range offer.Versions {
		if v.ResultLabel != "" {
			out.ResultOffers = append(out.ResultOffers, RequestResultOffer{ID: v.Selection, Label: v.ResultLabel, Offer: v.Token, Includes: v.Includes, AvailableSeasons: v.AvailableSeasons, Profiles: requestProfiles(v.Profiles), Options: requestOptionFields(v.Options), RequiresApproval: v.RequiresApproval})
			continue
		}
		out.Versions = append(out.Versions, RequestVersionOffer{AvailableSeasons: v.AvailableSeasons, Profiles: requestProfiles(v.Profiles), Version: v.Selection, Offer: v.Token, Options: requestOptionFields(v.Options), RequiresApproval: v.RequiresApproval, Includes: v.Includes})
	}
	return &RequestOptionListOutput{Body: out}, nil
}

func requestOptionFields(options []mediarequests.RequesterOption) []RequestOption {
	fields := make([]RequestOption, 0, len(options))
	for _, option := range options {
		values := make([]RequestOptionValue, 0, len(option.Choices))
		for _, choice := range option.Choices {
			values = append(values, RequestOptionValue{Value: choice.Value, Label: choice.Label})
		}
		fields = append(fields, RequestOption{SingleProfile: option.SingleProfile, Version: option.Version, Key: option.Key, Label: option.Label, Destination: option.Destination, Default: option.Default, Choices: values})
	}
	return fields
}

// RequestOptionChoice contains display text only. Stored choices include
// private provider identifiers and absolute paths.
type RequestOptionChoice struct {
	Version        string `json:"version,omitempty" enum:"standard,uhd" doc:"Copy this field was selected for in a multi-version request."`
	QualityProfile bool   `json:"quality_profile,omitempty" doc:"This saved setting selects a quality profile."`
	Label          string `json:"label"`
	Destination    string `json:"destination,omitempty"`
	ValueLabel     string `json:"value_label"`
	ByAdmin        bool   `json:"by_admin"`
}

func requestOptionChoicesOf(saved mediarequests.RequesterChoices, viewer mediarequests.Viewer) []RequestOptionChoice {
	// Legacy, single-server labels could include provider paths.
	if saved.Version == 0 && !viewer.IsAdmin {
		return nil
	}
	var result []RequestOptionChoice
	for _, c := range saved.Choices {
		result = append(result, RequestOptionChoice{Version: c.Version, QualityProfile: c.IsQualityProfile(), Label: c.Label, Destination: c.Destination, ValueLabel: c.ValueLabel, ByAdmin: c.ByAdmin})
	}
	return result
}

type optionSupport interface {
	RequestOptionsSupported(context.Context) bool
}

func requestOptionsSupported(ctx context.Context, svc any) bool {
	s, ok := svc.(optionSupport)
	return ok && !scopedAPIKey(ctx) && s.RequestOptionsSupported(ctx)
}

type adminRequestApprover interface {
	ApproverOptions(context.Context, mediarequests.Viewer, string) (mediarequests.RequesterOffer, error)
	ApproveWithOptions(context.Context, mediarequests.Viewer, string, string, map[string]string) (*mediarequests.Request, error)
}

func (reg *Registry) listAdminRequestOptions(ctx context.Context, in *MediaRequestGetInput) (*RequestOptionListOutput, error) {
	source, ok := reg.deps.AdminRequests.(adminRequestApprover)
	if !ok {
		return nil, unavailable("approval options")
	}
	viewer := adminRequestViewer(ctx)
	offer, err := source.ApproverOptions(ctx, viewer, string(in.ID))
	out, err := requestOptionListOf(offer, err)
	if err != nil {
		return nil, err
	}
	out.Body.Saved = requestOptionChoicesOf(offer.Saved, viewer)
	out.Body.ReviewRequired = offer.ReviewRequired
	out.Body.RequesterReselectionRequired = offer.RequesterReselectionRequired
	return out, nil
}

type pendingRequestOptions interface {
	PendingOptions(context.Context, mediarequests.Viewer, string) (mediarequests.RequesterOffer, error)
	UpdatePendingOptions(context.Context, mediarequests.Viewer, string, string, map[string]string) (*mediarequests.Request, error)
}

type PendingOptionsInput struct {
	MediaRequestGetInput
	Body struct {
		Options      map[string]string `json:"options" maxProperties:"128" doc:"Opaque field references mapped to values from listPendingRequestOptions."`
		OptionsOffer string            `json:"options_offer" minLength:"1" maxLength:"64" doc:"Offer returned for this pending request and profile."`
	}
}

func (reg *Registry) listPendingRequestOptions(ctx context.Context, in *MediaRequestGetInput) (*RequestOptionListOutput, error) {
	svc, viewer, p := reg.requestViewer(ctx)
	if p != nil {
		return nil, p
	}
	source, ok := svc.(pendingRequestOptions)
	if !ok {
		return nil, unavailable("pending request options")
	}
	return requestOptionListOf(source.PendingOptions(ctx, viewer, string(in.ID)))
}

func (reg *Registry) updatePendingRequestOptions(ctx context.Context, in *PendingOptionsInput) (*MediaRequestOutput, error) {
	svc, viewer, p := reg.requestViewer(ctx)
	if p != nil {
		return nil, p
	}
	source, ok := svc.(pendingRequestOptions)
	if !ok {
		return nil, unavailable("pending request options")
	}
	r, err := source.UpdatePendingOptions(ctx, viewer, string(in.ID), in.Body.OptionsOffer, in.Body.Options)
	if err != nil {
		return nil, requestProblem(err)
	}
	return &MediaRequestOutput{Body: mediaRequestOf(ctx, r, viewer)}, nil
}
