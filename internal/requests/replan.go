package requests

import (
	"context"
	"slices"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
)

var errOrderPlanChanged = &InvalidStateError{Detail: "The original order no longer matches the current route or destination. Review the request and its delivered copies."}

type orderReplacement struct {
	previous Target
	next     Target
}

// CanRetryRequired reports a partial failure while an optional copy is
// still live. The request keeps its active title reservation during retry.
func (r Request) CanRetryRequired() bool {
	if r.Outcome != OutcomeActive || (r.Status != StatusQueued && r.Status != StatusDownloading) {
		return false
	}
	var extra, failed bool
	for _, t := range r.Targets {
		if t.OperationKey == "" {
			return false
		}
		if t.Optional && isLiveTarget(t) {
			extra = true
		}
		if t.rejectedRequired() {
			failed = true
		}
	}
	return extra && failed
}

func (t Target) rejectedRequired() bool {
	return !t.Closed && !t.Optional && t.OperationKey != "" && t.Dispatch == dispatchRejected && t.Status == StatusFailed
}

// Only an explicit administrator retry can refresh rejected work. Plan outside
// the transaction and fence the write against another retry or settings edit.
func (s *Service) retryChangedPlan(ctx context.Context, repo *Repository, id string, actor Viewer) (*Request, error) {
	req, err := repo.GetRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	targets, err := repo.ListTargets(ctx, id)
	if err != nil {
		return nil, err
	}
	req.Targets = targets
	if req.Outcome != OutcomeFailed && !req.CanRetryRequired() {
		return nil, ErrInvalidState
	}
	policy, err := s.resolvePolicy(ctx, req.RequestedByUserID)
	if err != nil {
		return nil, err
	}
	if err = validateCreateAccess(policy); err != nil {
		return nil, err
	}
	fc, err := s.newFulfillContext(ctx)
	if err != nil {
		return nil, err
	}
	if req.MediaType == MediaTypeMovie && !fc.activation.PlanMovies || req.MediaType == MediaTypeSeries && !fc.activation.PlanSeries {
		return nil, errOrderPlanChanged
	}
	targets = slices.DeleteFunc(targets, func(t Target) bool { return !t.rejectedRequired() })
	if !sameRetryDestinations(targets, fc, req.MediaType) {
		return nil, errOrderPlanChanged
	}
	s.populateRequesterIdentity(ctx, req)
	if original := req.RequesterChoices.OriginalIntent; original != nil {
		req.RequesterChoices.Intent = original
	}
	if original := req.RequesterChoices.OriginalResults; len(original) != 0 {
		req.RequesterChoices.RequiredResults = original
	}
	jobs, planned, err := s.planOrders(ctx, *req, fc)
	if err != nil || !planned {
		return nil, errOrderPlanChanged
	}
	changes, err := matchRejectedOrders(targets, jobs)
	if err != nil {
		return nil, err
	}
	return repo.reopenFailed(ctx, id, actor, changes)
}

// A changed endpoint or installation must not even receive a planning
// request for work that was authorized for the previous one.
func sameRetryDestinations(targets []Target, fc *fulfillContext, mediaType MediaType) bool {
	for _, t := range targets {
		saved, err := readStoredPlan(t.Job)
		if err != nil || t.Dispatch != dispatchRejected || t.Status != StatusFailed {
			return false
		}
		saved.IntegrationRevision = 0
		if !saved.matchesDestination(integrationByID(fc, t.IntegrationID), mediaType, dispatchPrepared) {
			return false
		}
	}
	return true
}

func matchRejectedOrders(targets, jobs []Target) ([]orderReplacement, error) {
	var changes []orderReplacement
	used := map[int]bool{}
	for _, old := range targets {
		if old.Dispatch != dispatchRejected || old.Status != StatusFailed || old.OperationKey == "" {
			return nil, errOrderPlanChanged
		}
		saved, err := readStoredPlan(old.Job)
		if err != nil {
			return nil, errOrderPlanChanged
		}
		match := -1
		for i, next := range jobs {
			if old.IntegrationID != next.IntegrationID || old.RouteID != next.RouteID {
				continue
			}
			current, err := readStoredPlan(next.Job)
			if err != nil {
				return nil, errOrderPlanChanged
			}
			if !sameOrderSelection(saved, current) {
				continue
			}
			if match != -1 || used[i] {
				return nil, errOrderPlanChanged
			}
			match = i
			// A terminal rejection ends a negotiated operation. Keep the
			// fresh key from planning even when only the revision changed.
			if !fulfillment.UsesResults(saved.Job) && proto.Equal(saved.Job.Settings, current.Job.Settings) {
				jobs[i].OperationKey = old.OperationKey
			}
		}
		if match == -1 {
			return nil, errOrderPlanChanged
		}
		used[match] = true
		changes = append(changes, orderReplacement{previous: old, next: jobs[match]})
	}
	if len(changes) == 0 {
		return nil, errOrderPlanChanged
	}
	return changes, nil
}

func sameOrderSelection(old, next plannedJob) bool {
	if next.Job == nil || old.Address != next.Address || old.PluginID != next.PluginID || old.Installation != next.Installation || old.Capability != next.Capability || (old.Optional || old.Promoted) != next.Optional || old.UHD != next.UHD {
		return false
	}
	// Only effective settings and display text may change. Keep the original
	// owner and replay guarantee even if the destination has a new mapping.
	return old.Job.Key == next.Job.Key && old.Job.ConnectionId == next.Job.ConnectionId &&
		old.Job.VariantId == next.Job.VariantId && old.Job.ResultId == next.Job.ResultId &&
		slices.Equal(old.Job.ActionIds, next.Job.ActionIds) &&
		proto.Equal(old.Job.Attributes, next.Job.Attributes) && proto.Equal(old.Job.Recovery, next.Job.Recovery)
}

// Keep operational history without copying provider settings or credentials.
const prepareOrderRetry = ` previous_attempts=previous_attempts||jsonb_build_object('attempt',attempt,'outcome',dispatch,'operation_key',operation_key,
 'external_id',external_id,'error',last_error,'at',now(),'integration_revision',job->'integration_revision','route_revision',job->'route_revision'),
 dispatch='prepared', retry_after=now(),status='queued',external_id='',last_error=''`

func refreshRejectedOrders(ctx context.Context, tx pgx.Tx, id string, changes []orderReplacement) error {
	for _, change := range changes {
		old, next := change.previous, change.next
		tag, err := tx.Exec(ctx, `UPDATE media_request_targets SET
`+prepareOrderRetry+`, job=CASE WHEN job->>'promoted'='true' THEN ($6::jsonb - 'optional') || '{"promoted":true}'::jsonb ELSE $6::jsonb END,operation_key=$7,variant=$8,route_name=$9,updated_at=now()
 WHERE request_id=$1 AND id=$2 AND operation_key=$3 AND attempt=$4 AND updated_at=$5 AND dispatch='rejected' AND status='failed'`,
			id, old.ID, old.OperationKey, old.Attempt, old.UpdatedAt, next.Job, next.OperationKey, next.Variant, next.RouteName)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrInvalidState
		}
	}
	return nil
}

// A higher priority rule can replace a selection without changing the old
// rule's revision. Compare the routing inputs from the whole media type.
func (fc *fulfillContext) routingRevisions(mediaType MediaType) []int64 {
	// The editor revision also changes when planning is paused or enabled.
	// Bind prepared work to the mode alone. Route revisions are positive,
	// leaving 0 for Advanced (also the missing-row default) and -1 for Standard.
	mode := int64(0)
	if fc.activation.Mode == RoutingStandard {
		mode = -1
	}
	revisions := []int64{mode}
	for _, r := range fc.routes {
		if r.MediaType == mediaType && r.Enabled {
			revisions = append(revisions, r.Revision)
		}
	}
	slices.Sort(revisions)
	return revisions
}
