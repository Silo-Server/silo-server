package requests

import (
	"context"
	"slices"
	"strings"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// RequesterChoices is private storage. A value can be an upstream ID or a
// folder. Clients receive only labels and opaque, scoped offer references.
type RequesterChoices struct {
	Version       int               `json:"version,omitempty"`
	IntegrationID string            `json:"integration_id,omitempty"` // single-destination representation
	Choices       []RequesterChoice `json:"choices,omitempty"`
}

type RequesterChoice struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Value       string `json:"value"`
	ValueLabel  string `json:"value_label"`
	ByAdmin     bool   `json:"by_admin,omitempty"`
	ActorID     int    `json:"actor_id,omitempty"`
	ProfileID   string `json:"profile_id,omitempty"`
	Destination string `json:"destination,omitempty"`
	Binding     string `json:"binding,omitempty"`
}

type RequesterOffer struct {
	Token   string
	Options []RequesterOption
}

type RequesterOption struct {
	Key, Label, Destination, Default string
	Choices                          []RouterOption
}

func optionError(field, message string) error {
	return &ValidationError{FieldErrors: map[string]string{field: message}}
}

var errStaleOptions = optionError("options_offer", "Request options changed. Review the current choices and try again.")

const reviewChoices = "A request setting is missing or has changed. Review the choices before approval."

func (s *Service) ApproverOptions(ctx context.Context, viewer Viewer, id string) (RequesterOffer, error) {
	req, err := s.pendingForApproval(ctx, viewer, id)
	if err != nil {
		return RequesterOffer{}, err
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		return RequesterOffer{}, err
	}
	catalog, err := s.requestCatalog(ctx, *req, fc)
	if err != nil {
		return RequesterOffer{}, err
	}
	return catalog.offer(*req, viewer, true), nil
}

func (s *Service) pendingForApproval(ctx context.Context, viewer Viewer, id string) (*Request, error) {
	if !viewer.IsAdmin {
		return nil, ErrForbidden
	}
	req, err := s.store.GetRequest(ctx, strings.TrimSpace(id))
	if err != nil {
		return nil, err
	}
	if req.Status != StatusPending || req.Outcome != OutcomeActive {
		return nil, ErrInvalidState
	}
	return req, nil
}

func (s *Service) ApproveWithOptions(ctx context.Context, viewer Viewer, id, offer string, picks map[string]string) (*Request, error) {
	req, err := s.pendingForApproval(ctx, viewer, id)
	if err != nil {
		return nil, err
	}
	choices, review, err := s.selectOptions(ctx, *req, viewer, true, offer, picks)
	if err != nil {
		return nil, err
	}
	if review {
		return nil, optionError("options", reviewChoices)
	}
	approved, err := s.store.SavePending(ctx, *req, StatusApproved, viewer, choices, false)
	if err != nil {
		return nil, err
	}
	s.notifyApproval(ctx, *approved, ApprovalOriginAdmin)
	return s.withLibraryContent(ctx, s.submitAfterCommit(ctx, *approved, viewer)), nil
}

// A caller without a form (including watchlists, batch approvals and older
// clients) may use a valid saved default. Never pick the first list entry.
func (s *Service) selectOptions(ctx context.Context, req Request, viewer Viewer, admin bool, token string, picks map[string]string) (RequesterChoices, bool, error) {
	supplied := token != "" || len(picks) > 0
	if _, ok := s.store.(RoutingModeStore); !ok && !supplied && len(req.RequesterChoices.Choices) == 0 {
		return RequesterChoices{}, false, nil
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		return RequesterChoices{}, false, err
	}
	catalog, err := s.requestCatalog(ctx, req, fc)
	if err != nil {
		if !supplied && !admin {
			return RequesterChoices{}, true, nil
		}
		return RequesterChoices{}, false, optionError("options", "Request options could not be checked. Try again.")
	}
	return catalog.selectValues(req, viewer, admin, token, picks)
}

func (f optionField) saved(req Request) (RequesterChoice, bool) {
	for _, c := range req.RequesterChoices.Choices {
		if c.Key != f.Field.Key || !f.allows(c.ByAdmin) {
			continue
		}
		if c.Binding == f.Binding || req.RequesterChoices.Version == 0 && req.RequesterChoices.IntegrationID == f.IntegrationID {
			if index := slices.IndexFunc(f.Field.Options, func(v *v1.AdminFormOption) bool { return v.Value == c.Value }); index >= 0 {
				if req.RequesterChoices.Version == 0 {
					c.Label = safeOptionLabel(f.Field.Label, "Setting")
					c.ValueLabel = f.label(index, false)
					c.Destination = f.Destination
				}
				c.Binding = f.Binding
				return c, true
			}
		}
	}
	return RequesterChoice{}, false
}

func (c *optionCatalog) selectValues(req Request, viewer Viewer, admin bool, token string, picks map[string]string) (RequesterChoices, bool, error) {
	offer := c.offer(req, viewer, admin)
	if token != offer.Token && (token != "" || len(picks) > 0) {
		return RequesterChoices{}, false, errStaleOptions
	}
	var result RequesterChoices
	var found, kept int
	var review bool
	for _, f := range c.Fields {
		key := optionID(token, f.Binding, f.Field.Key)
		pick, selected := picks[key]
		choice, saved := f.saved(req)
		if saved {
			kept++
		}
		if selected {
			if !f.allows(admin) || token == "" {
				return RequesterChoices{}, false, errStaleOptions
			}
			i := slices.IndexFunc(f.Field.Options, func(v *v1.AdminFormOption) bool { return optionID(token, key, v.Value) == pick })
			if i < 0 {
				return RequesterChoices{}, false, errStaleOptions
			}
			found++
			value := f.Field.Options[i].Value
			if !saved || choice.Value != value {
				choice = RequesterChoice{Key: f.Field.Key, Label: safeOptionLabel(f.Field.Label, "Setting"), Value: value, ValueLabel: f.label(i, false), Binding: f.Binding, Destination: f.Destination, ByAdmin: admin, ActorID: viewer.UserID, ProfileID: viewer.ProfileID}
			}
		}
		if saved || selected {
			result.Version = 1
			result.Choices = append(result.Choices, choice)
		} else if f.Field.Required && !slices.ContainsFunc(f.Field.Options, func(v *v1.AdminFormOption) bool { return v.Value == f.Field.DefaultValue.GetStringValue() }) {
			review = true
		}
	}
	if found != len(picks) {
		return RequesterChoices{}, false, errStaleOptions
	}
	if kept != len(req.RequesterChoices.Choices) {
		// A new selection must explicitly replace every stale choice. A
		// requester's permission never grants access to the approving admin.
		if len(picks) == 0 || len(picks) != len(offer.Options) || !canReplaceStale(req, result) {
			return RequesterChoices{}, false, errStaleOptions
		}
	}
	return result, review, nil
}

func canReplaceStale(req Request, fresh RequesterChoices) bool {
	counts := map[string]int{}
	for _, c := range fresh.Choices {
		counts[c.Key]++
	}
	for _, old := range req.RequesterChoices.Choices {
		counts[old.Key]--
		if counts[old.Key] < 0 {
			return false
		}
	}
	return true
}

// Resolve only against the original owner, slot and variant. A provider ID
// can be reused by an entirely different destination after a route edit.
type actionSettings struct {
	revision string
	values   map[string]any
}

func (s *Service) bindOptions(ctx context.Context, req Request, fc *fulfillContext, destinations []destinationPlan) error {
	if !fc.optionsEnabled(req.MediaType) && len(req.RequesterChoices.Choices) == 0 {
		return nil
	}
	catalog, err := s.requestCatalog(ctx, req, fc)
	if err != nil {
		return err
	}
	resolved, review, err := catalog.selectValues(req, Viewer{}, false, "", nil)
	if err != nil || review {
		return errStaleOptions
	}
	byAction := map[string]actionSettings{}
	for _, f := range catalog.Fields {
		for _, pick := range resolved.Choices {
			if pick.Binding != f.Binding || pick.Key != f.Field.Key {
				continue
			}
			settings := byAction[f.Action]
			if settings.values == nil {
				settings = actionSettings{revision: f.Revision, values: map[string]any{}}
			}
			settings.values[pick.Key] = pick.Value
			byAction[f.Action] = settings
		}
	}
	for i := range destinations {
		destinations[i].settings = byAction
	}
	return nil
}

func (s *Service) pendingForOwner(ctx context.Context, viewer Viewer, id string) (*Request, error) {
	if err := validateViewer(viewer); err != nil {
		return nil, err
	}
	if err := s.ensureViewerRequestsAllowed(ctx, viewer); err != nil {
		return nil, err
	}
	req, err := s.GetRequest(ctx, viewer, id)
	if err != nil {
		return nil, err
	}
	if req.RequestedByUserID != viewer.UserID || req.RequestedByProfileID != viewer.ProfileID {
		return nil, ErrForbidden
	}
	if req.Outcome != OutcomeActive || req.Status != StatusPending || len(req.Targets) != 0 {
		return nil, ErrInvalidState
	}
	policy, err := s.EffectivePolicy(ctx, viewer.UserID)
	if err != nil {
		return nil, err
	}
	if err = validateCreateAccess(policy); err != nil {
		return nil, err
	}
	if err = s.ensureCreateAllowedByCeiling(ctx, viewer, CreateRequestInput{MediaType: req.MediaType, TMDBID: req.TMDBID}); err != nil {
		return nil, err
	}
	return req, nil
}

func (s *Service) PendingOptions(ctx context.Context, viewer Viewer, id string) (RequesterOffer, error) {
	req, err := s.pendingForOwner(ctx, viewer, id)
	if err != nil {
		return RequesterOffer{}, err
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		return RequesterOffer{}, err
	}
	catalog, err := s.requestCatalog(ctx, *req, fc)
	if err != nil {
		return RequesterOffer{}, err
	}
	return catalog.offer(*req, viewer, false), nil
}

func (s *Service) UpdatePendingOptions(ctx context.Context, viewer Viewer, id, offer string, picks map[string]string) (*Request, error) {
	req, err := s.pendingForOwner(ctx, viewer, id)
	if err != nil {
		return nil, err
	}
	if offer == "" || len(picks) == 0 {
		return nil, errStaleOptions
	}
	choices, review, err := s.selectOptions(ctx, *req, viewer, false, offer, picks)
	if err != nil {
		return nil, err
	}
	updated, err := s.store.SavePending(ctx, *req, StatusPending, viewer, choices, review)
	if err != nil {
		return nil, err
	}
	return s.withLibraryContent(ctx, updated), nil
}
