package requests

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"google.golang.org/protobuf/proto"
)

// resultRequirement preserves the requester's intended delivery across
// approval and replanning. Connection and operation IDs identify execution.
type resultRequirement struct {
	PluginID     string                    `json:"plugin_id"`
	CapabilityID string                    `json:"capability_id"`
	ResultID     string                    `json:"result_id,omitempty"`
	Label        string                    `json:"label,omitempty"`
	Attributes   *v1.FulfillmentAttributes `json:"attributes,omitempty"`
	unsupported  json.RawMessage
}

// Only the provider and capability define the namespace of a result.
// A form token separately binds the destination, requester and title.
func resultRef(in Integration, resultID string) string {
	if in.PluginID == "" || in.CapabilityID == "" || resultID == "" {
		return ""
	}
	return "result-" + optionID(in.PluginID, in.CapabilityID, resultID)
}

func safeResultLabel(in Integration, v *v1.FulfillmentVariant) string {
	label := strings.TrimSpace(safeOptionLabel(v.GetLabel(), ""))
	if label == "" || label == in.ID || label == in.BaseURL || rejectCredentialEcho(in.APIKeyRef, label) != nil {
		return ""
	}
	// The provider publishes the label of a requestable variant. An
	// administrator may also use that label as the connection name.
	if !v.GetRequestable() && strings.EqualFold(label, in.Name) {
		return ""
	}
	return label
}

func (f RouterFeatures) matchesProvider(in Integration) bool {
	return f.PluginID == "" || in.PluginID == "" || f.PluginID == in.PluginID
}

func (c RequesterChoices) ResultLabels() []string {
	if intent := c.Intent; intent != nil {
		if intent.ResultLabel == "" {
			return nil
		}
		return append([]string{intent.ResultLabel}, intent.Includes...)
	}
	var labels []string
	for _, r := range c.RequiredResults {
		if r.Label != "" {
			labels = append(labels, r.Label)
		}
	}
	return labels
}

// Keep newer requirements intact on older workers. One unreadable result
// blocks its own request, while the rest of the queue can still reconcile.
func (r *resultRequirement) UnmarshalJSON(raw []byte) error {
	type known resultRequirement
	var decoded known
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&decoded) == nil && decoded.PluginID != "" && decoded.CapabilityID != "" {
		*r = resultRequirement(decoded)
	} else {
		*r = resultRequirement{unsupported: bytes.Clone(raw)}
	}
	return nil
}

func (r resultRequirement) MarshalJSON() ([]byte, error) {
	if r.unsupported != nil {
		return r.unsupported, nil
	}
	type known resultRequirement
	return json.Marshal(known(r))
}

// Only advertise facts the catalog checks on the same present file.
func resultsHost() *v1.FulfillmentHost {
	return &v1.FulfillmentHost{Evidence: []string{fulfillment.EvidenceHeight, fulfillment.EvidenceAudioLanguage}}
}

func (in Integration) fulfillmentHost() *v1.FulfillmentHost {
	if in.supportsResults {
		return resultsHost()
	}
	return nil
}

// Automatic routing also needs a snapshot when a provider declares results.
// Read installed metadata first. Routers without this feature need no probe.
func (s *Service) hasResultProvider(ctx context.Context, fc *fulfillContext, req Request) (bool, error) {
	if !fc.activation.plansActive(req.MediaType) {
		return false, nil
	}
	var selected []chosenAction
	if routes := fc.routesFor(req.MediaType); hasActions(routes) {
		selected = selectActions(routes, req)
	}
	for _, in := range fc.integrations {
		if !eligibleRouterConnection(in, req.MediaType) || len(selected) > 0 && !slices.ContainsFunc(selected, func(a chosenAction) bool { return a.IntegrationID == in.ID }) {
			continue
		}
		f, err := s.routerFeatures(ctx, fc, *in.InstallationID, in.CapabilityID)
		if err != nil {
			return false, err
		}
		if !f.matchesProvider(in) {
			return false, errPlanUnavailable
		}
		if f.SupportsResults {
			return true, nil
		}
	}
	return false, nil
}

// Compare as a set. A plugin can choose another authorized connection or
// group actions differently, but cannot change what each result promises.
func (r resultRequirement) sameIdentity(other resultRequirement) bool {
	return r.unsupported == nil && other.unsupported == nil && r.PluginID == other.PluginID && r.CapabilityID == other.CapabilityID && r.ResultID == other.ResultID
}

func sameResults(a, b []resultRequirement) bool {
	if len(a) != len(b) {
		return false
	}
	for _, result := range a {
		if !slices.ContainsFunc(b, func(other resultRequirement) bool {
			return result.sameIdentity(other) && fulfillment.EqualRequirements(result.Attributes, other.Attributes)
		}) {
			return false
		}
	}
	return true
}

func addRequirement(results []resultRequirement, r resultRequirement) ([]resultRequirement, error) {
	if r.unsupported != nil || fulfillment.CheckEvidence(resultsHost(), r.Attributes) != nil {
		return nil, errPlanUnavailable
	}
	for _, prior := range results {
		if !prior.sameIdentity(r) {
			continue
		}
		if fulfillment.EqualRequirements(prior.Attributes, r.Attributes) {
			return results, nil
		}
		if r.ResultID != "" {
			return nil, errStaleOptions
		}
	}
	if len(results) >= fulfillment.MaxJobs {
		return nil, errPlanUnavailable
	}
	r.Attributes = proto.CloneOf(r.Attributes)
	return append(results, r), nil
}

func (c *optionCatalog) requireResult(in Integration, variant *v1.FulfillmentVariant) error {
	r := resultRequirement{PluginID: in.PluginID, CapabilityID: in.CapabilityID, ResultID: variant.ResultId, Attributes: variant.Attributes}
	if in.supportsResults {
		r.Label = safeResultLabel(in, variant)
	}
	// A mixed plan must include the legacy provider's promised copy too.
	if !in.supportsResults && variant.Is_4K && r.Attributes.GetHeight() == 0 {
		r.Attributes = proto.CloneOf(r.Attributes)
		if r.Attributes == nil {
			r.Attributes = &v1.FulfillmentAttributes{}
		}
		r.Attributes.Height = 2160
	}
	if err := rejectCredentialEcho(in.APIKeyRef, r); err != nil {
		return err
	}
	var err error
	c.required, err = addRequirement(c.required, r)
	return err
}

// An offer can change between discovery and Plan, even with the same
// variant name. Verify the actual saved work before creating any targets.
func checkPlannedResults(saved []resultRequirement, jobs []Target) error {
	if len(saved) == 0 {
		return nil
	}
	var got []resultRequirement
	for _, t := range jobs {
		order, err := readStoredPlan(t.Job)
		if err != nil {
			return errPlanUnavailable
		}
		if order.Optional {
			continue
		}
		got, err = addRequirement(got, resultRequirement{
			PluginID: order.PluginID, CapabilityID: order.Capability,
			ResultID: order.Job.ResultId, Attributes: order.Job.Attributes,
		})
		if err != nil {
			return err
		}
	}
	if !sameResults(saved, got) {
		return errStaleOptions
	}
	return nil
}
