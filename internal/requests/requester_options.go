package requests

import (
	"context"
	"errors"
	"slices"
	"strings"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
)

// RequesterChoices is private storage. A value can be an upstream ID or a
// folder. Clients receive only labels and opaque, scoped offer references.
type RequesterChoices struct {
	RequiredResults  []resultRequirement `json:"required_results,omitempty"`
	OriginalResults  []resultRequirement `json:"original_results,omitempty"`
	OriginalIntent   *VersionIntent      `json:"original_intent,omitempty"`
	AutomaticVersion string              `json:"automatic_version,omitempty"`
	Intent           *VersionIntent      `json:"intent,omitempty"`
	Version          int                 `json:"version,omitempty"`
	IntegrationID    string              `json:"integration_id,omitempty"` // single-destination representation
	Choices          []RequesterChoice   `json:"choices,omitempty"`
}

type RequesterChoice struct {
	Role        string `json:"role,omitempty"`
	Version     string `json:"version,omitempty"`
	Key         string `json:"key"`
	Label       string `json:"label"`
	Value       string `json:"value"`
	ValueLabel  string `json:"value_label"`
	ByAdmin     bool   `json:"by_admin,omitempty"`
	ActorID     int    `json:"actor_id,omitempty"`
	ProfileID   string `json:"profile_id,omitempty"`
	Destination string `json:"destination,omitempty"`
	Binding     string `json:"binding,omitempty"`
	Action      string `json:"action,omitempty"`
}

func (c RequesterChoice) IsQualityProfile() bool {
	if c.Role == "" {
		return legacyFieldRole(c.Key) == fulfillment.FieldRoleProfile
	}
	return c.Role == fulfillment.FieldRoleProfile
}

type RequestProfile struct {
	Version, Label, SelectedBy string
	Editable                   bool
}

type RequesterOffer struct {
	Upgrade                      bool
	Selections                   []RequestSelection
	Profiles                     []RequestProfile
	AutomaticUnavailable         bool
	Versions                     []VersionOffer
	Saved                        RequesterChoices
	ReviewRequired               bool
	RequesterReselectionRequired bool
	Token                        string
	Options                      []RequesterOption
}

type RequesterOption struct {
	SingleProfile                             bool
	Key, Label, Destination, Default, Version string
	Choices                                   []RouterOption
}

func optionError(field, message string) error {
	return &ValidationError{FieldErrors: map[string]string{field: message}}
}

var errNoCompatibleProfile = optionError("options", "No compatible quality profile is available for this request.")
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
	return catalog.displayOffer(ctx, *req, viewer, true), nil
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
	if _, ok := s.store.(RoutingModeStore); !ok && !supplied && !req.RequesterChoices.bound() {
		return RequesterChoices{}, false, nil
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		return RequesterChoices{}, false, err
	}
	catalog, err := s.requestCatalog(ctx, req, fc)
	if err != nil {
		// The legacy fallbacks below omit all choices. A result provider
		// must first describe what would satisfy the request.
		if catalog.bindResults {
			return RequesterChoices{}, false, err
		}
		// Watchlist and older clients have no picker. Keep their requests
		// pending until an administrator fixes the missing profile.
		if req.ID == "" && !supplied && errors.Is(err, errNoCompatibleProfile) {
			return RequesterChoices{}, true, nil
		}
		// With no selections to authorize, a temporary outage can use the
		// normal submission backoff. bindOptions checks all required defaults
		// before any plan is recorded and returns missing choices to review.
		if !supplied && !req.RequesterChoices.bound() && errors.Is(err, ErrIntegrationUnreachable) {
			return req.RequesterChoices, false, nil
		}
		return RequesterChoices{}, false, err
	}
	choices, review, err := catalog.selectValues(req, viewer, admin, token, picks)
	// Only an administrator approving the current routes can revise an
	// automatic reservation. Paused plans retain their reservation and wait
	// for planning to resume rather than falling back to legacy routing.
	reapprove := admin && req.RequesterChoices.AutomaticVersion != "" && req.RequesterChoices.Intent == nil
	if (req.ID == "" || reapprove) && fc.activation.plansActive(req.MediaType) {
		choices.AutomaticVersion = automaticReservation(selectActions(fc.routesFor(req.MediaType), req), choices.RequiredResults)
	}
	return choices, review, err
}

// A route can keep its slot name after a change of variant. Reserve the
// same tier the planned job will use. An unrestricted result has no tier.
func automaticReservation(actions []chosenAction, results []resultRequirement) string {
	if len(actions) != 1 || !actions[0].Required {
		return ""
	}
	slot := actions[0].Slot
	if slot != legacyStandardSlot && slot != versionUHD {
		return ""
	}
	if len(results) != 1 || results[0].ResultID == "" {
		return slot
	}
	a := results[0].Attributes
	if a.GetHeight() == 0 && a.GetMaxHeight() == 0 {
		return ""
	}
	return results[0].tier()
}

// An old pending record can contain raw provider paths as labels. Keep
// its private value for review without promoting those labels to v1.
func expiredChoice(req Request, c RequesterChoice) RequesterChoice {
	if req.RequesterChoices.Version == 0 {
		c.Label = "Setting"
		c.ValueLabel = "Needs review"
		c.Destination = ""
	}
	return c
}

// A binding describes the exact server that issued a choice. The action
// identifies which field needs reselection if that binding has expired.
func (f optionField) previous(req Request) (int, RequesterChoice, bool) {
	for i, c := range req.RequesterChoices.Choices {
		if c.Key != f.Field.Key {
			continue
		}
		legacy := req.RequesterChoices.Version == 0 && req.RequesterChoices.IntegrationID == f.IntegrationID
		if legacy && legacyFieldRole(c.Key) != f.role {
			return i, expiredChoice(req, c), false
		}
		if !legacy && c.Binding != f.Binding {
			if c.Action != "" && c.Action == f.Action {
				return i, expiredChoice(req, c), false
			}
			continue
		}
		index := slices.IndexFunc(f.Field.Options, func(v *v1.AdminFormOption) bool { return v.Value == c.Value })
		if !f.allows(c.ByAdmin) || index < 0 {
			return i, expiredChoice(req, c), false
		}
		if legacy {
			c.Label = safeOptionLabel(f.Field.Label, "Setting")
			c.ValueLabel = f.label(index, false)
		}
		c.Version, c.Destination = f.Version, f.Destination
		c.Binding, c.Action = f.Binding, f.Action
		c.Role = f.role
		return i, c, true
	}
	return -1, RequesterChoice{}, false
}

func (f optionField) missingDefault() bool {
	return f.Field.Required && !slices.ContainsFunc(f.Field.Options, func(v *v1.AdminFormOption) bool { return v.Value == f.Field.DefaultValue.GetStringValue() })
}

func (f optionField) selected(viewer Viewer, admin bool, token, key, pick string) (RequesterChoice, error) {
	if !f.allows(admin) || token == "" {
		return RequesterChoice{}, errStaleOptions
	}
	i := slices.IndexFunc(f.Field.Options, func(v *v1.AdminFormOption) bool { return optionID(token, key, v.Value) == pick })
	if i < 0 {
		return RequesterChoice{}, errStaleOptions
	}
	return RequesterChoice{Role: f.role, Version: f.Version, Key: f.Field.Key, Label: safeOptionLabel(f.Field.Label, "Setting"), Value: f.Field.Options[i].Value, ValueLabel: f.label(i, false), Binding: f.Binding, Action: f.Action, Destination: f.Destination, ByAdmin: admin, ActorID: viewer.UserID, ProfileID: viewer.ProfileID}, nil
}

func (c *optionCatalog) selectValues(req Request, viewer Viewer, admin bool, token string, picks map[string]string) (RequesterChoices, bool, error) {
	offer := c.offer(req, viewer, admin)
	if token != offer.Token && (token != "" || len(picks) > 0) {
		return RequesterChoices{}, false, errStaleOptions
	}
	if saved := req.RequesterChoices.RequiredResults; len(saved) != 0 && !sameResults(saved, c.required) {
		return RequesterChoices{}, false, errStaleOptions
	}
	result := RequesterChoices{Intent: req.RequesterChoices.Intent, AutomaticVersion: req.RequesterChoices.AutomaticVersion, RequiredResults: c.required}
	if admin && result.Intent != nil {
		approved := *result.Intent
		approved.RequiresApproval = true
		result.Intent = &approved
	}
	var found int
	var review bool
	matched := make(map[int]bool)
	for _, f := range c.Fields {
		key := optionID(token, f.Binding, f.Field.Key)
		pick, selected := picks[key]
		index, choice, valid := f.previous(req)
		if index >= 0 {
			if matched[index] {
				return RequesterChoices{}, false, errStaleOptions
			}
			matched[index] = true
		}
		switch {
		case selected:
			fresh, err := f.selected(viewer, admin, token, key, pick)
			if err != nil {
				return RequesterChoices{}, false, err
			}
			found++
			if !valid || choice.Value != fresh.Value {
				choice = fresh
			}
		case index < 0:
			review = review || f.missingDefault()
			continue
		case !valid:
			// An owner can refresh their settings without changing an expired
			// approver-only setting. That setting must still block dispatch.
			if admin || token == "" || f.allows(false) {
				return RequesterChoices{}, false, errStaleOptions
			}
			review = true
		}
		result.Choices = append(result.Choices, choice)
	}
	if found != len(picks) {
		return RequesterChoices{}, false, errStaleOptions
	}
	for i, old := range req.RequesterChoices.Choices {
		if matched[i] {
			continue
		}
		// A locked or removed field may only be dropped by an administrator
		// who explicitly confirmed the current offer. No background fallback.
		if token == "" {
			return RequesterChoices{}, false, errStaleOptions
		}
		if !admin {
			result.Choices = append(result.Choices, expiredChoice(req, old))
			review = true
		}
	}
	if len(result.Choices) > 0 {
		result.Version = 1
	}
	return result, review, nil
}

// Resolve only against the original owner, slot and variant. A provider ID
// can be reused by an entirely different destination after a route edit.
type actionSettings struct {
	revision string
	values   map[string]any
}

func (s *Service) bindOptions(ctx context.Context, req Request, fc *fulfillContext, destinations []destinationPlan) error {
	if !fc.optionsEnabled(req.MediaType) && !req.RequesterChoices.bound() {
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
	byAction := catalog.defaults
	if byAction == nil {
		byAction = map[string]actionSettings{}
	}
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
	return catalog.displayOffer(ctx, *req, viewer, false), nil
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

func (r RequesterChoices) bound() bool {
	return r.Intent != nil || len(r.Choices) > 0 || len(r.RequiredResults) > 0
}
